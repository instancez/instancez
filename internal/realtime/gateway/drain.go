package gateway

import (
	"context"
	"time"

	"github.com/coder/websocket"
)

const drainGrace = 2 * time.Second

// Drain stops new upgrades and closes every socket with 1001, spread evenly over spread.
// Cancelling ctx closes the rest at once; it returns once sockets are gone or the grace budget ends.
func (h *Hub) Drain(ctx context.Context, spread time.Duration) {
	h.draining.Store(true)
	conns := h.allConns()
	var interval time.Duration
	if len(conns) > 0 && spread > 0 {
		interval = spread / time.Duration(len(conns))
	}
	for i, c := range conns {
		if i > 0 && interval > 0 && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-h.after(interval):
			}
		}
		c.closeConn("drain", websocket.StatusGoingAway, "going away")
	}
	h.waitEmpty(drainGrace)
}

func (h *Hub) allConns() []*Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		out = append(out, c)
	}
	return out
}

func (h *Hub) waitEmpty(budget time.Duration) {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for len(h.allConns()) > 0 {
		select {
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}
