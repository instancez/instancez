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
	"github.com/instancez/instancez/internal/realtime/schema"
)

const (
	presenceKeyMax   = 1024
	presenceMaxCalls = schema.PresenceMaxCalls
)

const (
	sqlPresence = `SELECT realtime._presence($1::jsonb)::text AS r`

	sqlPresenceLeaveRecipients = `SELECT s.topic, s.private, s.conn_id, s.join_ref FROM realtime.subscriptions s
WHERE (s.topic, s.private) IN (SELECT * FROM unnest($1::text[], $2::boolean[])) AND s.presence_enabled AND s.can_presence_read
  AND (s.token_exp IS NULL OR s.token_exp > now())`
)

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

// RegisterPresence installs the presence leave diffs.
func RegisterPresence(e *Engine) { e.OnLeave(e.leavePresence) }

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

type presenceArgs struct {
	ConnID    string          `json:"conn_id"`
	Topic     string          `json:"topic"`
	JoinRef   string          `json:"join_ref"`
	Op        string          `json:"op"`
	PhxRef    string          `json:"phx_ref,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	WantState bool            `json:"want_state"`
}

type presenceRow struct {
	Matched          bool            `json:"matched"`
	GatewayID        string          `json:"gateway_id"`
	Private          bool            `json:"private"`
	Calls            int64           `json:"calls"`
	Key              string          `json:"key"`
	OldRef           string          `json:"old_ref"`
	OldMeta          json.RawMessage `json:"old_meta"`
	WasEnabled       bool            `json:"was_enabled"`
	TrackerInTargets bool            `json:"tracker_in_targets"`
	To               []struct {
		ConnID    string `json:"conn_id"`
		JoinRef   string `json:"join_ref"`
		GatewayID string `json:"gateway_id"`
		Host      string `json:"host"`
		URL       string `json:"url"`
	} `json:"to"`
	State []PresenceRow `json:"state"`
}

// run calls realtime._presence in one tx; sub is nil when the subscription is missing or its join_ref is stale.
func (e *Engine) run(ctx context.Context, ev realtime.Event, a presenceArgs) (sub *Sub, o presenceOutcome, err error) {
	topic := ev.Frame.Topic
	a.ConnID, a.Topic, a.JoinRef = ev.Conn, topic, deref(ev.Frame.JoinRef)
	args, err := json.Marshal(a)
	if err != nil {
		return nil, o, err
	}
	var r presenceRow
	err = e.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		rows, err := tx.Query(ctx, sqlPresence, string(args))
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return errors.New("realtime._presence returned no row")
		}
		if err := json.Unmarshal([]byte(str(rows[0]["r"])), &r); err != nil {
			return fmt.Errorf("realtime._presence result: %w", err)
		}
		return nil
	})
	if err != nil || !r.Matched {
		return nil, o, err
	}
	sub = &Sub{Conn: ev.Conn, Topic: topic, SubTopic: subTopic(topic), JoinRef: a.JoinRef, GatewayID: r.GatewayID, Private: r.Private}
	o = presenceOutcome{calls: r.Calls, key: r.Key, oldRef: r.OldRef, oldMeta: r.OldMeta, wasEnabled: r.WasEnabled, trackerInTargets: r.TrackerInTargets, state: r.State}
	for _, t := range r.To {
		o.to = append(o.to, Target{
			Recipient: realtime.Recipient{Conn: t.ConnID, Topic: topic, JoinRef: t.JoinRef},
			GatewayID: t.GatewayID, URL: t.URL, Host: t.Host,
		})
	}
	return sub, o, nil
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
	s, o, err := e.run(ctx, ev, presenceArgs{Op: "track", PhxRef: ref, Meta: fields, WantState: true})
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
	s, o, err := e.run(ctx, ev, presenceArgs{Op: "untrack"})
	var diff json.RawMessage
	if o.oldRef != "" {
		diff = encodeDiff(nil, map[string][]Meta{o.key: {{PhxRef: o.oldRef, Fields: o.oldMeta}}})
	}
	return e.settle(ctx, ev, s, o, err, diff)
}
