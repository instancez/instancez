package gateway

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/realtime"
)

const leaseParallelism = 16

// RunLeases renews leases for every host with sockets until ctx ends.
func (h *Hub) RunLeases(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.after(every):
		}
		h.leaseOnce(ctx)
	}
}

func (h *Hub) leaseOnce(ctx context.Context) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, leaseParallelism)
	for _, host := range h.Hosts() {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			h.leaseHost(ctx, host)
		}()
	}
	wg.Wait()
}

func (h *Hub) leaseHost(ctx context.Context, host string) {
	log := h.log.With("host", host)
	channels := h.HostChannels(host)
	if channels == nil {
		channels = [][3]string{}
	}
	ctx, cancel := context.WithTimeout(ctx, h.cfg.ForwardTimeout)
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
	for _, m := range resp.Missing {
		c, _ := h.lookup(host, m[0])
		if c == nil {
			continue
		}
		joinRef, ok := c.joinRefOf(m[1])
		if !ok {
			continue
		}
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
