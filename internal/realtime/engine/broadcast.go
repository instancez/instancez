package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	maxPersistTTL = 259200
	maxEventLen   = 255
	topicPrefix   = "realtime:"
)

const (
	sqlEnsurePartition = `SELECT realtime._ensure_partition()`

	sqlInsertMessage = `INSERT INTO realtime.messages (topic, extension, payload, binary_payload, event, private, skip_broadcast, expires_at)
VALUES ($1, 'broadcast', $2::jsonb, $3, $4, $5, true, timezone('utc', clock_timestamp()) + $6::int * interval '1 second')
RETURNING id::text AS id`

	sqlRecipients = `SELECT s.topic, s.private, s.conn_id, s.join_ref, s.gateway_id, s.host, g.url
FROM realtime.subscriptions s
JOIN realtime.gateways g ON g.id = s.gateway_id AND g.boot = s.boot AND g.lease_expires > now()
WHERE (s.topic, s.private) IN (SELECT * FROM unnest($1::text[], $2::boolean[])) AND s.can_read
  AND (s.token_exp IS NULL OR s.token_exp > now())
  AND ($3 OR s.conn_id <> $4)`
)

// ErrInvalidTTL is a persist ttl outside 1..259200 seconds or not an integer.
var ErrInvalidTTL = errors.New("persist ttl must be a positive integer of seconds from 1 to 259200")

// ParsePersistTTL maps persist and an optional ttl to seconds; persist without ttl is the 72 h maximum.
func ParsePersistTTL(persist bool, ttl *int) (int, error) {
	switch {
	case !persist:
		return 0, nil
	case ttl == nil:
		return maxPersistTTL, nil
	case *ttl < 1 || *ttl > maxPersistTTL:
		return 0, ErrInvalidTTL
	}
	return *ttl, nil
}

// ParsePersist reads meta.persist: true, {} and {ttl:null} mean the 72 h maximum.
func ParsePersist(meta json.RawMessage) (ttl int, set bool, err error) {
	if m := bytes.TrimSpace(meta); len(m) == 0 || string(m) == "null" {
		return 0, false, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(meta, &m) != nil {
		return 0, true, ErrInvalidTTL
	}
	raw, ok := m["persist"]
	if !ok {
		return 0, false, nil
	}
	switch string(raw) {
	case "false", "null":
		return 0, false, nil
	case "true":
		ttl, err = ParsePersistTTL(true, nil)
		return ttl, true, err
	}
	var opts map[string]json.RawMessage
	if json.Unmarshal(raw, &opts) != nil || opts == nil {
		return 0, true, ErrInvalidTTL
	}
	t := string(opts["ttl"])
	if t == "" || t == "null" {
		ttl, err = ParsePersistTTL(true, nil)
		return ttl, true, err
	}
	n, convErr := strconv.Atoi(t)
	if convErr != nil {
		return 0, true, ErrInvalidTTL
	}
	ttl, err = ParsePersistTTL(true, &n)
	return ttl, true, err
}

type message struct {
	topic   string // without the realtime: prefix
	private bool
	event   string
	data    json.RawMessage
	bin     []byte
	id      string
}

func (m message) isBinary() bool { return m.bin != nil }

func (m message) size() int {
	if m.isBinary() {
		return len(m.bin)
	}
	return len(m.data)
}

func (m message) routed(to []Target) RoutedMsg {
	data := append([]byte(`{"event":`), mustJSON(m.event)...)
	r := RoutedMsg{Event: "broadcast", To: to}
	if m.isBinary() {
		r.Binary = true
		r.BinaryB64 = base64.StdEncoding.EncodeToString(m.bin)
	} else {
		data = append(append(data, `,"payload":`...), m.data...)
	}
	r.Data = append(data, '}')
	if m.id != "" {
		r.Meta = mustJSON(map[string]string{"id": m.id})
	}
	return r
}

func validEvent(event string) bool {
	return len(event) >= 1 && len(event) <= maxEventLen && utf8.ValidString(event)
}

func (e *Engine) onBroadcast(ctx context.Context, s Sub, f realtime.Frame) (realtime.Result, error) {
	c := chanID{conn: s.Conn, topic: f.Topic, joinRef: s.JoinRef, ref: deref(f.Ref)}
	var p struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
		Meta    json.RawMessage `json:"meta"`
	}
	if json.Unmarshal(f.Payload, &p) != nil {
		return realtime.Result{}, nil
	}
	var bin []byte
	if f.Binary {
		var err error
		if bin, err = base64.StdEncoding.DecodeString(f.PayloadB64); err != nil {
			return realtime.Result{}, nil
		}
		if bin == nil {
			bin = []byte{}
		}
		p.Payload = nil
	}
	ttl, _, perr := ParsePersist(p.Meta)
	var (
		mine   []realtime.Outbound
		ackErr string
		err    error
	)
	if perr != nil {
		ackErr = "persistence_invalid_ttl"
	} else {
		_, ackErr, mine, err = e.broadcast(ctx, s.GatewayID, &s, s.SubTopic, s.Private, p.Event, p.Payload, bin, ttl)
		if err != nil {
			e.d.Logger.Warn("realtime broadcast failed", "host", hostOf(ctx), "conn_id", s.Conn, "topic", f.Topic, "err", err)
			ackErr = "unable_to_connect_to_project"
		}
	}
	res := realtime.Result{Messages: mine}
	if s.Ack && c.ref != "" {
		if ackErr == "" {
			res.Messages = append(res.Messages, reply(c, "ok", map[string]any{}))
		} else {
			res.Messages = append(res.Messages, reply(c, "error", map[string]any{"error": ackErr}))
		}
	}
	return res, nil
}

// Broadcast sends one message from a sender already authorized on topic (no realtime: prefix).
// It returns the stored id and an ack error code; err is a database failure.
func (e *Engine) Broadcast(ctx context.Context, from *Sub, topic string, private bool, event string, data json.RawMessage, bin []byte, persistTTL int) (msgID string, ackErr string, err error) {
	msgID, ackErr, _, err = e.broadcast(ctx, "", from, topic, private, event, data, bin, persistTTL)
	return msgID, ackErr, err
}

func (e *Engine) broadcast(ctx context.Context, callerGW string, from *Sub, topic string, private bool, event string, data json.RawMessage, bin []byte, persistTTL int) (id, ackErr string, mine []realtime.Outbound, err error) {
	msg, ackErr, ok := e.prepare(ctx, from, topic, private, event, data, bin, persistTTL)
	if !ok {
		return "", ackErr, nil, nil
	}
	mine, err = e.fanOut(ctx, callerGW, []message{msg}, from.Self, from.Conn)
	if err != nil {
		return "", "", nil, err
	}
	return msg.id, ackErr, mine, nil
}

// prepare validates and persists one message; ok is false when it must not be delivered.
func (e *Engine) prepare(ctx context.Context, from *Sub, topic string, private bool, event string, data json.RawMessage, bin []byte, persistTTL int) (msg message, ackErr string, ok bool) {
	switch {
	case from == nil || !from.CanWrite || (from.TokenExp != nil && !from.TokenExp.After(e.d.Now())):
		return msg, "unauthorized", false
	case !validEvent(event):
		return msg, "invalid_event", false
	}
	if bin == nil {
		if len(data) == 0 {
			data = json.RawMessage("null")
		}
		if !json.Valid(data) {
			return msg, "invalid_payload", false
		}
	}
	msg = message{topic: topic, private: private, event: event, data: data, bin: bin}
	if limit := e.limits().MaxPayload; limit > 0 && msg.size() > limit {
		e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		return msg, "payload_size_exceeded", false
	}
	if persistTTL > 0 {
		switch {
		case !private || !from.CanPersist:
			ackErr = "persistence_unauthorized"
		default:
			var err error
			if msg.id, err = e.persist(ctx, msg, persistTTL); err != nil {
				e.d.Logger.Warn("realtime persist failed", "host", hostOf(ctx), "topic", topic, "err", err)
				msg.id, ackErr = "", "persistence_failed"
			}
		}
	}
	return msg, ackErr, true
}

// fanOut fans msgs out with one recipients query for all their topics.
func (e *Engine) fanOut(ctx context.Context, callerGW string, msgs []message, self bool, conn string) ([]realtime.Outbound, error) {
	keys := make([]TopicKey, 0, len(msgs))
	for _, m := range msgs {
		if k := (TopicKey{topicPrefix + m.topic, m.private}); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	targets, err := e.recipients(ctx, keys, self, conn)
	if err != nil {
		return nil, err
	}
	var routed []RoutedMsg
	for _, m := range msgs {
		if to := targets[TopicKey{topicPrefix + m.topic, m.private}]; len(to) > 0 {
			routed = append(routed, m.routed(to))
		}
	}
	var mine []realtime.Outbound
	if len(routed) > 0 {
		if mine, err = e.Route(ctx, callerGW, routed); err != nil {
			return nil, err
		}
	}
	path := "serve"
	if callerGW == "" {
		path = "rest"
	}
	e.d.Metrics.Add("instancez_realtime_broadcasts_total", int64(len(msgs)), path)
	return mine, nil
}

// Send is one REST message with its already-resolved sender.
type Send struct {
	From    *Sub
	Topic   string
	Private bool
	Event   string
	Data    json.RawMessage
	Bin     []byte
	TTL     int
}

// SendResult is the per-message outcome of broadcastMany.
type SendResult struct{ ID, AckErr string }

// broadcastMany sends REST messages with one recipients query and one fan-out for the whole batch.
func (e *Engine) broadcastMany(ctx context.Context, sends []Send) ([]SendResult, error) {
	res := make([]SendResult, len(sends))
	var msgs []message
	for i, s := range sends {
		msg, ackErr, ok := e.prepare(ctx, s.From, s.Topic, s.Private, s.Event, s.Data, s.Bin, s.TTL)
		res[i] = SendResult{ID: msg.id, AckErr: ackErr}
		if ok {
			msgs = append(msgs, msg)
		}
	}
	if len(msgs) == 0 {
		return res, nil
	}
	if _, err := e.fanOut(ctx, "", msgs, true, ""); err != nil {
		return nil, err
	}
	return res, nil
}

// Limits returns the effective realtime limits.
func (e *Engine) Limits() realtime.Limits { return e.limits() }

// PublicChannelsEnabled reports whether public channels are allowed.
func (e *Engine) PublicChannelsEnabled() bool { return e.realtimeConfig().PublicChannelsEnabled() }

// ErrUnauthorized is a missing, invalid or expired REST credential.
var ErrUnauthorized = errors.New("unauthorized")

// AuthenticateREST resolves an apikey and optional bearer; a bearer overrides the apikey and never falls back to anon.
func (e *Engine) AuthenticateREST(ctx context.Context, apikey, bearer string) (domain.Session, *time.Time, error) {
	id, err := e.identify(ctx, apikey, bearer)
	var af *authFailure
	if errors.As(err, &af) {
		return domain.Session{}, nil, ErrUnauthorized
	}
	if err != nil {
		return domain.Session{}, nil, err
	}
	var exp *time.Time
	if id.exp > 0 {
		t := time.Unix(id.exp, 0)
		exp = &t
	}
	return id.session, exp, nil
}

func (e *Engine) persist(ctx context.Context, m message, ttl int) (string, error) {
	var id string
	err := e.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		if _, err := tx.Query(ctx, sqlEnsurePartition); err != nil {
			return err
		}
		var payload, bin any
		if m.isBinary() {
			bin = m.bin
		} else {
			payload = string(m.data)
		}
		row, err := tx.QueryRow(ctx, sqlInsertMessage, m.topic, payload, bin, m.event, m.private, ttl)
		if err != nil {
			return err
		}
		if row == nil {
			return fmt.Errorf("insert returned no row")
		}
		id = str(row["id"])
		return nil
	})
	return id, err
}

// recipients finds every readable subscriber of the given topics in one query.
func (e *Engine) recipients(ctx context.Context, keys []TopicKey, self bool, conn string) (map[TopicKey][]Target, error) {
	topics := make([]string, len(keys))
	priv := make([]bool, len(keys))
	for i, k := range keys {
		topics[i], priv[i] = k.Topic, k.Private
	}
	rows, err := e.query(ctx, sqlRecipients, topics, priv, self, conn)
	if err != nil {
		return nil, err
	}
	out := make(map[TopicKey][]Target, len(keys))
	for _, r := range rows {
		k := TopicKey{Topic: str(r["topic"]), Private: boolean(r["private"])}
		out[k] = append(out[k], Target{
			Recipient: realtime.Recipient{Conn: str(r["conn_id"]), Topic: k.Topic, JoinRef: str(r["join_ref"])},
			GatewayID: str(r["gateway_id"]), URL: str(r["url"]), Host: str(r["host"]),
		})
	}
	return out, nil
}

type sentRow struct {
	ID            string          `json:"id"`
	Topic         string          `json:"topic"`
	Event         string          `json:"event"`
	Private       bool            `json:"private"`
	Payload       json.RawMessage `json:"payload"`
	BinaryPayload *string         `json:"binary_payload"`
}

// dispatchMessages delivers committed realtime.send rows; it never returns an error.
func (e *Engine) dispatchMessages(ctx context.Context, rows []domain.Captured) {
	if len(rows) == 0 {
		return
	}
	limit := e.limits().MaxPayload
	var (
		msgs []message
		keys []TopicKey
	)
	for _, r := range rows {
		var s sentRow
		if err := json.Unmarshal(r.New, &s); err != nil || s.Topic == "" || !validEvent(s.Event) {
			e.d.Logger.Warn("realtime message row is unusable", "host", hostOf(ctx), "id", s.ID)
			continue
		}
		m := message{topic: s.Topic, private: s.Private, event: s.Event, data: s.Payload, id: s.ID}
		if len(m.data) == 0 {
			m.data = json.RawMessage("null")
		}
		if s.BinaryPayload != nil {
			b, err := base64.StdEncoding.DecodeString(*s.BinaryPayload)
			if err != nil {
				e.d.Logger.Warn("realtime message binary is not base64", "host", hostOf(ctx), "id", s.ID)
				continue
			}
			m.bin, m.data = append([]byte{}, b...), nil
		}
		if limit > 0 && m.size() > limit {
			e.d.Metrics.Inc("instancez_realtime_rate_limited_total", "payload")
			e.d.Logger.Warn("realtime message exceeds max_payload", "host", hostOf(ctx), "id", s.ID)
			continue
		}
		msgs = append(msgs, m)
		if k := (TopicKey{topicPrefix + m.topic, m.private}); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if len(msgs) == 0 {
		return
	}
	targets, err := e.recipients(ctx, keys, true, "")
	if err != nil {
		e.d.Logger.Warn("realtime message recipients failed", "host", hostOf(ctx), "err", err)
		return
	}
	var out []RoutedMsg
	for _, m := range msgs {
		if to := targets[TopicKey{topicPrefix + m.topic, m.private}]; len(to) > 0 {
			out = append(out, m.routed(to))
			e.d.Metrics.Inc("instancez_realtime_broadcasts_total", "db")
		}
	}
	e.routeLogged(ctx, out)
}
