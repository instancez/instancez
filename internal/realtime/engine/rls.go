package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/instancez/instancez/internal/domain"
)

const (
	identsPerBatch = 200
	maxPKsPerStmt  = 10000
	rlsTimeout     = 2 * time.Second
)

var (
	typnameRE    = regexp.MustCompile(`^_?[a-z][a-z0-9_]*$`)
	arrayEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
)

type rlsKey struct {
	ident string
	tk    tableKey
}

type pkSet struct {
	vals [][]string
	idx  map[string]int
}

type rlsNeed struct {
	sess map[string]domain.Session
	sets map[rlsKey]*pkSet
}

func newRLSNeed() *rlsNeed {
	return &rlsNeed{sess: map[string]domain.Session{}, sets: map[rlsKey]*pkSet{}}
}

func pkKeyOf(vals []string) string { return strings.Join(vals, "\x00") }

func (n *rlsNeed) add(ident string, sess domain.Session, tk tableKey, vals []string) {
	n.sess[ident] = sess
	k := rlsKey{ident, tk}
	set := n.sets[k]
	if set == nil {
		set = &pkSet{idx: map[string]int{}}
		n.sets[k] = set
	}
	key := pkKeyOf(vals)
	if _, ok := set.idx[key]; ok {
		return
	}
	set.idx[key] = len(set.vals)
	set.vals = append(set.vals, vals)
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func pkText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || raw[0] == '{' || raw[0] == '[' {
		return "", false
	}
	if raw[0] == '"' {
		var s string
		return s, json.Unmarshal(raw, &s) == nil
	}
	return string(raw), true
}

func pgArray(vals []string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(arrayEscaper.Replace(v))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

// rlsSQL returns the probe that yields the ordinals of the keys the session can see.
func rlsSQL(m TableMeta) (string, bool) {
	if len(m.PK) == 0 || len(m.PK) != len(m.PKTypes) {
		return "", false
	}
	args, names, conds := []string{"$1::int4[]"}, []string{"ord"}, make([]string, 0, len(m.PK))
	for i, pk := range m.PK {
		if !typnameRE.MatchString(m.PKTypes[i]) {
			return "", false
		}
		args = append(args, fmt.Sprintf("$%d::%s[]", i+2, m.PKTypes[i]))
		names = append(names, fmt.Sprintf("k%d", i))
		conds = append(conds, fmt.Sprintf("m.%s = u.k%d", quoteIdent(pk), i))
	}
	return fmt.Sprintf(`SELECT u.ord FROM unnest(%s) AS u(%s) WHERE EXISTS (SELECT 1 FROM %s.%s m WHERE %s)`,
		strings.Join(args, ", "), strings.Join(names, ", "), quoteIdent(m.Schema), quoteIdent(m.Table), strings.Join(conds, " AND ")), true
}

type stmtOwner struct {
	key       rlsKey
	off, size int
}

// checkRLS returns, per identity and table, the primary keys the identity may read. Anything missing is denied.
func (e *Engine) checkRLS(ctx context.Context, lt *lazyTx, metas map[tableKey]TableMeta, need *rlsNeed) map[rlsKey]map[string]bool {
	allowed := map[rlsKey]map[string]bool{}
	idents := make([]string, 0, len(need.sess))
	for id := range need.sess {
		idents = append(idents, id)
	}
	slices.Sort(idents)
	for chunk := range slices.Chunk(idents, identsPerBatch) {
		e.rlsChunk(ctx, lt, metas, need, chunk, allowed)
	}
	return allowed
}

func (e *Engine) rlsChunk(ctx context.Context, lt *lazyTx, metas map[tableKey]TableMeta, need *rlsNeed, idents []string, allowed map[rlsKey]map[string]bool) {
	var stmts []domain.SessionStmt
	var owners []stmtOwner
	for _, id := range idents {
		for _, tk := range sortedTables(need, id) {
			sql, ok := rlsSQL(metas[tk])
			set := need.sets[rlsKey{id, tk}]
			if !ok {
				e.warnRLSUnsupported(tk)
				e.d.Metrics.Add("instancez_realtime_rls_checks_total", int64(len(set.vals)), "error")
				continue
			}
			for off := 0; off < len(set.vals); off += maxPKsPerStmt {
				end := min(off+maxPKsPerStmt, len(set.vals))
				ords := make([]string, end-off)
				for i := range ords {
					ords[i] = fmt.Sprint(i)
				}
				args := []any{"{" + strings.Join(ords, ",") + "}"}
				for c := range metas[tk].PK {
					col := make([]string, 0, end-off)
					for _, v := range set.vals[off:end] {
						col = append(col, v[c])
					}
					args = append(args, pgArray(col))
				}
				stmts = append(stmts, domain.SessionStmt{Session: need.sess[id], SQL: sql, Args: args})
				owners = append(owners, stmtOwner{rlsKey{id, tk}, off, end - off})
			}
		}
	}
	if len(stmts) == 0 {
		return
	}
	res, err := e.runSessions(ctx, lt, stmts)
	if err != nil {
		lt.reset()
		if len(idents) > 1 && ctx.Err() == nil {
			mid := len(idents) / 2
			e.rlsChunk(ctx, lt, metas, need, idents[:mid], allowed)
			e.rlsChunk(ctx, lt, metas, need, idents[mid:], allowed)
			return
		}
		n := 0
		for _, o := range owners {
			n += o.size
		}
		e.d.Metrics.Add("instancez_realtime_rls_checks_total", int64(n), "error")
		e.d.Logger.Warn("realtime rls check failed", "host", hostOf(ctx), "identities", len(idents), "err", err)
		return
	}
	var allow, deny int64
	for i, o := range owners {
		set := need.sets[o.key]
		ok := map[int]bool{}
		for _, r := range res[i] {
			if n, isInt := integer(r["ord"]); isInt && n >= 0 && int(n) < o.size {
				ok[int(n)] = true
			}
		}
		if allowed[o.key] == nil {
			allowed[o.key] = map[string]bool{}
		}
		for n := range ok {
			allowed[o.key][pkKeyOf(set.vals[o.off+n])] = true
		}
		allow += int64(len(ok))
		deny += int64(o.size - len(ok))
	}
	if allow > 0 {
		e.d.Metrics.Add("instancez_realtime_rls_checks_total", allow, "allow")
	}
	if deny > 0 {
		e.d.Metrics.Add("instancez_realtime_rls_checks_total", deny, "deny")
	}
}

func (e *Engine) runSessions(ctx context.Context, lt *lazyTx, stmts []domain.SessionStmt) ([][]map[string]any, error) {
	tx, err := lt.get()
	if err != nil {
		return nil, err
	}
	b, ok := tx.(domain.SessionBatcher)
	if !ok {
		return nil, errors.New("transaction cannot batch sessions")
	}
	res, err := b.QuerySessions(ctx, stmts, rlsTimeout)
	if err == nil && len(res) != len(stmts) {
		err = fmt.Errorf("rls batch returned %d results for %d statements", len(res), len(stmts))
	}
	return res, err
}

func sortedTables(n *rlsNeed, ident string) []tableKey {
	var out []tableKey
	for k := range n.sets {
		if k.ident == ident {
			out = append(out, k.tk)
		}
	}
	slices.SortFunc(out, func(a, b tableKey) int { return strings.Compare(a.Schema+"."+a.Table, b.Schema+"."+b.Table) })
	return out
}

// warnRLSUnsupported logs a table whose primary key cannot be probed, at most once a minute per table.
func (e *Engine) warnRLSUnsupported(tk tableKey) {
	d := &e.disp
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.warned == nil {
		d.warned = map[tableKey]time.Time{}
	}
	now := e.d.Now()
	if last, ok := d.warned[tk]; ok && now.Sub(last) < time.Minute {
		return
	}
	d.warned[tk] = now
	e.d.Logger.Warn("realtime rls check skipped: unsupported primary key type", "table", tk.Table)
}
