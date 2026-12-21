package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// RESTSend is one REST broadcast message.
type RESTSend struct {
	Topic   string // without the realtime: prefix
	Private bool
	Event   string
	Data    json.RawMessage
	Bin     []byte
	TTL     int
}

// BroadcastREST authorizes each distinct (Topic, Private) once as sess, then sends in order.
func (e *Engine) BroadcastREST(ctx context.Context, host string, sess domain.Session, exp *time.Time, msgs []RESTSend) ([]SendResult, error) {
	ctx = withHost(ctx, host)
	subs := make(map[TopicKey]*Sub, len(msgs))
	sends := make([]send, len(msgs))
	for i, m := range msgs {
		k := TopicKey{Topic: m.Topic, Private: m.Private}
		s, ok := subs[k]
		if !ok {
			s = &Sub{
				Topic: topicPrefix + m.Topic, SubTopic: m.Topic, Private: m.Private, Self: true,
				Session: sess, TokenExp: exp, CanWrite: true,
			}
			if m.Private {
				_, w, err := e.authorizeTopic(ctx, *s, nil, []string{"broadcast", "persistence"})
				if err != nil {
					return nil, err
				}
				s.CanWrite, s.CanPersist = w[0], w[1]
			}
			subs[k] = s
		}
		sends[i] = send{From: s, Topic: m.Topic, Private: m.Private, Event: m.Event, Data: m.Data, Bin: m.Bin, TTL: m.TTL}
	}
	return e.disp.broadcastMany(ctx, sends)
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
		_, ackErr, mine, err = e.disp.broadcast(ctx, s.GatewayID, &s, s.SubTopic, s.Private, p.Event, p.Payload, bin, ttl)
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
	msgID, ackErr, _, err = e.disp.broadcast(ctx, "", from, topic, private, event, data, bin, persistTTL)
	return msgID, ackErr, err
}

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
