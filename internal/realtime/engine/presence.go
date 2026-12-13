package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	presenceKeyMax   = 1024
	presenceMaxCalls = 5
)

const (
	sqlPresenceState = `SELECT p.key, p.phx_ref, p.meta::text AS meta
FROM realtime.presence p
JOIN realtime.subscriptions s ON s.conn_id = p.conn_id AND s.topic = p.topic
JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
WHERE p.topic = $1 AND p.private = $2 AND (s.token_exp IS NULL OR s.token_exp > now())
ORDER BY p.key, p.updated_at`

	sqlPresenceLeaveRecipients = `SELECT s.topic, s.private, s.conn_id, s.join_ref FROM realtime.subscriptions s
WHERE (s.topic, s.private) IN (SELECT * FROM unnest($1::text[], $2::boolean[])) AND s.presence_enabled AND s.can_presence_read
  AND (s.token_exp IS NULL OR s.token_exp > now())`

	presenceRateWindow = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_window ELSE now() END`
	presenceRateCalls  = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_calls + 1 ELSE 1 END`

	presenceRecipients = `SELECT (SELECT presence_calls FROM rl) AS calls, (SELECT key FROM %[1]s) AS key,
  (SELECT phx_ref FROM %[2]s) AS old_ref, (SELECT meta::text FROM %[2]s) AS old_meta,
  (SELECT presence_enabled FROM cur) AS was_enabled, r.conn_id, r.join_ref, r.gateway_id, r.url
FROM (SELECT 1) one LEFT JOIN (
  SELECT s.conn_id, s.join_ref, s.gateway_id, g.url
  FROM realtime.subscriptions s JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
  WHERE s.topic = $2 AND s.private = (SELECT private FROM rl) AND s.can_presence_read
    AND (s.token_exp IS NULL OR s.token_exp > now()) AND (s.presence_enabled OR s.conn_id = $1)) r ON true`
)

const maxCalls = "5"

// sqlTrack enables presence, counts the call, upserts the entry and lists recipients in one statement.
var sqlTrack = `WITH rl AS (
  UPDATE realtime.subscriptions SET presence_enabled = presence_enabled OR (` + presenceRateCalls + `) <= ` + maxCalls + `,
    presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
  WHERE conn_id = $1 AND topic = $2 AND can_presence_write AND (token_exp IS NULL OR token_exp > now())
  RETURNING presence_calls, presence_key, private),
cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = $1 AND topic = $2),
old AS (SELECT phx_ref, meta FROM realtime.presence WHERE conn_id = $1 AND topic = $2),
up AS (
  INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
  SELECT $1, $2, rl.private, COALESCE(rl.presence_key, gen_random_uuid()::text), $3, $4::jsonb FROM rl WHERE rl.presence_calls <= ` + maxCalls + `
  ON CONFLICT (conn_id, topic) DO UPDATE SET phx_ref = EXCLUDED.phx_ref, meta = EXCLUDED.meta, updated_at = now()
  RETURNING key)
` + fmt.Sprintf(presenceRecipients, "up", "old")

// sqlUntrack counts the call, deletes the entry and lists recipients in one statement.
var sqlUntrack = `WITH rl AS (
  UPDATE realtime.subscriptions SET
    presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
  WHERE conn_id = $1 AND topic = $2 AND can_presence_write AND (token_exp IS NULL OR token_exp > now())
  RETURNING presence_calls, private),
cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = $1 AND topic = $2),
d AS (
  DELETE FROM realtime.presence WHERE conn_id = $1 AND topic = $2 AND EXISTS (SELECT 1 FROM rl WHERE presence_calls <= ` + maxCalls + `)
  RETURNING key, phx_ref, meta)
` + fmt.Sprintf(presenceRecipients, "d", "d")

// PresenceKey resolves config.presence.key; missing, null and "" generate a uuid v7.
func PresenceKey(raw json.RawMessage) (string, error) {
	r := bytes.TrimSpace(raw)
	var key string
	switch {
	case len(r) == 0 || string(r) == "null":
	case r[0] == '"':
		if err := json.Unmarshal(r, &key); err != nil {
			return "", errPresenceKeyType
		}
	case r[0] == '{' || r[0] == '[' || !json.Valid(r):
		return "", errPresenceKeyType
	default:
		key = string(r)
	}
	if len(key) > presenceKeyMax {
		return "", fmt.Errorf("PresenceKeyTooLarge: Presence key is %d bytes, the maximum is %d bytes", len(key), presenceKeyMax) //nolint:staticcheck // client-facing reason
	}
	if key == "" {
		u, err := uuid.NewV7()
		return u.String(), err
	}
	return key, nil
}

var errPresenceKeyType = errors.New("PresenceKeyInvalid: presence key must be a string") //nolint:staticcheck // client-facing reason

// NewPhxRef is 16 random bytes in base64url without padding.
func NewPhxRef() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Meta is one tracked entry; Fields holds the client's JSON object without server-owned keys.
type Meta struct {
	PhxRef, PhxRefPrev string
	Fields             json.RawMessage
}

func (m Meta) appendJSON(b []byte) []byte {
	b = append(b, `{"phx_ref":`...)
	b = append(b, mustJSON(m.PhxRef)...)
	if m.PhxRefPrev != "" {
		b = append(b, `,"phx_ref_prev":`...)
		b = append(b, mustJSON(m.PhxRefPrev)...)
	}
	if f := bytes.TrimSpace(m.Fields); len(f) > 2 && f[0] == '{' && f[len(f)-1] == '}' {
		b = append(b, ',')
		b = append(b, f[1:len(f)-1]...)
	}
	return append(b, '}')
}

func appendMetas(b []byte, byKey map[string][]Meta) []byte {
	b = append(b, '{')
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, k := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(append(b, mustJSON(k)...), `:{"metas":[`...)
		for j, m := range byKey[k] {
			if j > 0 {
				b = append(b, ',')
			}
			b = m.appendJSON(b)
		}
		b = append(b, `]}`...)
	}
	return append(b, '}')
}

func encodeState(rows []PresenceRow) json.RawMessage {
	byKey := make(map[string][]Meta, len(rows))
	for _, r := range rows {
		byKey[r.Key] = append(byKey[r.Key], Meta{PhxRef: r.PhxRef, Fields: r.Meta})
	}
	return appendMetas(nil, byKey)
}

func encodeDiff(joins, leaves map[string][]Meta) json.RawMessage {
	b := append([]byte(`{"joins":`), appendMetas(nil, joins)...)
	b = append(b, `,"leaves":`...)
	return append(appendMetas(b, leaves), '}')
}

var errPresencePayload = errors.New("Presence track payload must be a map") //nolint:staticcheck // client-facing reason

// parseMetaFields checks the payload is an object and strips the server-owned phx_ref keys.
func parseMetaFields(raw json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, errPresencePayload
	}
	delete(m, "phx_ref")
	delete(m, "phx_ref_prev")
	return json.Marshal(m)
}

// RegisterPresence installs the presence frame handler, state on join and leave diffs.
func RegisterPresence(e *Engine) {
	e.OnJoin(e.joinPresence)
	e.OnLeave(e.leavePresence)
}

func presenceRows(rows []map[string]any) []PresenceRow {
	out := make([]PresenceRow, len(rows))
	for i, r := range rows {
		out[i] = PresenceRow{Key: str(r["key"]), PhxRef: str(r["phx_ref"]), Meta: json.RawMessage(str(r["meta"]))}
	}
	return out
}

func presenceState(ctx context.Context, tx domain.Tx, topic string, private bool) ([]PresenceRow, error) {
	rows, err := tx.Query(ctx, sqlPresenceState, topic, private)
	return presenceRows(rows), err
}

func (e *Engine) joinPresence(ctx context.Context, tx domain.Tx, j *Join) error {
	if !j.Cfg.Presence.Enabled || !j.PresenceRead {
		return nil
	}
	rows, err := presenceState(ctx, tx, j.Sub.Topic, j.Sub.Private)
	if err != nil {
		return err
	}
	j.After = append(j.After, realtime.Outbound{Event: "presence_state", Data: encodeState(rows)})
	return nil
}

// leavePresence sends one presence_diff per topic with every leave in it.
func (e *Engine) leavePresence(ctx context.Context, tx domain.Tx, deleted []DeletedSub) []realtime.Outbound {
	var keys []TopicKey
	leaves := map[TopicKey]map[string][]Meta{}
	for _, d := range deleted {
		if d.Presence == nil {
			continue
		}
		k := TopicKey{d.Topic, d.Private}
		if leaves[k] == nil {
			leaves[k] = map[string][]Meta{}
			keys = append(keys, k)
		}
		leaves[k][d.Presence.Key] = append(leaves[k][d.Presence.Key], Meta{PhxRef: d.Presence.PhxRef, Fields: d.Presence.Meta})
	}
	if len(keys) == 0 {
		return nil
	}
	topics, priv := make([]string, len(keys)), make([]bool, len(keys))
	for i, k := range keys {
		topics[i], priv[i] = k.Topic, k.Private
	}
	rows, err := tx.Query(ctx, sqlPresenceLeaveRecipients, topics, priv)
	if err != nil {
		e.d.Logger.Warn("realtime presence leave recipients failed", "host", hostOf(ctx), "err", err)
		return nil
	}
	to := map[TopicKey][]realtime.Recipient{}
	for _, r := range rows {
		k := TopicKey{str(r["topic"]), boolean(r["private"])}
		to[k] = append(to[k], realtime.Recipient{Conn: str(r["conn_id"]), Topic: k.Topic, JoinRef: str(r["join_ref"])})
	}
	var out []realtime.Outbound
	for _, k := range keys {
		if len(to[k]) > 0 {
			out = append(out, realtime.Outbound{Event: "presence_diff", Data: encodeDiff(nil, leaves[k]), To: to[k]})
		}
	}
	return out
}

func replyIfRef(c chanID, status string, response any) []realtime.Outbound {
	if c.ref == "" {
		return nil
	}
	return []realtime.Outbound{reply(c, status, response)}
}

// presence handles a presence frame; track and untrack load the sub inside the topic-locked tx.
func (e *Engine) presence(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	c := chanOf(ev)
	var p struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	_ = json.Unmarshal(ev.Frame.Payload, &p)
	switch p.Event {
	case "track":
		return e.track(ctx, ev, c, p.Payload)
	case "untrack":
		return e.untrack(ctx, ev, c)
	}
	return e.withSub(ctx, ev, func(Sub) (realtime.Result, error) {
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{})}, nil
	})
}

// withSub runs fn for the matching subscription, or answers unmatched topic.
func (e *Engine) withSub(ctx context.Context, ev realtime.Event, fn func(Sub) (realtime.Result, error)) (realtime.Result, error) {
	sub, err := e.loadSub(ctx, ev.Conn, ev.Frame.Topic)
	if err != nil {
		return realtime.Result{}, err
	}
	if sub == nil || sub.JoinRef != deref(ev.Frame.JoinRef) {
		return unmatchedTopic(ev), nil
	}
	return fn(sub.Sub)
}

type presenceOutcome struct {
	calls            int64
	key, oldRef      string
	oldMeta          json.RawMessage
	wasEnabled       bool
	to               []Target
	trackerInTargets bool
	state            []PresenceRow
}

func parsePresenceOutcome(rows []map[string]any, conn, topic string) presenceOutcome {
	var o presenceOutcome
	if len(rows) == 0 {
		return o
	}
	h := rows[0]
	o.calls, _ = integer(h["calls"])
	o.key, o.oldRef, o.oldMeta, o.wasEnabled = str(h["key"]), str(h["old_ref"]), json.RawMessage(str(h["old_meta"])), boolean(h["was_enabled"])
	for _, r := range rows {
		c := str(r["conn_id"])
		if c == "" {
			continue
		}
		o.trackerInTargets = o.trackerInTargets || c == conn
		o.to = append(o.to, Target{
			Recipient: realtime.Recipient{Conn: c, Topic: topic, JoinRef: str(r["join_ref"])},
			GatewayID: str(r["gateway_id"]), URL: str(r["url"]),
		})
	}
	return o
}

// run loads the sub and executes a track or untrack statement in one topic-locked tx; sub is nil when unmatched.
func (e *Engine) run(ctx context.Context, ev realtime.Event, sql string, wantState bool, args ...any) (sub *Sub, o presenceOutcome, err error) {
	topic := ev.Frame.Topic
	err = e.WithTopicLock(ctx, []TopicKey{{topic, false}, {topic, true}}, func(tx domain.Tx) error {
		rows, err := tx.Query(ctx, sqlGetSub, ev.Conn, topic)
		if err != nil || len(rows) == 0 {
			return err
		}
		row, err := parseSubRow(rows[0])
		if err != nil || row.JoinRef != deref(ev.Frame.JoinRef) {
			return err
		}
		rows, err = tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		sub = &row.Sub
		o = parsePresenceOutcome(rows, ev.Conn, topic)
		if wantState && o.calls > 0 && o.calls <= presenceMaxCalls && !o.wasEnabled && o.trackerInTargets {
			o.state, err = presenceState(ctx, tx, topic, row.Private)
		}
		return err
	})
	return sub, o, err
}

func (e *Engine) closePresence(ctx context.Context, ev realtime.Event, s Sub, message string) (realtime.Result, error) {
	return e.closeChannel(ctx, ev, s, systemMsg(chanOf(ev), "error", message))
}

// settle turns a finished statement into denial, close or the reply plus diff.
func (e *Engine) settle(ctx context.Context, ev realtime.Event, s *Sub, o presenceOutcome, err error, diff json.RawMessage) (realtime.Result, error) {
	c := chanOf(ev)
	switch {
	case err != nil:
		e.d.Logger.Warn("realtime presence failed", "host", hostOf(ctx), "conn_id", ev.Conn, "topic", c.topic, "err", err)
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{"reason": "UnableToConnectToProject"})}, nil
	case s == nil:
		return unmatchedTopic(ev), nil
	case o.calls == 0:
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{})}, nil
	case o.calls > presenceMaxCalls:
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "presence")
		return e.closePresence(ctx, ev, *s, "Client presence rate limit exceeded")
	}
	msgs := replyIfRef(c, "ok", map[string]any{})
	if o.state != nil {
		msgs = append(msgs, realtime.Outbound{Event: "presence_state", Data: encodeState(o.state), To: c.noRef().to()})
	}
	if diff != nil && len(o.to) > 0 {
		mine, rerr := e.Route(ctx, s.GatewayID, []RoutedMsg{{Event: "presence_diff", Data: diff, To: o.to}})
		if rerr != nil {
			e.d.Logger.Warn("realtime presence diff failed", "host", hostOf(ctx), "topic", c.topic, "err", rerr)
		}
		msgs = append(msgs, mine...)
	}
	return realtime.Result{Messages: msgs}, nil
}

func (e *Engine) track(ctx context.Context, ev realtime.Event, c chanID, raw json.RawMessage) (realtime.Result, error) {
	if limit := e.limits().MaxPayload; limit > 0 && len(raw) > limit {
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		return e.withSub(ctx, ev, func(s Sub) (realtime.Result, error) {
			return e.closePresence(ctx, ev, s, "Track message size exceeded")
		})
	}
	fields, err := parseMetaFields(raw)
	if err != nil {
		return e.withSub(ctx, ev, func(Sub) (realtime.Result, error) {
			return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{"reason": err.Error()})}, nil
		})
	}
	ref := NewPhxRef()
	s, o, err := e.run(ctx, ev, sqlTrack, true, ev.Conn, c.topic, ref, string(fields))
	var diff json.RawMessage
	if err == nil && s != nil && o.calls > 0 && o.calls <= presenceMaxCalls {
		var leaves map[string][]Meta
		if o.oldRef != "" {
			leaves = map[string][]Meta{o.key: {{PhxRef: o.oldRef, Fields: o.oldMeta}}}
		}
		diff = encodeDiff(map[string][]Meta{o.key: {{PhxRef: ref, PhxRefPrev: o.oldRef, Fields: fields}}}, leaves)
	}
	return e.settle(ctx, ev, s, o, err, diff)
}

func (e *Engine) untrack(ctx context.Context, ev realtime.Event, c chanID) (realtime.Result, error) {
	s, o, err := e.run(ctx, ev, sqlUntrack, false, ev.Conn, c.topic)
	var diff json.RawMessage
	if o.oldRef != "" {
		diff = encodeDiff(nil, map[string][]Meta{o.key: {{PhxRef: o.oldRef, Fields: o.oldMeta}}})
	}
	return e.settle(ctx, ev, s, o, err, diff)
}
