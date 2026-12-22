package engine

import (
	"context"
	"fmt"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/realtime"
)

func (s *sessions) event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	var (
		res realtime.Result
		err error
	)
	switch ev.Kind {
	case "connect":
		res = s.connect(ev)
	case "disconnect":
		res, err = s.dropConn(ctx, ev.Gateway.ID, ev.Conn, ev.Host, ev.Reason)
	case "frame":
		if ev.Frame == nil {
			return realtime.Result{}, fmt.Errorf("frame event without frame")
		}
		res, err = s.frame(ctx, ev)
	default:
		return realtime.Result{}, fmt.Errorf("unknown event kind %q", ev.Kind)
	}
	res.V = realtime.ContractVersion
	if err == nil && ev.Kind != "connect" {
		if ev.Kind == "frame" && ev.Frame.Event == "phx_join" {
			s.sw.noteBoot(ctx, ev.Gateway)
		}
		if s.d.InlineSweep {
			s.sw.maybeSweep(ctx, ev.Host)
		}
	}
	return res, err
}

func (s *sessions) connect(ev realtime.Event) realtime.Result {
	switch {
	case ev.APIKey == "":
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "API key is missing"}}
	case app.KeyTier(ev.APIKey) == app.KeyNone:
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "Invalid API key"}}
	}
	l := s.limits()
	return realtime.Result{Limits: &l}
}

func (s *sessions) frame(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	f := ev.Frame
	switch f.Event {
	case "phx_join":
		return s.join(ctx, ev)
	case "heartbeat":
		return realtime.Result{Messages: []realtime.Outbound{reply(chanOf(ev), "ok", map[string]any{})}}, nil
	}
	if f.Event == "presence" {
		return s.presence(ctx, ev)
	}
	sub, err := s.loadSub(ctx, ev.Conn, f.Topic)
	if err != nil {
		return realtime.Result{}, err
	}
	if sub == nil || sub.JoinRef != deref(f.JoinRef) {
		return unmatchedTopic(ev), nil
	}
	switch f.Event {
	case "phx_leave":
		return s.leave(ctx, ev, sub)
	case "access_token":
		return s.accessToken(ctx, ev, sub)
	}
	if f.Event == "broadcast" {
		return s.onBroadcast(ctx, sub.Sub, *f)
	}
	return realtime.Result{}, nil
}
