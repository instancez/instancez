package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

type TopicKey struct {
	Topic   string
	Private bool
}

var serviceSession = domain.Session{Role: domain.JWTRoleService, IsAuthenticated: true}

func (e *Engine) withTx(ctx context.Context, s domain.Session, fn func(domain.Tx) error) error {
	sctx, err := e.d.DB.WithRLS(ctx, s)
	if err != nil {
		return err
	}
	tx, err := e.d.DB.Begin(sctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	return tx.Commit(ctx)
}

func (e *Engine) query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	var rows []map[string]any
	err := e.withTx(ctx, serviceSession, func(tx domain.Tx) (err error) {
		rows, err = tx.Query(ctx, sql, args...)
		return err
	})
	return rows, err
}

func lockKey(host string, k TopicKey) string {
	return host + "|" + strconv.FormatBool(k.Private) + ":" + k.Topic
}

// WithTopicLock runs fn in one service tx holding every topic lock, taken in hash order.
func (e *Engine) WithTopicLock(ctx context.Context, topics []TopicKey, fn func(tx domain.Tx) error) error {
	host := hostOf(ctx)
	keys := make([]string, 0, len(topics))
	for _, k := range topics {
		keys = append(keys, lockKey(host, k))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	return e.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		if len(keys) > 0 {
			if _, err := tx.Exec(ctx, sqlLockTopics, keys); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

type gateway struct{ ID, URL string }

func liveGateways(ctx context.Context, tx domain.Tx, keys []TopicKey) (map[TopicKey][]gateway, error) {
	topics := make([]string, len(keys))
	priv := make([]bool, len(keys))
	for i, k := range keys {
		topics[i], priv[i] = k.Topic, k.Private
	}
	rows, err := tx.Query(ctx, sqlLiveGateways, topics, priv)
	if err != nil {
		return nil, err
	}
	out := make(map[TopicKey][]gateway, len(keys))
	for _, r := range rows {
		k := TopicKey{Topic: str(r["topic"]), Private: boolean(r["private"])}
		out[k] = append(out[k], gateway{ID: str(r["gateway_id"]), URL: str(r["url"])})
	}
	return out, nil
}

func fanoutMode(gateways int) string {
	if gateways > 1 {
		return "serve"
	}
	return "local"
}

type fanoutChange struct {
	key  TopicKey
	mode string
	gws  []gateway
}

// diffFanout lists topics whose gateway count crossed between one and several.
func diffFanout(prev, cur map[TopicKey][]gateway, keys []TopicKey) []fanoutChange {
	var out []fanoutChange
	for _, k := range keys {
		p, c := len(prev[k]), len(cur[k])
		switch {
		case p <= 1 && c > 1, p > 1 && c == 1:
			out = append(out, fanoutChange{key: k, mode: fanoutMode(c), gws: cur[k]})
		}
	}
	return out
}

type subRow struct {
	Sub
	Self, Ack, PresenceEnabled bool
}

func (e *Engine) loadSub(ctx context.Context, conn, topic string) (*subRow, error) {
	rows, err := e.query(ctx, sqlGetSub, conn, topic)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := rows[0]
	var claims map[string]any
	if c := str(r["claims"]); c != "" {
		if err := json.Unmarshal([]byte(c), &claims); err != nil {
			return nil, fmt.Errorf("subscription claims: %w", err)
		}
	}
	s := subRow{
		Sub: Sub{
			Conn: str(r["conn_id"]), Topic: str(r["topic"]), SubTopic: subTopic(str(r["topic"])),
			JoinRef: str(r["join_ref"]), Vsn: str(r["vsn"]), GatewayID: str(r["gateway_id"]), Boot: str(r["boot"]),
			Private: boolean(r["private"]), Claims: claims,
		},
		Self: boolean(r["self"]), Ack: boolean(r["ack"]), PresenceEnabled: boolean(r["presence_enabled"]),
	}
	s.Session = sessionFor(str(r["role"]), str(r["user_id"]), str(r["email"]), claims)
	if exp, ok := integer(r["token_exp"]); ok && exp > 0 {
		t := time.Unix(exp, 0)
		s.TokenExp = &t
	}
	return &s, nil
}

func (e *Engine) SubFor(ctx context.Context, conn, topic string) (*Sub, error) {
	row, err := e.loadSub(ctx, conn, topic)
	if err != nil || row == nil {
		return nil, err
	}
	return &row.Sub, nil
}

// sessionFor rebuilds app.jwt as x.<claims>.x, which is all auth.jwt() reads.
func sessionFor(role, userID, email string, claims map[string]any) domain.Session {
	s := domain.Session{Role: role, UserID: userID, Email: email, IsAuthenticated: role != domain.JWTRoleAnon && role != ""}
	if len(claims) > 0 {
		s.JWT = "x." + base64.RawURLEncoding.EncodeToString(mustJSON(claims)) + ".x"
	}
	return s
}

// deleteSubs removes a conn's rows for topics and returns them with their presence rows.
func (e *Engine) deleteSubs(ctx context.Context, tx domain.Tx, conn string, topics []string) ([]DeletedSub, error) {
	if _, err := tx.Exec(ctx, sqlBumpBindingGen, conn, topics); err != nil {
		return nil, err
	}
	pres, err := tx.Query(ctx, sqlDeletePresence, conn, topics)
	if err != nil {
		return nil, err
	}
	byTopic := map[string]*PresenceRow{}
	for _, p := range pres {
		byTopic[str(p["topic"])] = &PresenceRow{Key: str(p["key"]), PhxRef: str(p["phx_ref"]), Meta: json.RawMessage(str(p["meta"]))}
	}
	subs, err := tx.Query(ctx, sqlDeleteSubs, conn, topics)
	if err != nil {
		return nil, err
	}
	out := make([]DeletedSub, 0, len(subs))
	for _, s := range subs {
		t := str(s["topic"])
		out = append(out, DeletedSub{Topic: t, Private: boolean(s["private"]), Conn: conn, JoinRef: str(s["join_ref"]), Presence: byTopic[t]})
	}
	return out, nil
}

// deletePairs removes the (conn_id, topic) rows given, with their bindings and presence.
func (e *Engine) deletePairs(ctx context.Context, tx domain.Tx, rows []map[string]any) ([]DeletedSub, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	conns := make([]string, len(rows))
	topics := make([]string, len(rows))
	for i, r := range rows {
		conns[i], topics[i] = str(r["conn_id"]), str(r["topic"])
	}
	if _, err := tx.Exec(ctx, sqlBumpBindingGenPairs, conns, topics); err != nil {
		return nil, err
	}
	pres, err := tx.Query(ctx, sqlDeletePresencePairs, conns, topics)
	if err != nil {
		return nil, err
	}
	byPair := map[[2]string]*PresenceRow{}
	for _, p := range pres {
		byPair[[2]string{str(p["conn_id"]), str(p["topic"])}] = &PresenceRow{Key: str(p["key"]), PhxRef: str(p["phx_ref"]), Meta: json.RawMessage(str(p["meta"]))}
	}
	subs, err := tx.Query(ctx, sqlDeleteSubsPairs, conns, topics)
	if err != nil {
		return nil, err
	}
	out := make([]DeletedSub, 0, len(subs))
	for _, s := range subs {
		c, t := str(s["conn_id"]), str(s["topic"])
		out = append(out, DeletedSub{Topic: t, Private: boolean(s["private"]), Conn: c, JoinRef: str(s["join_ref"]), Presence: byPair[[2]string{c, t}]})
	}
	return out, nil
}

func (e *Engine) runLeaveHooks(ctx context.Context, tx domain.Tx, deleted []DeletedSub) []realtime.Outbound {
	if len(deleted) == 0 {
		return nil
	}
	var out []realtime.Outbound
	for _, h := range e.leaveHooks {
		out = append(out, h(ctx, tx, deleted)...)
	}
	return out
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func boolean(v any) bool {
	b, _ := v.(bool)
	return b
}

func integer(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

func topicsOf(keys []TopicKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Topic
	}
	return out
}
