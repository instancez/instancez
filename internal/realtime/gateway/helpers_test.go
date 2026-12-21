package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
)

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []fakeTimer
	created int
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.created++
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.timers = append(c.timers, fakeTimer{c.now.Add(d), ch})
	return ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	keep := c.timers[:0]
	for _, t := range c.timers {
		if !t.at.After(c.now) {
			t.ch <- c.now
		} else {
			keep = append(keep, t)
		}
	}
	c.timers = keep
}

func (c *fakeClock) pending() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Time, len(c.timers))
	for i, t := range c.timers {
		out[i] = t.at
	}
	return out
}

func (c *fakeClock) registered() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.created
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type fakeUp struct {
	mu     sync.Mutex
	events []realtime.Event
	handle func(context.Context, realtime.Event) (realtime.Result, error)
}

func (u *fakeUp) Event(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	u.mu.Lock()
	u.events = append(u.events, ev)
	h := u.handle
	u.mu.Unlock()
	if h == nil {
		return realtime.Result{V: 1}, nil
	}
	return h(ctx, ev)
}

func (u *fakeUp) Lease(context.Context, realtime.LeaseReq) (realtime.LeaseResp, error) {
	return realtime.LeaseResp{V: 1}, nil
}

func (u *fakeUp) setHandler(h func(context.Context, realtime.Event) (realtime.Result, error)) {
	u.mu.Lock()
	u.handle = h
	u.mu.Unlock()
}

func (u *fakeUp) kind(kind string) []realtime.Event {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []realtime.Event
	for _, e := range u.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func (u *fakeUp) kinds(kind string) int { return len(u.kind(kind)) }

func (u *fakeUp) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.events)
}

func (u *fakeUp) waitKind(t *testing.T, kind string, n int) []realtime.Event {
	t.Helper()
	eventually(t, fmt.Sprintf("%d %s events", n, kind), func() bool { return len(u.kind(kind)) >= n })
	return u.kind(kind)
}

type env struct {
	t       *testing.T
	hub     *Hub
	up      *fakeUp
	srv     *httptest.Server
	clk     *fakeClock
	metrics *realtime.Metrics
}

type envOpt func(*Config, *env)

func withClock() envOpt {
	return func(c *Config, e *env) { e.clk = newFakeClock(); c.Now = e.clk.Now }
}

func newEnv(t *testing.T, opts ...envOpt) *env {
	t.Helper()
	policy, err := realtime.NewHostPolicy([]string{"example.com"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, up: &fakeUp{}, metrics: realtime.NewMetrics()}
	cfg := Config{
		Ref: realtime.GatewayRef{ID: "gw-1", Boot: "b1", URL: "http://gw"}, Upstream: e.up, Hosts: policy,
		Metrics: e.metrics, Logger: slog.New(slog.NewTextHandler(discard{}, nil)),
	}
	for _, o := range opts {
		o(&cfg, e)
	}
	e.hub = NewHub(cfg)
	if e.clk != nil {
		e.hub.after = e.clk.After
	}
	e.srv = httptest.NewServer(http.HandlerFunc(e.hub.ServeWS))
	t.Cleanup(e.srv.Close)
	return e
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

type tc struct {
	t   *testing.T
	ws  *websocket.Conn
	ctx context.Context
}

func (e *env) client(host, query string) (*tc, *http.Response, error) {
	addr := e.srv.Listener.Addr().String()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, addr)
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	e.t.Cleanup(cancel)
	ws, resp, err := websocket.Dial(ctx, "ws://"+host+"/realtime/v1/websocket?"+query, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, resp, err
	}
	ws.SetReadLimit(1 << 24)
	e.t.Cleanup(func() { _ = ws.CloseNow() })
	return &tc{t: e.t, ws: ws, ctx: ctx}, resp, nil
}

func (e *env) dial(host string) *tc {
	e.t.Helper()
	return e.dialQ(host, "apikey=k&vsn=2.0.0")
}

func (e *env) dialQ(host, q string) *tc {
	e.t.Helper()
	c, resp, err := e.client(host, q)
	if err != nil {
		body := ""
		if resp != nil {
			b := make([]byte, 512)
			n, _ := resp.Body.Read(b)
			body = fmt.Sprintf("%d %s", resp.StatusCode, b[:n])
		}
		e.t.Fatalf("dial %s: %v %s", host, err, body)
	}
	return c
}

func (c *tc) send(s string) {
	c.t.Helper()
	if err := c.ws.Write(c.ctx, websocket.MessageText, []byte(s)); err != nil {
		c.t.Fatalf("send: %v", err)
	}
}

func (c *tc) sendBin(b []byte) {
	c.t.Helper()
	if err := c.ws.Write(c.ctx, websocket.MessageBinary, b); err != nil {
		c.t.Fatalf("sendBin: %v", err)
	}
}

func (c *tc) read() (websocket.MessageType, []byte, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	return c.ws.Read(ctx)
}

func (c *tc) recv() string {
	c.t.Helper()
	typ, b, err := c.read()
	if err != nil || typ != websocket.MessageText {
		c.t.Fatalf("recv: type=%v err=%v", typ, err)
	}
	return string(b)
}

func (c *tc) recvBin() []byte {
	c.t.Helper()
	typ, b, err := c.read()
	if err != nil || typ != websocket.MessageBinary {
		c.t.Fatalf("recvBin: type=%v err=%v", typ, err)
	}
	return b
}

func (c *tc) expectClose(code websocket.StatusCode, reason string) {
	c.t.Helper()
	for {
		_, _, err := c.read()
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != code {
			c.t.Fatalf("close code = %d (%v), want %d", got, err, code)
		}
		if reason != "" && !strings.Contains(err.Error(), reason) {
			c.t.Fatalf("close reason: %v, want %q", err, reason)
		}
		return
	}
}

func (c *tc) heartbeat(ref string) {
	c.t.Helper()
	c.send(fmt.Sprintf(`[null,%q,"phoenix","heartbeat",{}]`, ref))
	want := fmt.Sprintf(`[null,%q,"phoenix","phx_reply",{"status":"ok","response":{}}]`, ref)
	if got := c.recv(); got != want {
		c.t.Fatalf("heartbeat reply %s, want %s", got, want)
	}
}

func (e *env) onlyConn(host string) *Conn {
	e.t.Helper()
	var c *Conn
	eventually(e.t, "conn registered", func() bool {
		e.hub.mu.RLock()
		defer e.hub.mu.RUnlock()
		if hs := e.hub.hosts[host]; hs != nil && len(hs.conns) == 1 {
			for _, x := range hs.conns {
				c = x
			}
			return true
		}
		return false
	})
	return c
}

func (e *env) prom() string {
	var sb strings.Builder
	e.metrics.WriteProm(&sb)
	return sb.String()
}

func okReply(ev realtime.Event) realtime.Outbound {
	return realtime.Outbound{Event: "phx_reply", Data: json.RawMessage(`{"status":"ok","response":{}}`),
		To: []realtime.Recipient{{Conn: ev.Conn, Topic: ev.Frame.Topic, JoinRef: deref(ev.Frame.JoinRef), Ref: deref(ev.Frame.Ref)}}}
}

// joinHandler grants every phx_join and replies ok; other frames get an empty result.
func joinHandler(g realtime.Grant) func(context.Context, realtime.Event) (realtime.Result, error) {
	return func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind != "frame" || ev.Frame.Event != "phx_join" {
			return realtime.Result{V: 1}, nil
		}
		gr := g
		return realtime.Result{V: 1,
			Channels: []realtime.ChannelOp{{Op: "set", Conn: ev.Conn, Topic: ev.Frame.Topic, JoinRef: deref(ev.Frame.JoinRef), Grant: &gr}},
			Messages: []realtime.Outbound{okReply(ev)}}, nil
	}
}

func (c *tc) join(topic, joinRef string) {
	c.t.Helper()
	c.send(fmt.Sprintf(`[%q,%q,%q,"phx_join",{}]`, joinRef, joinRef, topic))
	if got := c.recv(); !strings.Contains(got, `"phx_reply"`) {
		c.t.Fatalf("join reply: %s", got)
	}
}
