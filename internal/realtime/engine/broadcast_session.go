package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/instancez/instancez/internal/realtime"
)

func (e *sessions) onBroadcast(ctx context.Context, s Sub, f realtime.Frame) (realtime.Result, error) {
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
func (e *sessions) Broadcast(ctx context.Context, from *Sub, topic string, private bool, event string, data json.RawMessage, bin []byte, persistTTL int) (msgID string, ackErr string, err error) {
	msgID, ackErr, _, err = e.disp.broadcast(ctx, "", from, topic, private, event, data, bin, persistTTL)
	return msgID, ackErr, err
}
