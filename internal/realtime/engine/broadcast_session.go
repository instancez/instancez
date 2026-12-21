package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/instancez/instancez/internal/realtime"
)

func (s *sessions) onBroadcast(ctx context.Context, sub Sub, f realtime.Frame) (realtime.Result, error) {
	c := chanID{conn: sub.Conn, topic: f.Topic, joinRef: sub.JoinRef, ref: deref(f.Ref)}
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
	ttl, _, perr := parsePersist(p.Meta)
	var (
		mine   []realtime.Outbound
		ackErr string
		err    error
	)
	if perr != nil {
		ackErr = "persistence_invalid_ttl"
	} else {
		ackErr, mine, err = s.disp.broadcast(ctx, sub.GatewayID, send{From: &sub, RESTSend: RESTSend{Topic: sub.SubTopic, Private: sub.Private, Event: p.Event, Data: p.Payload, Bin: bin, TTL: ttl}})
		if err != nil {
			s.d.Logger.Warn("realtime broadcast failed", "host", hostOf(ctx), "conn_id", sub.Conn, "topic", f.Topic, "err", err)
			ackErr = "unable_to_connect_to_project"
		}
	}
	res := realtime.Result{Messages: mine}
	if sub.Ack && c.ref != "" {
		if ackErr == "" {
			res.Messages = append(res.Messages, reply(c, "ok", map[string]any{}))
		} else {
			res.Messages = append(res.Messages, reply(c, "error", map[string]any{"error": ackErr}))
		}
	}
	return res, nil
}
