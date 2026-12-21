// Package engine is the serve-side realtime core: connect, join, leave, token refresh and routing.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

type Deps struct {
	DB          domain.RequestDB
	Keys        *app.JWTKeyManager
	Config      func() *domain.Config
	Caps        realtime.Caps
	Local       realtime.GatewayRef
	LocalSender realtime.Sender
	Remote      realtime.Sender
	Logger      *slog.Logger
	Metrics     *realtime.Metrics
	Now         func() time.Time

	LeaseTTL        time.Duration
	SweepEvery      time.Duration
	BindingCacheTTL time.Duration
	InlineSweep     bool // Lambda: requests sweep, no background goroutine
}

type Engine struct {
	*core

	mu           sync.Mutex
	lastSweep    time.Time
	lastMaintain time.Time
	boots        map[string]string

	r    *router
	disp *dispatcher
}

func New(d Deps) *Engine {
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.Metrics == nil {
		d.Metrics = realtime.NewMetrics()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.LeaseTTL <= 0 {
		d.LeaseTTL = realtime.DefaultLeaseTTL
	}
	if d.SweepEvery <= 0 {
		d.SweepEvery = realtime.DefaultSweepEvery
	}
	if d.BindingCacheTTL <= 0 {
		d.BindingCacheTTL = realtime.DefaultBindingCacheTTL
	}
	c := &core{d: d}
	e := &Engine{core: c, boots: map[string]string{}}
	e.r = &router{core: c, dropConns: e.dropConns}
	e.disp = &dispatcher{core: c, r: e.r}
	return e
}

// InlineSweep reports Lambda mode: requests sweep and no background sweeper runs.
func (e *Engine) InlineSweep() bool { return e.d.InlineSweep }

type hostKey struct{}

// ponytail: host rides ctx inside the engine; thread it through route() if more entry points appear.
func withHost(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, hostKey{}, host)
}

func hostOf(ctx context.Context) string {
	h, _ := ctx.Value(hostKey{}).(string)
	return h
}

// Route returns the caller gateway's share and sends every other gateway's share.
func (e *Engine) Route(ctx context.Context, caller string, msgs []RoutedMsg) ([]realtime.Outbound, error) {
	return e.r.Route(ctx, caller, msgs)
}

// Dispatch fans committed changes out to subscribers; it never returns an error.
func (e *Engine) Dispatch(ctx context.Context, host string, rows []domain.Captured, gens []domain.Gen) {
	e.disp.Dispatch(ctx, host, rows, gens)
}

// MaxChangesPerTx is the current per-transaction capture limit.
func (e *Engine) MaxChangesPerTx() int { return e.disp.MaxChangesPerTx() }

func (e *Engine) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	if err := realtime.CheckVersion(ev.V); err != nil {
		return realtime.Result{}, err
	}
	ctx = withHost(ctx, ev.Host)
	method, topic := ev.Kind, ""
	if ev.Frame != nil {
		method, topic = ev.Frame.Event, ev.Frame.Topic
	}
	ctx, span := realtime.StartSpan(ctx, "realtime.event "+realtime.BoundedEvent(method), trace.SpanKindServer, realtime.MessagingAttrs(method, topic)...)
	res, err := e.event(ctx, ev)
	outcome := "ok"
	switch {
	case err != nil:
		outcome = "error"
	case res.Reject != nil:
		outcome = "reject"
	}
	span.SetAttributes(attribute.String("instancez.realtime.result", outcome))
	realtime.EndSpan(span, err)
	return res, err
}

func (e *Engine) event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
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
			e.noteBoot(ctx, ev.Gateway)
		}
		if e.d.InlineSweep {
			e.MaybeSweep(ctx, ev.Host)
		}
	}
	return res, err
}

func (e *Engine) connect(ev realtime.Event) realtime.Result {
	switch {
	case ev.APIKey == "":
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "API key is missing"}}
	case app.KeyTier(ev.APIKey) == app.KeyNone:
		return realtime.Result{Reject: &realtime.Reject{Status: 401, Error: "Invalid API key"}}
	}
	l := e.limits()
	return realtime.Result{Limits: &l}
}

func (e *Engine) frame(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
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

func unmatchedTopic(ev realtime.Event) realtime.Result {
	c := chanOf(ev)
	if c.ref == "" {
		return realtime.Result{}
	}
	return realtime.Result{Messages: []realtime.Outbound{replyError(c, "unmatched topic")}}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// chanID addresses one channel of one conn; ref is set when answering a request.
type chanID struct{ conn, topic, joinRef, ref string }

func chanOf(ev realtime.Event) chanID {
	return chanID{conn: ev.Conn, topic: ev.Frame.Topic, joinRef: deref(ev.Frame.JoinRef), ref: deref(ev.Frame.Ref)}
}

func (c chanID) to() []realtime.Recipient {
	return []realtime.Recipient{{Conn: c.conn, Topic: c.topic, JoinRef: c.joinRef, Ref: c.ref}}
}

func push(c chanID, event string, data any) realtime.Outbound {
	c.ref = ""
	return realtime.Outbound{Event: event, Data: mustJSON(data), To: c.to()}
}

func reply(c chanID, status string, response any) realtime.Outbound {
	return realtime.Outbound{
		Event: "phx_reply",
		Data:  mustJSON(map[string]any{"status": status, "response": response}),
		To:    c.to(),
	}
}

func replyError(c chanID, reason string) realtime.Outbound {
	return reply(c, "error", map[string]any{"reason": reason})
}

func closeMsg(c chanID) realtime.Outbound { return push(c, "phx_close", map[string]any{}) }

func systemMsg(c chanID, status, message string) realtime.Outbound {
	return push(c, "system", map[string]any{
		"extension": "system", "status": status, "message": message, "channel": subTopic(c.topic),
	})
}

func subTopic(topic string) string { return strings.TrimPrefix(topic, "realtime:") }

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Limits returns the effective realtime limits.
func (e *Engine) Limits() realtime.Limits { return e.limits() }

// PublicChannelsEnabled reports whether public channels are allowed.
func (e *Engine) PublicChannelsEnabled() bool { return e.realtimeConfig().PublicChannelsEnabled() }
