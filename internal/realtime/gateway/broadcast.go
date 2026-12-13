package gateway

import (
	"bytes"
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
		fm, handled := c.fastPrepare(m)
		if handled {
			return true
		}
		if fm == nil || !c.tryInline() {
			return false
		}
		h.fastSend(c, fm)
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
	tokens := min(bucketBurst, b.tokens+now.Sub(b.last).Seconds()*bucketRate)
	b.last = now
	if tokens < 1 {
		b.tokens = tokens
		return false
	}
	b.tokens = tokens - 1
	return true
}

func (c *Conn) payloadLimit(g realtime.Grant) int { return cmp.Or(g.Limits.MaxPayload, c.maxPayload) }

// fastPrepare returns a fastMsg when the frame may take the fast path; handled is true when it was rejected locally.
func (c *Conn) fastPrepare(m phx.Msg) (fm *fastMsg, handled bool) {
	g, _, ok := c.grantRef(m.Topic)
	if !ok || !g.Write || g.Fanout != "local" || (g.Exp > 0 && g.Exp <= c.hub.cfg.Now().Unix()) {
		return nil, false
	}
	fm = &fastMsg{topic: m.Topic, grant: g, msg: m}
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
			return nil, false
		}
		fm.event, fm.payload, fm.isJSON, meta = p.Event, p.Payload, true, p.Meta
		if len(fm.payload) == 0 {
			fm.payload = []byte("null")
		}
	}
	if bytes.Contains(meta, []byte(`"persist"`)) {
		return nil, false
	}
	if n := len(fm.event); n == 0 || n > maxEventLen {
		c.fastReject(fm, `{"error":"invalid_event"}`)
		return nil, true
	}
	if limit := c.payloadLimit(g); limit > 0 && payloadSize(m) > limit {
		c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		c.fastReject(fm, `{"error":"payload_size_exceeded"}`)
		return nil, true
	}
	return fm, false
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
	for _, rc := range h.hostConns(c.host) {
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

func (c *Conn) grantRef(topic string) (realtime.Grant, string, bool) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	cs, ok := c.chans[topic]
	if !ok {
		return realtime.Grant{}, "", false
	}
	return cs.grant, cs.joinRef, true
}
