package engine

import (
	"context"
	"fmt"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/realtime"
)

func (e *sessions) event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	var (
		res realtime.Result
		err error
	)
	switch ev.Kind {
	case "connect":
		res = e.connect(ev)
	case "disconnect":
		res, err = e.dropConn(ctx, ev.Gateway.ID, ev.Conn, ev.Host, ev.Reason)
	case "frame":
		if ev.Frame == nil {
			return realtime.Result{}, fmt.Errorf("frame event without frame")
		}
		res, err = e.frame(ctx, ev)
	default:
		return realtime.Result{}, fmt.Errorf("unknown event kind %q", ev.Kind)
	}
	res.V = realtime.ContractVersion
	if err == nil && ev.Kind != "connect" {
		if ev.Kind == "frame" && ev.Frame.Event == "phx_join" {
			e.sw.noteBoot(ctx, ev.Gateway)
		}
		if e.d.InlineSweep {
			e.sw.maybeSweep(ctx, ev.Host)
		}
	}
	return res, err
}

func (e *sessions) connect(ev realtime.Event) realtime.Result {
	switch {
	case ev.APIKey == "":
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "API key is missing"}}
	case app.KeyTier(ev.APIKey) == app.KeyNone:
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "Invalid API key"}}
	}
	l := e.limits()
	return realtime.Result{Limits: &l}
}

func (e *sessions) frame(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	f := ev.Frame
	switch f.Event {
	case "phx_join":
		return e.join(ctx, ev)
	case "heartbeat":
		return realtime.Result{Messages: []realtime.Outbound{reply(chanOf(ev), "ok", map[string]any{})}}, nil
	}
	if f.Event == "presence" {
		return e.presence(ctx, ev)
	}
	sub, err := e.loadSub(ctx, ev.Conn, f.Topic)
	if err != nil {
		return realtime.Result{}, err
	}
	if sub == nil || sub.JoinRef != deref(f.JoinRef) {
		return unmatchedTopic(ev), nil
	}
	switch f.Event {
	case "phx_leave":
		return e.leave(ctx, ev, sub)
	case "access_token":
		return e.accessToken(ctx, ev, sub)
	}
	if f.Event == "broadcast" {
		return e.onBroadcast(ctx, sub.Sub, *f)
	}
	return realtime.Result{}, nil
}
