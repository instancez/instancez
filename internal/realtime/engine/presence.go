package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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
WHERE p.topic = $1 AND p.private = $2
ORDER BY p.key, p.updated_at`

	sqlPresenceLeaveRecipients = `SELECT s.topic, s.private, s.conn_id, s.join_ref FROM realtime.subscriptions s
WHERE (s.topic, s.private) IN (SELECT * FROM unnest($1::text[], $2::boolean[])) AND s.presence_enabled AND s.can_presence_read`

	presenceRateWindow = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_window ELSE now() END`
	presenceRateCalls  = `CASE WHEN presence_window > now() - interval '30 seconds' THEN presence_calls + 1 ELSE 1 END`

	presenceRecipients = `SELECT (SELECT presence_calls FROM rl) AS calls, (SELECT key FROM %[1]s) AS key,
  (SELECT phx_ref FROM %[2]s) AS old_ref, (SELECT meta::text FROM %[2]s) AS old_meta,
  (SELECT presence_enabled FROM cur) AS was_enabled, r.conn_id, r.join_ref, r.gateway_id, r.url
FROM (SELECT 1) one LEFT JOIN (
  SELECT s.conn_id, s.join_ref, s.gateway_id, g.url
  FROM realtime.subscriptions s JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
  WHERE s.topic = $2 AND s.private = (SELECT private FROM rl) AND s.can_presence_read
    AND (s.presence_enabled OR s.conn_id = $1)) r ON true`
)

// sqlTrack enables presence, counts the call, upserts the entry and lists recipients in one statement.
var sqlTrack = `WITH rl AS (
  UPDATE realtime.subscriptions SET presence_enabled = true,
    presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
  WHERE conn_id = $1 AND topic = $2 AND can_presence_write
  RETURNING presence_calls, presence_key, private),
cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = $1 AND topic = $2),
old AS (SELECT phx_ref, meta FROM realtime.presence WHERE conn_id = $1 AND topic = $2),
up AS (
  INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
  SELECT $1, $2, rl.private, COALESCE(rl.presence_key, gen_random_uuid()::text), $3, $4::jsonb FROM rl WHERE rl.presence_calls <= 5
  ON CONFLICT (conn_id, topic) DO UPDATE SET phx_ref = EXCLUDED.phx_ref, meta = EXCLUDED.meta, updated_at = now()
  RETURNING key)
` + fmt.Sprintf(presenceRecipients, "up", "old")

// sqlUntrack counts the call, deletes the entry and lists recipients in one statement.
var sqlUntrack = `WITH rl AS (
  UPDATE realtime.subscriptions SET
    presence_calls = ` + presenceRateCalls + `, presence_window = ` + presenceRateWindow + `
  WHERE conn_id = $1 AND topic = $2 AND can_presence_write
  RETURNING presence_calls, private),
cur AS (SELECT presence_enabled FROM realtime.subscriptions WHERE conn_id = $1 AND topic = $2),
d AS (
  DELETE FROM realtime.presence WHERE conn_id = $1 AND topic = $2 AND EXISTS (SELECT 1 FROM rl WHERE presence_calls <= 5)
  RETURNING key, phx_ref, meta)
` + fmt.Sprintf(presenceRecipients, "d", "d")

// PresenceKeyError is a join-time presence key rejection.
type PresenceKeyError struct{ Reason string }

func (e *PresenceKeyError) Error() string { return e.Reason }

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
		return "", &PresenceKeyError{fmt.Sprintf("PresenceKeyTooLarge: Presence key is %d bytes, the maximum is %d bytes", len(key), presenceKeyMax)}
	}
	if key == "" {
		u, err := uuid.NewV7()
		return u.String(), err
	}
	return key, nil
}

var errPresenceKeyType = &PresenceKeyError{"PresenceKeyInvalid: presence key must be a string"}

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

// presenceReason is a client-facing reason that doubles as an error.
type presenceReason string

func (r presenceReason) Error() string { return string(r) }

const errPresencePayload presenceReason = "Presence track payload must be a map"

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
	e.Handle("presence", e.onPresence)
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

func (e *Engine) onPresence(ctx context.Context, s Sub, f realtime.Frame) (realtime.Result, error) {
	c := chanID{conn: s.Conn, topic: f.Topic, joinRef: s.JoinRef, ref: deref(f.Ref)}
	var p struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	_ = json.Unmarshal(f.Payload, &p)
	switch p.Event {
	case "track":
		return e.track(ctx, s, f, c, p.Payload)
	case "untrack":
		return e.untrack(ctx, s, f, c)
	}
	return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{})}, nil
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

func parsePresenceOutcome(rows []map[string]any, s Sub, topic string) presenceOutcome {
	var o presenceOutcome
	if len(rows) == 0 {
		return o
	}
	h := rows[0]
	o.calls, _ = integer(h["calls"])
	o.key, o.oldRef, o.oldMeta, o.wasEnabled = str(h["key"]), str(h["old_ref"]), json.RawMessage(str(h["old_meta"])), boolean(h["was_enabled"])
	for _, r := range rows {
		conn := str(r["conn_id"])
		if conn == "" {
			continue
		}
		o.trackerInTargets = o.trackerInTargets || conn == s.Conn
		o.to = append(o.to, Target{
			Recipient: realtime.Recipient{Conn: conn, Topic: topic, JoinRef: str(r["join_ref"])},
			GatewayID: str(r["gateway_id"]), URL: str(r["url"]),
		})
	}
	return o
}

// run executes a track or untrack statement under the topic lock.
func (e *Engine) run(ctx context.Context, s Sub, topic, sql string, wantState bool, args ...any) (presenceOutcome, error) {
	var o presenceOutcome
	err := e.WithTopicLock(ctx, []TopicKey{{topic, s.Private}}, func(tx domain.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		o = parsePresenceOutcome(rows, s, topic)
		if wantState && o.calls > 0 && o.calls <= presenceMaxCalls && !o.wasEnabled && o.trackerInTargets {
			o.state, err = presenceState(ctx, tx, topic, s.Private)
		}
		return err
	})
	return o, err
}

func (e *Engine) closePresence(ctx context.Context, s Sub, f realtime.Frame, c chanID, message string) (realtime.Result, error) {
	ev := realtime.Event{Conn: s.Conn, Gateway: realtime.GatewayRef{ID: s.GatewayID}, Frame: &f}
	return e.closeChannel(ctx, ev, s, systemMsg(c, "error", message))
}

// settle turns a finished statement into denial, close or the reply plus diff.
func (e *Engine) settle(ctx context.Context, s Sub, f realtime.Frame, c chanID, o presenceOutcome, err error, diff func() json.RawMessage) (realtime.Result, error) {
	switch {
	case err != nil:
		e.d.Logger.Warn("realtime presence failed", "host", hostOf(ctx), "conn_id", s.Conn, "topic", f.Topic, "err", err)
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{"reason": "UnableToConnectToProject"})}, nil
	case o.calls == 0:
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{})}, nil
	case o.calls > presenceMaxCalls:
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "presence")
		return e.closePresence(ctx, s, f, c, "Client presence rate limit exceeded")
	}
	msgs := replyIfRef(c, "ok", map[string]any{})
	if o.state != nil {
		msgs = append(msgs, realtime.Outbound{Event: "presence_state", Data: encodeState(o.state), To: c.noRef().to()})
	}
	if d := diff(); d != nil && len(o.to) > 0 {
		mine, rerr := e.Route(ctx, s.GatewayID, []RoutedMsg{{Event: "presence_diff", Data: d, To: o.to}})
		if rerr != nil {
			return realtime.Result{}, rerr
		}
		msgs = append(msgs, mine...)
	}
	return realtime.Result{Messages: msgs}, nil
}

func (e *Engine) track(ctx context.Context, s Sub, f realtime.Frame, c chanID, raw json.RawMessage) (realtime.Result, error) {
	if limit := e.limits().MaxPayload; limit > 0 && len(raw) > limit {
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		return e.closePresence(ctx, s, f, c, "Track message size exceeded")
	}
	fields, err := parseMetaFields(raw)
	if err != nil {
		return realtime.Result{Messages: replyIfRef(c, "error", map[string]any{"reason": err.Error()})}, nil
	}
	ref := NewPhxRef()
	o, err := e.run(ctx, s, f.Topic, sqlTrack, true, s.Conn, f.Topic, ref, string(fields))
	return e.settle(ctx, s, f, c, o, err, func() json.RawMessage {
		var leaves map[string][]Meta
		if o.oldRef != "" {
			leaves = map[string][]Meta{o.key: {{PhxRef: o.oldRef, Fields: o.oldMeta}}}
		}
		return encodeDiff(map[string][]Meta{o.key: {{PhxRef: ref, PhxRefPrev: o.oldRef, Fields: fields}}}, leaves)
	})
}

func (e *Engine) untrack(ctx context.Context, s Sub, f realtime.Frame, c chanID) (realtime.Result, error) {
	o, err := e.run(ctx, s, f.Topic, sqlUntrack, false, s.Conn, f.Topic)
	return e.settle(ctx, s, f, c, o, err, func() json.RawMessage {
		if o.oldRef == "" {
			return nil
		}
		return encodeDiff(nil, map[string][]Meta{o.key: {{PhxRef: o.oldRef, Fields: o.oldMeta}}})
	})
}
