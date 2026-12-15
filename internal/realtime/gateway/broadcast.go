package gateway

import (
	"cmp"
	"encoding/json"
	"time"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

const maxEventLen = 255

const okAck = `{"status":"ok","response":{}}`

type fastMsg struct {
	topic   string
	grant   realtime.Grant
	payload []byte
	event   string
	isJSON  bool
	msg     phx.Msg
}

// FastPath fans local broadcasts out in-process; anything it cannot prove safe goes to serve.
func FastPath(h *Hub) BroadcastFilter {
	return func(c *Conn, m phx.Msg) bool {
		fm := c.fastPrepare(m)
		if fm == nil || !c.tryInline() {
			return false
		}
		c.fastDeliver(fm)
		return true
	}
}

// tryInline spends a bucket token only when no earlier frame is queued.
func (c *Conn) tryInline() bool {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	return !c.draining && len(c.queue) == 0 && c.bucket.tryTake(c.hub.cfg.Now())
}

func (b *bucket) tryTake(now time.Time) bool {
	prev := *b
	if b.take(now) > 0 {
		*b = prev
		return false
	}
	return true
}

func (c *Conn) payloadLimit(g realtime.Grant) int { return cmp.Or(g.Limits.MaxPayload, c.maxPayload) }

// fastPrepare returns a fastMsg when the frame is eligible for the fast path.
func (c *Conn) fastPrepare(m phx.Msg) *fastMsg {
	g, _, ok := c.grantRef(m.Topic)
	if !ok || !g.Write || g.Fanout != "local" || (g.Exp > 0 && g.Exp <= c.hub.cfg.Now().Unix()) {
		return nil
	}
	fm := &fastMsg{topic: m.Topic, grant: g, msg: m}
	var meta []byte
	if b := m.Bin; b != nil {
		fm.event, fm.payload, fm.isJSON, meta = b.UserEvent, b.Payload, b.JSON, b.Meta
	} else {
		var p struct {
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload"`
			Meta    json.RawMessage `json:"meta"`
		}
		if json.Unmarshal(m.Payload, &p) != nil {
			return nil
		}
		fm.event, fm.payload, fm.isJSON, meta = p.Event, p.Payload, true, p.Meta
		if len(fm.payload) == 0 {
			fm.payload = []byte("null")
		}
	}
	if hasPersist(meta) {
		return nil
	}
	return fm
}

// hasPersist is true for any meta that names persist or cannot be read.
func hasPersist(meta []byte) bool {
	if len(meta) == 0 || string(meta) == "null" {
		return false
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(meta, &keys) != nil {
		return true
	}
	_, ok := keys["persist"]
	return ok
}

// fastDeliver rejects invalid frames locally and fans out the rest.
func (c *Conn) fastDeliver(fm *fastMsg) {
	if n := len(fm.event); n == 0 || n > maxEventLen {
		c.fastReject(fm, `{"error":"invalid_event"}`)
		return
	}
	if limit := c.payloadLimit(fm.grant); limit > 0 && payloadSize(fm.msg) > limit {
		c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		c.fastReject(fm, `{"error":"payload_size_exceeded"}`)
		return
	}
	c.hub.fastSend(c, fm)
}

func (c *Conn) fastReject(fm *fastMsg, response string) {
	if fm.grant.Ack {
		c.replyError(fm.msg, response)
	}
}

// fastSend delivers to every readable same-host subscriber, encoding once per vsn.
func (h *Hub) fastSend(c *Conn, fm *fastMsg) {
	a := &assembled{
		m:         realtime.Outbound{Event: "broadcast"},
		eventJSON: appendJSONString(nil, "broadcast"),
		bc:        &broadcastParts{event: fm.event, payload: fm.payload},
	}
	if !fm.isJSON {
		a.bc = &broadcastParts{event: fm.event, bin: fm.payload, isBin: true}
	}
	now := h.cfg.Now().Unix()
	for _, rc := range h.fastPeers(c.host) {
		g, joinRef, ok := rc.grantRef(fm.topic)
		if !ok || !g.Read || g.Private != fm.grant.Private || (g.Exp > 0 && g.Exp <= now) {
			continue
		}
		if rc == c && !fm.grant.Self {
			continue
		}
		rc.deliver(a, realtime.Recipient{Topic: fm.topic, JoinRef: joinRef})
	}
	h.metrics.Inc("instancez_realtime_broadcasts_total", "fast")
	if fm.grant.Ack && fm.msg.Ref != nil {
		c.push("phx_reply", okAck, fm.topic, deref(fm.msg.JoinRef), *fm.msg.Ref)
	}
}

// fastPeers are the conns a fast-path broadcast from host may reach.
func (h *Hub) fastPeers(host string) []*Conn {
	if !h.cfg.SingleProject {
		return h.hostConns(host)
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		out = append(out, c)
	}
	return out
}

func (c *Conn) grantRef(topic string) (realtime.Grant, string, bool) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	cs, ok := c.chans[topic]
	if !ok {
		return realtime.Grant{}, "", false
	}
	return cs.grant, cs.joinRef, true
}
