// Package gateway holds client WebSockets and forwards frames to serve.
package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

const defaultMaxPayload = 3072000

type Config struct {
	Ref                       realtime.GatewayRef
	Upstream                  realtime.Upstream
	Hosts                     realtime.HostPolicy
	SingleProject             bool // every host is the same project, so hosts may share fast-path broadcasts
	MaxConns, MaxConnsPerHost int  // 0 = unlimited
	HeartbeatTimeout          time.Duration
	IdleTimeout               time.Duration
	ForwardTimeout            time.Duration
	OutboundQueue             int // frames per socket, default 1024
	Logger                    *slog.Logger
	Metrics                   *realtime.Metrics
	Now                       func() time.Time
}

type BroadcastFilter func(c *Conn, m phx.Msg) (handled bool)

type hostState struct {
	count  int
	conns  map[string]*Conn
	limits realtime.Limits
}

type Hub struct {
	cfg     Config
	log     *slog.Logger
	metrics *realtime.Metrics
	filter  atomic.Pointer[BroadcastFilter]
	after   func(time.Duration) <-chan time.Time
	sleep   func(context.Context, time.Duration) error
	epoch   time.Time

	renew    atomic.Int64 // learned lease renew interval in ms, 0 until a lease succeeds
	leasing  sync.Map     // host -> struct{} while its lease call is in flight
	leaseSem chan struct{}

	draining atomic.Bool
	inflight atomic.Int64 // conns from start until their disconnect forward ends

	mu    sync.RWMutex
	total int
	conns map[string]*Conn
	hosts map[string]*hostState
}

func NewHub(cfg Config) *Hub {
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = realtime.DefaultGatewayHeartbeatTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = realtime.DefaultGatewayIdleTimeout
	}
	if cfg.OutboundQueue <= 0 {
		cfg.OutboundQueue = realtime.DefaultGatewayOutboundQueue
	}
	if cfg.ForwardTimeout <= 0 {
		cfg.ForwardTimeout = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = realtime.Default
	}
	h := &Hub{
		epoch: cfg.Now(), cfg: cfg, log: cfg.Logger, metrics: cfg.Metrics,
		after: time.After, sleep: realSleep,
		conns: map[string]*Conn{}, hosts: map[string]*hostState{}, leaseSem: make(chan struct{}, leaseParallelism),
	}
	h.SetBroadcastFilter(FastPath(h))
	return h
}

func realSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hub) SetBroadcastFilter(f BroadcastFilter) {
	if f == nil {
		h.filter.Store(nil)
		return
	}
	h.filter.Store(&f)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]string{"error": msg})
	_, _ = w.Write(b)
}

func trunc(s string) string {
	if len(s) > 253 {
		return s[:253]
	}
	return s
}

// reserve counts a socket against the process and host caps.
func (h *Hub) reserve(host string) (status int, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.hosts[host]
	if hs == nil {
		hs = &hostState{conns: map[string]*Conn{}}
		h.hosts[host] = hs
	}
	switch {
	case h.cfg.MaxConns > 0 && h.total >= h.cfg.MaxConns:
		status, msg = http.StatusServiceUnavailable, "Gateway at capacity"
	case h.cfg.MaxConnsPerHost > 0 && hs.count >= h.cfg.MaxConnsPerHost:
		status, msg = http.StatusTooManyRequests, "Too many connected users"
	default:
		h.total++
		hs.count++
		h.inflight.Add(1)
	}
	h.dropEmptyHostLocked(host, hs)
	return status, msg
}

func (h *Hub) release(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total--
	if hs := h.hosts[host]; hs != nil {
		hs.count--
		h.dropEmptyHostLocked(host, hs)
	}
}

func (h *Hub) dropEmptyHostLocked(host string, hs *hostState) {
	if hs.count <= 0 {
		delete(h.hosts, host)
	}
}

func (h *Hub) hostLimits(host string) (realtime.Limits, int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if hs := h.hosts[host]; hs != nil {
		return hs.limits, hs.count
	}
	return realtime.Limits{}, 0
}

func (h *Hub) setLimits(host string, l realtime.Limits) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hs := h.hosts[host]; hs != nil {
		hs.limits = l
	}
}

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, "Gateway draining")
		return
	}
	host, err := h.cfg.Hosts.Normalize(r.Host)
	if err != nil || !h.cfg.Hosts.Allow(host) {
		h.metrics.Inc("instancez_realtime_messages_dropped_total", "unknown_host")
		h.log.Warn("rejecting unknown host", "host", trunc(r.Host), "reason", "unknown_host")
		writeError(w, http.StatusBadRequest, "Unknown host")
		return
	}
	log := h.log.With("host", host)
	q := r.URL.Query()
	vsn := q.Get("vsn")
	if vsn == "" {
		vsn = phx.V1
	}
	if vsn != phx.V1 && vsn != phx.V2 {
		writeError(w, http.StatusBadRequest, "Unsupported serializer version")
		return
	}
	if status, msg := h.reserve(host); status != 0 {
		h.metrics.Inc("instancez_realtime_rate_limited_total", "connections")
		log.Warn("connection refused", "reason", msg)
		writeError(w, status, msg)
		return
	}
	registered := false
	defer func() {
		if !registered {
			h.release(host)
			h.inflight.Add(-1)
		}
	}()

	c := &Conn{hub: h, id: realtime.NewConnID(), host: host, apikey: q.Get("apikey"), vsn: vsn}
	res, err := h.connect(r.Context(), c)
	if err == nil {
		err = realtime.CheckVersion(res.V)
	}
	if err != nil {
		log.Warn("connect forward failed", "conn_id", c.id, "reason", "upstream_error")
		writeError(w, http.StatusServiceUnavailable, "Error connecting to Realtime")
		return
	}
	if rj := res.Reject; rj != nil {
		status, msg := rj.Status, rj.Error
		if status < 400 || status > 599 || msg == "" {
			status, msg = http.StatusServiceUnavailable, "Error connecting to Realtime"
		}
		log.Warn("connect rejected", "conn_id", c.id, "reason", msg)
		writeError(w, status, msg)
		return
	}
	if res.Limits != nil {
		h.setLimits(host, *res.Limits)
	}
	limits, count := h.hostLimits(host)
	if limits.MaxConnections > 0 && count > limits.MaxConnections {
		h.metrics.Inc("instancez_realtime_rate_limited_total", "connections")
		log.Warn("connection refused", "conn_id", c.id, "reason", "max_connections")
		writeError(w, http.StatusTooManyRequests, "Too many connected users")
		return
	}

	// ponytail: origin checks are skipped; the apikey authenticates the socket.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	registered = true
	c.maxPayload = cmp.Or(limits.MaxPayload, defaultMaxPayload)
	ws.SetReadLimit(int64(c.maxPayload + readSlack))
	h.start(c, ws)
}

func (h *Hub) connect(ctx context.Context, c *Conn) (realtime.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.ForwardTimeout)
	defer cancel()
	start := time.Now()
	res, err := h.forward(ctx, c.event("connect"))
	result := "ok"
	if err != nil {
		result = "error"
		if ctx.Err() == context.DeadlineExceeded {
			result = "timeout"
		}
	}
	h.metrics.Observe("instancez_realtime_forward_duration_seconds", time.Since(start).Seconds(), result)
	return res, err
}

// forward calls the upstream inside a realtime.forward client span.
func (h *Hub) forward(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	method, topic := ev.Kind, ""
	if ev.Frame != nil {
		method, topic = ev.Frame.Event, ev.Frame.Topic
	}
	ctx, span := realtime.StartSpan(ctx, "realtime.forward", trace.SpanKindClient, realtime.MessagingAttrs(method, topic)...)
	res, err := h.cfg.Upstream.Event(ctx, ev)
	realtime.EndSpan(span, err)
	return res, err
}

func (h *Hub) start(c *Conn, ws *websocket.Conn) {
	now := h.cfg.Now()
	c.ws = ws
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.log = h.log.With("host", c.host, "conn_id", c.id)
	c.outWake = make(chan struct{}, 1)
	c.workWake = make(chan struct{}, 1)
	c.wg.Add(3)
	c.wake = make(chan struct{}, 1)
	c.chans = map[string]*chanState{}
	c.noChanSince = now
	c.bucket = bucket{tokens: bucketBurst, last: now}
	c.touch(now)

	h.mu.Lock()
	h.conns[c.id] = c
	h.hosts[c.host].conns[c.id] = c
	h.mu.Unlock()
	h.metrics.Gauge("instancez_realtime_connections", 1)
	c.log.Info("connect", "vsn", c.vsn)

	go c.writeLoop()
	go c.watch()
	go c.work()
	if h.draining.Load() {
		c.closeConn("drain", websocket.StatusGoingAway, "going away")
	}
	c.readLoop()
	h.teardown(c)
}

func (h *Hub) teardown(c *Conn) {
	defer h.inflight.Add(-1)
	reason := c.finalReason()
	c.cancel()
	_ = c.ws.CloseNow()
	c.wg.Wait()
	h.mu.Lock()
	delete(h.conns, c.id)
	if hs := h.hosts[c.host]; hs != nil {
		delete(hs.conns, c.id)
	}
	h.mu.Unlock()
	c.closing.Store(true)
	c.releaseGrants()
	h.metrics.Gauge("instancez_realtime_connections", -1)
	h.metrics.Inc("instancez_realtime_disconnects_total", reason)
	c.log.Info("disconnect", "reason", reason)
	h.release(c.host)

	ev := c.event("disconnect")
	ev.Reason = reason
	timeout := h.cfg.ForwardTimeout
	if h.draining.Load() {
		timeout = min(timeout, drainGrace)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := h.forward(ctx, ev)
	if err == nil {
		err = realtime.CheckVersion(res.V)
	}
	if err != nil {
		c.log.Warn("disconnect forward failed", "reason", "upstream_error")
		return
	}
	h.apply(c.host, res.Messages, res.Channels)
}

// lookup finds a conn bound to host; foreign is true when it exists on another host.
func (h *Hub) lookup(host, id string) (c *Conn, foreign bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c = h.conns[id]
	if c != nil && c.host != host {
		return nil, true
	}
	return c, false
}

func (h *Hub) hostConns(host string) []*Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	hs := h.hosts[host]
	if hs == nil {
		return nil
	}
	out := make([]*Conn, 0, len(hs.conns))
	for _, c := range hs.conns {
		out = append(out, c)
	}
	return out
}

// apply delivers serve-originated instructions to conns bound to host and returns the rest.
func (h *Hub) apply(host string, msgs []realtime.Outbound, ops []realtime.ChannelOp) (unknown []string) {
	seen := map[string]bool{}
	resolve := func(id string) *Conn {
		c, foreign := h.lookup(host, id)
		if c != nil {
			return c
		}
		if foreign {
			h.metrics.Inc("instancez_realtime_messages_dropped_total", "foreign_conn")
			return nil
		}
		if !seen[id] {
			seen[id] = true
			unknown = append(unknown, id)
		}
		return nil
	}
	for _, op := range ops {
		switch op.Op {
		case "fanout":
			for _, c := range h.hostConns(host) {
				c.setFanout(op.Topic, op.Private, op.Fanout)
			}
		case "set":
			if c := resolve(op.Conn); c != nil && op.Grant != nil {
				c.setGrant(op.Topic, op.JoinRef, *op.Grant)
			}
		case "del":
			if c := resolve(op.Conn); c != nil {
				c.delGrant(op.Topic, op.JoinRef)
			}
		}
	}
	for _, m := range msgs {
		a := newAssembled(m)
		for _, r := range m.To {
			if c := resolve(r.Conn); c != nil {
				c.deliver(a, r)
			}
		}
	}
	return unknown
}

// Send implements realtime.Sender for an in-process gateway; the URL is ignored.
func (h *Hub) Send(ctx context.Context, _ string, b realtime.Batch) (realtime.SendResp, error) {
	if err := realtime.CheckVersion(b.V); err != nil {
		return realtime.SendResp{}, err
	}
	host, err := h.cfg.Hosts.Normalize(b.Host)
	if err != nil {
		return realtime.SendResp{}, err
	}
	if err := ctx.Err(); err != nil {
		return realtime.SendResp{}, err
	}
	return realtime.SendResp{V: realtime.ContractVersion, Unknown: h.apply(host, b.Messages, b.Channels)}, nil
}

// HostChannels lists (conn, topic, join_ref) for every channel held for host.
func (h *Hub) HostChannels(host string) [][3]string {
	var out [][3]string
	for _, c := range h.hostConns(host) {
		out = append(out, c.listChannels()...)
	}
	return out
}

func (h *Hub) Hosts() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []string
	for host, hs := range h.hosts {
		if len(hs.conns) > 0 {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return out
}
