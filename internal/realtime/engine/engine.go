// Package engine is the serve-side realtime core: connect, join, leave, token refresh and routing.
package engine

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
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
	s    *sessions
	disp *dispatcher
	sw   *sweeper
}

// sessions owns the per-connection protocol; it holds no mutable state.
type sessions struct {
	*core
	disp *dispatcher
	r    *router
	sw   *sweeper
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
	r := &router{core: c}
	disp := &dispatcher{core: c, r: r}
	sw := &sweeper{core: c, r: r, boots: map[string]string{}}
	s := &sessions{core: c, disp: disp, r: r, sw: sw}
	r.dropConns = s.dropConns
	return &Engine{s: s, disp: disp, sw: sw}
}

// InlineSweep reports Lambda mode: requests sweep and no background sweeper runs.
func (e *Engine) InlineSweep() bool { return e.s.d.InlineSweep }

type hostKey struct{}

// ponytail: host rides ctx inside the engine; thread it through route() if more entry points appear.
func withHost(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, hostKey{}, host)
}

func hostOf(ctx context.Context) string {
	h, _ := ctx.Value(hostKey{}).(string)
	return h
}

// Dispatch fans committed changes out to subscribers; it never returns an error.
func (e *Engine) Dispatch(ctx context.Context, host string, rows []domain.Captured, gens []domain.Gen) {
	e.disp.Dispatch(ctx, host, rows, gens)
}

// MaxChangesPerTx is the current per-transaction capture limit.
func (e *Engine) MaxChangesPerTx() int { return e.disp.MaxChangesPerTx() }

// enter checks the contract version, tags ctx with the host and opens the entry span.
func enter(ctx context.Context, v int, host, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span, error) {
	if err := realtime.CheckVersion(v); err != nil {
		return ctx, nil, err
	}
	ctx, span := realtime.StartSpan(withHost(ctx, host), name, trace.SpanKindServer, attrs...)
	return ctx, span, nil
}

// Event handles one gateway event.
func (e *Engine) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	method, topic := ev.Kind, ""
	if ev.Frame != nil {
		method, topic = ev.Frame.Event, ev.Frame.Topic
	}
	ctx, span, err := enter(ctx, ev.V, ev.Host, "realtime.event "+realtime.BoundedEvent(method), realtime.MessagingAttrs(method, topic)...)
	if err != nil {
		return realtime.Result{}, err
	}
	res, err := e.s.event(ctx, ev)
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

// Lease renews a gateway's lease, reconciles rows both ways and returns fanout corrections.
func (e *Engine) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	ctx, span, err := enter(ctx, r.V, r.Host, "realtime.lease")
	if err != nil {
		return realtime.LeaseResp{}, err
	}
	swept, resp, err := e.s.lease(ctx, r)
	span.SetAttributes(attribute.Int("instancez.realtime.swept", swept))
	realtime.EndSpan(span, err)
	return resp, err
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
func (e *Engine) Limits() realtime.Limits { return e.s.limits() }

// PublicChannelsEnabled reports whether public channels are allowed.
func (e *Engine) PublicChannelsEnabled() bool { return e.s.realtimeConfig().PublicChannelsEnabled() }

// BroadcastREST authorizes each distinct (Topic, Private) once as sess, then sends in order.
func (e *Engine) BroadcastREST(ctx context.Context, host string, sess domain.Session, exp *time.Time, msgs []RESTSend) ([]SendResult, error) {
	return e.s.broadcastREST(ctx, host, sess, exp, msgs)
}

// AuthenticateREST resolves an apikey and optional bearer to a session and its expiry.
func (e *Engine) AuthenticateREST(ctx context.Context, apikey, bearer string) (domain.Session, *time.Time, error) {
	return e.s.authenticateREST(ctx, apikey, bearer)
}

// MaybeSweep sweeps dead gateways' rows at most every SweepEvery per process, inside the caller's request.
func (e *Engine) MaybeSweep(ctx context.Context, host string) { e.sw.maybeSweep(ctx, host) }

// RunSweeper sweeps dead gateways' rows and maintains the tables every SweepEvery until ctx ends.
func (e *Engine) RunSweeper(ctx context.Context) { e.sw.runSweeper(ctx) }
