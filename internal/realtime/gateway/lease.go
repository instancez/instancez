package gateway

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/realtime"
)

const (
	leaseParallelism = 16
	leaseCallTimeout = 10 * time.Second
)

// RunLeases renews leases for every host with sockets until ctx ends.
func (h *Hub) RunLeases(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.after(h.renewEvery(every)):
		}
		h.leaseCycle(ctx)
	}
}

// renewEvery is every until a lease teaches the hub an interval, then that interval, at least 1s.
func (h *Hub) renewEvery(every time.Duration) time.Duration {
	ms := h.renew.Load()
	if ms <= 0 {
		return every
	}
	return max(time.Duration(ms)*time.Millisecond, time.Second)
}

// learnRenew keeps the smallest interval seen.
// ponytail: hub-wide min; per-host intervals if TTLs diverge.
func (h *Hub) learnRenew(ms int64) {
	for ms > 0 {
		cur := h.renew.Load()
		if cur > 0 && cur <= ms || h.renew.CompareAndSwap(cur, ms) {
			return
		}
	}
}

func (h *Hub) leaseOnce(ctx context.Context) { h.leaseCycle(ctx).Wait() }

// leaseCycle starts one lease call per idle host and returns without waiting for them.
func (h *Hub) leaseCycle(ctx context.Context) *sync.WaitGroup {
	wg := &sync.WaitGroup{}
	for _, host := range h.Hosts() {
		if _, busy := h.leasing.LoadOrStore(host, struct{}{}); busy {
			continue
		}
		wg.Add(1)
		go func() {
			defer func() { h.leasing.Delete(host); wg.Done() }()
			h.leaseSem <- struct{}{}
			defer func() { <-h.leaseSem }()
			h.leaseHost(ctx, host)
		}()
	}
	return wg
}

func (h *Hub) leaseHost(ctx context.Context, host string) {
	log := h.log.With("host", host)
	channels := h.HostChannels(host)
	if channels == nil {
		channels = [][3]string{}
	}
	ctx, cancel := context.WithTimeout(ctx, min(h.cfg.ForwardTimeout, leaseCallTimeout))
	defer cancel()
	ctx, span := realtime.StartSpan(ctx, "realtime.forward", trace.SpanKindClient, realtime.MessagingAttrs("lease", "")...)
	resp, err := h.cfg.Upstream.Lease(ctx, realtime.LeaseReq{V: realtime.ContractVersion, Gateway: h.cfg.Ref, Host: host, Channels: channels})
	if err == nil {
		err = realtime.CheckVersion(resp.V)
	}
	realtime.EndSpan(span, err)
	if err != nil {
		log.Warn("lease failed", "reason", "upstream_error")
		return
	}
	if resp.LeaseMS > 0 {
		h.learnRenew(int64(resp.LeaseMS / 3))
	}
	for _, m := range resp.Missing {
		c, _ := h.lookup(host, m[0])
		if c == nil {
			continue
		}
		if joinRef, ok := c.joinRefOf(m[1]); !ok || joinRef != m[2] {
			continue
		}
		joinRef := m[2]
		log.Warn("lease missing channel", "conn_id", c.id, "topic", m[1], "reason", "lease_missing")
		c.delGrant(m[1], joinRef)
		c.push("phx_error", "{}", m[1], joinRef, "")
	}
	h.apply(host, nil, resp.Channels)
}

func (c *Conn) joinRefOf(topic string) (string, bool) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	cs, ok := c.chans[topic]
	if !ok {
		return "", false
	}
	return cs.joinRef, true
}
