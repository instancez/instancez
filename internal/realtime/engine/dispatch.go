package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/schema"
)

const (
	maxBindingCache = 4096
)

const sqlDispatchBindings = `SELECT s.conn_id, s.topic, s.join_ref, s.role, COALESCE(s.user_id::text, '') AS user_id,
  COALESCE(s.email, '') AS email, s.claims::text AS claims, COALESCE(extract(epoch FROM s.token_exp)::bigint, 0) AS token_exp,
  g.id AS gw, s.host, g.url, b.ord, b.id, b.event, b.schema_name, b.table_name, COALESCE(b.filter, '') AS filter, b.columns
FROM realtime.bindings b
JOIN realtime.subscriptions s ON s.conn_id = b.conn_id AND s.topic = b.topic
JOIN ` + schema.LiveGatewayJoin + `
WHERE b.schema_name = ANY($1::text[] || ARRAY['*']) AND b.table_name = ANY($2::text[] || ARRAY['*'])
  AND (s.token_exp IS NULL OR s.token_exp > now())
ORDER BY s.conn_id, s.topic, b.ord`

// boundSub is one binding on one channel, ready to match.
type boundSub struct {
	conn, topic, joinRef, gwID, gwURL, host string
	sess                                    domain.Session
	ident                                   string
	exp                                     time.Time
	id                                      int
	event                                   string
	sel                                     []string
	selKey                                  string
	filter                                  Filter
}

func (s *boundSub) channel() string { return s.conn + "\x00" + s.topic }

type bindKey struct {
	host string
	tk   tableKey
}

type bindEntry struct {
	sig  string
	at   time.Time
	subs []*boundSub
}

// dispatcher fans committed changes and messages out to subscribers.
type dispatcher struct {
	*core
	r  *router
	st dispatchState
}

type dispatchState struct {
	mu       sync.Mutex
	bindings map[bindKey]*bindEntry
	metaCfg  *domain.Config
	metas    map[tableKey]TableMeta
	warned   map[tableKey]time.Time
}

func (d *dispatcher) tableMetas(cfg *domain.Config) map[tableKey]TableMeta {
	st := &d.st
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.metas == nil || st.metaCfg != cfg {
		st.metaCfg, st.metas = cfg, newTableMetas(cfg)
	}
	return st.metas
}

// lazyTx opens one read-only service tx on first use and always rolls it back.
type lazyTx struct {
	c   *core
	ctx context.Context
	tx  domain.Tx
}

func (l *lazyTx) get() (domain.Tx, error) {
	if l.tx != nil {
		return l.tx, nil
	}
	sctx, err := l.c.d.DB.WithRLS(l.ctx, serviceSession)
	if err != nil {
		return nil, err
	}
	tx, err := l.c.d.DB.Begin(sctx)
	if err != nil {
		return nil, err
	}
	l.tx = tx
	return tx, nil
}

func (l *lazyTx) reset() {
	if l.tx != nil {
		_ = l.tx.Rollback(context.WithoutCancel(l.ctx))
		l.tx = nil
	}
}

type change struct {
	c    domain.Captured
	tk   tableKey
	meta TableMeta
	typ  string
	row  map[string]json.RawMessage
	pk   []string
	rls  bool
}

type match struct {
	ch   *change
	hits []*boundSub
}

// Dispatch fans committed changes out to subscribers; it never returns an error.
func (d *dispatcher) Dispatch(ctx context.Context, host string, rows []domain.Captured, gens []domain.Gen) {
	if len(rows) == 0 {
		return
	}
	ctx = withHost(ctx, host)
	start := time.Now()
	ctx, span := realtime.StartSpan(ctx, "realtime.dispatch", trace.SpanKindInternal, attribute.Int("instancez.realtime.changes", len(rows)))
	err := d.runDispatch(ctx, rows, gens)
	d.d.Metrics.Observe("instancez_realtime_dispatch_duration_seconds", time.Since(start).Seconds())
	if err != nil {
		d.d.Logger.Warn("realtime dispatch failed", "host", hostOf(ctx), "err", err)
	}
	realtime.EndSpan(span, err)
}

func (d *dispatcher) runDispatch(ctx context.Context, rows []domain.Captured, gens []domain.Gen) error {
	var cfg *domain.Config
	if d.d.Config != nil {
		cfg = d.d.Config()
	}
	if cfg == nil {
		return nil
	}
	metas := d.tableMetas(cfg)
	limit := cfg.Realtime.EffectiveLimits().MaxChangesPerTx
	now := d.d.Now()
	var (
		changes   []change
		tables    []tableKey
		sent      []domain.Captured
		overTabs  []tableKey
		overTotal = map[tableKey]int{}
	)
	addTable := func(list *[]tableKey, tk tableKey) {
		if _, ok := metas[tk]; ok && !slices.Contains(*list, tk) {
			*list = append(*list, tk)
		}
	}
	for _, r := range rows {
		tk := tableKey{r.Schema, r.Table}
		switch r.Kind {
		case 'B':
			sent = append(sent, r)
			continue
		case 'X':
			addTable(&overTabs, tk)
			overTotal[tk] = max(overTotal[tk], r.Total)
		case 'I', 'U', 'D':
			if r.TS.IsZero() {
				r.TS = now
			}
			if meta, ok := metas[tk]; ok {
				typ := typeOfKind(r.Kind)
				d.d.Metrics.Inc("instancez_realtime_changes_total", meta.Table, typ)
				if r.Total > limit {
					addTable(&overTabs, tk)
					overTotal[tk] = max(overTotal[tk], r.Total)
				} else {
					changes = append(changes, change{c: r, tk: tk, meta: meta, typ: typ, rls: meta.RLS && r.Kind != 'D' && len(meta.PK) > 0})
				}
			}
		default:
			continue
		}
		addTable(&tables, tk)
	}
	d.dispatchMessages(ctx, sent)
	if len(tables) == 0 {
		return nil
	}
	lt := &lazyTx{c: d.core, ctx: ctx}
	defer lt.reset()
	subs, err := d.loadBindings(ctx, lt, metas, tables, gens)
	if err != nil {
		return err
	}
	matches, need := d.matchChanges(changes, subs)
	if len(need.sets) > 0 {
		allowed := d.checkRLS(ctx, lt, metas, need)
		for i := range matches {
			matches[i].hits = slices.DeleteFunc(matches[i].hits, func(s *boundSub) bool {
				ch := matches[i].ch
				return needsRLS(ch, s) && !allowed[rlsKey{s.ident, ch.tk}][pkKeyOf(ch.pk)]
			})
		}
	}
	lt.reset()
	err = d.send(ctx, matches)
	if len(overTabs) > 0 {
		d.sendTooMany(ctx, overTabs, subs, limit, metas, overTotal)
	}
	return err
}

// MaxChangesPerTx is the current per-transaction capture limit.
func (d *dispatcher) MaxChangesPerTx() int {
	if d.d.Config == nil {
		return 0
	}
	cfg := d.d.Config()
	if cfg == nil {
		return 0
	}
	return cfg.Realtime.EffectiveLimits().MaxChangesPerTx
}

func needsRLS(ch *change, s *boundSub) bool {
	return ch.rls && s.sess.Role != domain.JWTRoleService
}

func (d *dispatcher) sendTooMany(ctx context.Context, tables []tableKey, subs map[tableKey][]*boundSub, limit int, metas map[tableKey]TableMeta, totals map[tableKey]int) {
	chans := map[string]*boundSub{}
	chanTotal := map[string]int{}
	for _, tk := range tables {
		d.d.Metrics.Inc("instancez_realtime_changes_total", metas[tk].Table, "too_many")
		for _, s := range subs[tk] {
			if _, seen := chans[s.channel()]; !seen {
				chans[s.channel()], chanTotal[s.channel()] = s, totals[tk]
			}
		}
	}
	keys := make([]string, 0, len(chans))
	for k := range chans {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []RoutedMsg
	for _, k := range keys {
		s := chans[k]
		count := "more than " + strconv.Itoa(limit)
		if t := chanTotal[k]; t > limit+1 {
			count = strconv.Itoa(t)
		}
		msg := fmt.Sprintf("TooManyChanges: %s changes in one transaction exceed max_changes_per_tx (%d); refetch", count, limit)
		out = append(out, RoutedMsg{Event: "system", To: []Target{s.target(nil)}, Data: mustJSON(map[string]any{
			"extension": "postgres_changes", "status": "error", "message": msg, "channel": subTopic(s.topic),
		})})
	}
	d.routeLogged(ctx, out)
}

func (s *boundSub) target(ids []int) Target {
	return Target{Recipient: realtime.Recipient{Conn: s.conn, Topic: s.topic, JoinRef: s.joinRef, IDs: ids}, GatewayID: s.gwID, URL: s.gwURL, Host: s.host}
}

func (d *dispatcher) routeLogged(ctx context.Context, msgs []RoutedMsg) {
	if len(msgs) == 0 {
		return
	}
	if _, err := d.r.Route(ctx, "", msgs); err != nil {
		d.d.Logger.Warn("realtime route failed", "host", hostOf(ctx), "err", err)
	}
}

// filterRow is the row a filter sees: the new row, or the old row as the subscriber would receive it.
func (ch *change) filterRow() (map[string]json.RawMessage, error) {
	if ch.row != nil {
		return ch.row, nil
	}
	raw := ch.c.New
	if ch.c.Kind == 'D' {
		raw = ch.c.Old
	}
	row, err := decodeRow(raw)
	if err != nil {
		return nil, err
	}
	ch.row = row
	if ch.c.Kind == 'D' && (ch.meta.RLS || !ch.meta.OldFull && len(ch.meta.PK) > 0) {
		ch.row = map[string]json.RawMessage{}
		for _, pk := range ch.meta.PK {
			if v, ok := row[pk]; ok {
				ch.row[pk] = v
			}
		}
	}
	return ch.row, nil
}

func (ch *change) pkValues() ([]string, bool) {
	row, err := decodeRow(ch.c.New)
	if err != nil {
		return nil, false
	}
	vals := make([]string, 0, len(ch.meta.PK))
	for _, pk := range ch.meta.PK {
		v, ok := pkText(row[pk])
		if !ok {
			return nil, false
		}
		vals = append(vals, v)
	}
	return vals, true
}

func (d *dispatcher) matchChanges(changes []change, subs map[tableKey][]*boundSub) ([]match, *rlsNeed) {
	need := newRLSNeed()
	var out []match
	for i := range changes {
		ch := &changes[i]
		cands := subs[ch.tk]
		if len(cands) == 0 {
			continue
		}
		row, err := ch.filterRow()
		if err != nil {
			d.d.Logger.Warn("realtime change row is unreadable", "table", ch.tk.Table, "err", err)
			continue
		}
		var hits []*boundSub
		for _, s := range cands {
			if (s.event == "*" || s.event == ch.typ) && s.filter.Match(row) {
				hits = append(hits, s)
			}
		}
		if len(hits) == 0 {
			continue
		}
		if ch.rls {
			vals, ok := ch.pkValues()
			if !ok {
				continue
			}
			ch.pk = vals
			for _, s := range hits {
				if needsRLS(ch, s) {
					need.add(s.ident, s.sess, ch.tk, vals)
				}
			}
		}
		out = append(out, match{ch, hits})
	}
	return out, need
}

type frame struct {
	sel     []string
	targets []Target
	byChan  map[string]int
}

func (d *dispatcher) send(ctx context.Context, matches []match) error {
	var out []RoutedMsg
	for _, m := range matches {
		if len(m.hits) == 0 {
			continue
		}
		var order []string
		frames := map[string]*frame{}
		for _, s := range m.hits {
			f := frames[s.selKey]
			if f == nil {
				f = &frame{sel: s.sel, byChan: map[string]int{}}
				frames[s.selKey] = f
				order = append(order, s.selKey)
			}
			if i, ok := f.byChan[s.channel()]; ok {
				if !slices.Contains(f.targets[i].IDs, s.id) {
					f.targets[i].IDs = append(f.targets[i].IDs, s.id)
				}
				continue
			}
			f.byChan[s.channel()] = len(f.targets)
			f.targets = append(f.targets, s.target([]int{s.id}))
		}
		for _, k := range order {
			f := frames[k]
			data, err := buildData(m.ch.meta, m.ch.c, oldModeFor(m.ch.meta, m.ch.c.Kind), f.sel)
			if err != nil {
				d.d.Logger.Warn("realtime payload build failed", "table", m.ch.tk.Table, "err", err)
				continue
			}
			out = append(out, RoutedMsg{Event: "postgres_changes", Data: data, To: f.targets})
		}
	}
	d.routeLogged(ctx, out)
	return nil
}

func genSig(gens []domain.Gen, tk tableKey) string {
	var parts []string
	for _, g := range gens {
		if (g.Schema == tk.Schema || g.Schema == "*") && (g.Table == tk.Table || g.Table == "*") {
			parts = append(parts, fmt.Sprintf("%s|%s|%d", g.Schema, g.Table, g.Gen))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

func (d *dispatcher) loadBindings(ctx context.Context, lt *lazyTx, metas map[tableKey]TableMeta, tables []tableKey, gens []domain.Gen) (map[tableKey][]*boundSub, error) {
	host, now := hostOf(ctx), d.d.Now()
	useCache := host != ""
	out := map[tableKey][]*boundSub{}
	sigs := map[tableKey]string{}
	var miss []tableKey
	st := &d.st
	st.mu.Lock()
	for _, tk := range tables {
		sig := genSig(gens, tk)
		sigs[tk] = sig
		if en := st.bindings[bindKey{host, tk}]; useCache && sig != "" && en != nil && en.sig == sig && now.Sub(en.at) < d.d.BindingCacheTTL {
			out[tk] = en.subs
			continue
		}
		miss = append(miss, tk)
	}
	st.mu.Unlock()
	if len(miss) > 0 {
		fresh, err := d.queryBindings(ctx, lt, metas, miss, now)
		if err != nil {
			return nil, err
		}
		st.mu.Lock()
		if st.bindings == nil || len(st.bindings) > maxBindingCache {
			st.bindings = map[bindKey]*bindEntry{}
		}
		for _, tk := range miss {
			out[tk] = fresh[tk]
			if useCache && sigs[tk] != "" {
				st.bindings[bindKey{host, tk}] = &bindEntry{sig: sigs[tk], at: now, subs: fresh[tk]}
			}
		}
		st.mu.Unlock()
	}
	for tk, subs := range out {
		out[tk] = slices.DeleteFunc(slices.Clone(subs), func(s *boundSub) bool { return !s.exp.IsZero() && !s.exp.After(now) })
	}
	return out, nil
}

func (d *dispatcher) queryBindings(ctx context.Context, lt *lazyTx, metas map[tableKey]TableMeta, miss []tableKey, now time.Time) (map[tableKey][]*boundSub, error) {
	var schemas, names []string
	for _, tk := range miss {
		if !slices.Contains(schemas, tk.Schema) {
			schemas = append(schemas, tk.Schema)
		}
		if !slices.Contains(names, tk.Table) {
			names = append(names, tk.Table)
		}
	}
	tx, err := lt.get()
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, sqlDispatchBindings, schemas, names)
	if err != nil {
		return nil, err
	}
	out := map[tableKey][]*boundSub{}
	for _, r := range rows {
		rs, rt := str(r["schema_name"]), str(r["table_name"])
		var base *boundSub
		for _, tk := range miss {
			if (rs != "*" && rs != tk.Schema) || (rt != "*" && rt != tk.Table) {
				continue
			}
			if base == nil {
				if base = subFromRow(r); base == nil {
					break
				}
			}
			f, err := ParseFilter(str(r["filter"]), metas[tk].colType)
			if err != nil {
				continue
			}
			s := *base
			s.filter = f
			out[tk] = append(out[tk], &s)
		}
	}
	return out, nil
}

func subFromRow(r map[string]any) *boundSub {
	var claims map[string]any
	if c := str(r["claims"]); c != "" {
		if json.Unmarshal([]byte(c), &claims) != nil {
			return nil
		}
	}
	role, user, email := str(r["role"]), str(r["user_id"]), str(r["email"])
	sum := sha256.Sum256([]byte(str(r["claims"])))
	s := &boundSub{
		conn: str(r["conn_id"]), topic: str(r["topic"]), joinRef: str(r["join_ref"]), gwID: str(r["gw"]), gwURL: str(r["url"]), host: str(r["host"]),
		sess:  sessionFor(role, user, email, claims),
		ident: role + "|" + user + "|" + email + "|" + hex.EncodeToString(sum[:8]),
		event: str(r["event"]),
	}
	if id, ok := integer(r["id"]); ok {
		s.id = int(id)
	}
	if exp, ok := integer(r["token_exp"]); ok && exp > 0 {
		s.exp = time.Unix(exp, 0)
	}
	if cols, ok := r["columns"].([]any); ok && len(cols) > 0 {
		for _, c := range cols {
			s.sel = append(s.sel, str(c))
		}
		s.selKey = strings.Join(s.sel, "\x00")
	}
	return s
}
