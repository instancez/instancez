package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

const (
	queueCap       = 2000
	maxQueueBytes  = 16 << 20
	bucketRate     = 100.0
	bucketBurst    = 1000.0
	malformedLimit = 3
	malformedSpan  = 10 * time.Second
	writeTimeout   = 10 * time.Second
	closeGrace     = 500 * time.Millisecond
	readSlack      = 64 * 1024
)

const unableToConnect = `{"status":"error","response":{"reason":"UnableToConnectToProject: Realtime was unable to connect to the project database"}}`

type outItem struct {
	data      []byte
	typ       websocket.MessageType
	closing   bool
	closeCode websocket.StatusCode
	closeText string
}

type Conn struct {
	hub        *Hub
	id, host   string
	apikey     string
	vsn        string
	ws         *websocket.Conn
	cc         *corkConn
	log        *slog.Logger
	ctx        context.Context
	cancel     context.CancelFunc
	maxPayload int

	outMu       sync.Mutex
	outQ        []outItem
	outInflight int // frames in the batch the writer is sending
	outWake     chan struct{}
	wg          sync.WaitGroup
	wake        chan struct{}
	lastRecv    atomic.Int64

	chanMu      sync.Mutex
	chans       map[string]*chanState
	noChanSince time.Time

	qmu      sync.Mutex
	queue    []phx.Msg
	queued   int // bytes held in queue
	draining bool
	bucket   bucket

	malformed []time.Time

	closing atomic.Bool

	reason atomic.Pointer[string]
}

func (c *Conn) ID() string   { return c.id }
func (c *Conn) Host() string { return c.host }
func (c *Conn) Vsn() string  { return c.vsn }

type bucket struct {
	tokens float64
	last   time.Time
}

// take consumes one token and returns how long the caller must wait for it.
func (b *bucket) take(now time.Time) time.Duration {
	b.tokens = min(bucketBurst, b.tokens+now.Sub(b.last).Seconds()*bucketRate) - 1
	b.last = now
	if b.tokens >= 0 {
		return 0
	}
	return time.Duration(-b.tokens / bucketRate * float64(time.Second))
}

// touch stores a monotonic offset so wall-clock steps cannot fake a heartbeat timeout.
func (c *Conn) touch(now time.Time) { c.lastRecv.Store(int64(now.Sub(c.hub.epoch))) }

func (c *Conn) nudge() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Conn) setReason(r string) { c.reason.CompareAndSwap(nil, &r) }

func (c *Conn) finalReason() string {
	if r := c.reason.Load(); r != nil {
		return *r
	}
	return "error"
}

// startClose reports whether the caller is the first to close this conn.
func (c *Conn) startClose() bool { return c.closing.CompareAndSwap(false, true) }

// closeConn flushes queued frames, then closes the socket once.
func (c *Conn) closeConn(reason string, code websocket.StatusCode, text string) {
	if c.startClose() {
		c.sendClose(reason, code, text)
	}
}

// enqueueOut appends a frame and reports false when the queue is at its limit.
func (c *Conn) enqueueOut(it outItem) bool {
	c.outMu.Lock()
	if len(c.outQ)+c.outInflight >= c.hub.cfg.OutboundQueue {
		c.outMu.Unlock()
		return false
	}
	c.outQ = append(c.outQ, it)
	c.outMu.Unlock()
	c.wakeWriter()
	return true
}

func (c *Conn) wakeWriter() {
	select {
	case c.outWake <- struct{}{}:
	default:
	}
}

func (c *Conn) sendClose(reason string, code websocket.StatusCode, text string) {
	c.setReason(reason)
	if !c.enqueueOut(outItem{closing: true, closeCode: code, closeText: text}) {
		go c.closeWS(code, text)
	}
}

// closeWS waits for the peer's close frame for at most closeGrace.
func (c *Conn) closeWS(code websocket.StatusCode, text string) {
	t := time.AfterFunc(closeGrace, c.cancel)
	_ = c.ws.Close(code, text)
	t.Stop()
	c.cancel()
}

func (c *Conn) writeLoop() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.outWake:
		}
		for {
			c.outMu.Lock()
			if len(c.outQ) == 0 {
				c.outMu.Unlock()
				break
			}
			batch := c.outQ
			c.outQ = nil
			c.outInflight = len(batch)
			c.outMu.Unlock()
			if len(batch) > 1 {
				c.cc.cork(batchBytes(batch))
			}
			for _, it := range batch {
				if it.closing {
					if c.writeFailed(c.cc.uncork()) {
						return
					}
					c.closeWS(it.closeCode, it.closeText)
					return
				}
				// The socket's write deadline bounds this; teardown's CloseNow unblocks it.
				if c.writeFailed(c.ws.Write(context.Background(), it.typ, it.data)) {
					return
				}
			}
			if c.writeFailed(c.cc.uncork()) {
				return
			}
			c.outMu.Lock()
			c.outInflight = 0
			c.outMu.Unlock()
		}
	}
}

// writeFailed flushes corked bytes first, so a close frame another goroutine wrote still goes out.
func (c *Conn) writeFailed(err error) bool {
	if err == nil {
		return false
	}
	_ = c.cc.uncork()
	c.setReason("error")
	c.cancel()
	return true
}

// batchBytes estimates a batch's wire size, allowing 10 server header bytes per frame.
func batchBytes(batch []outItem) (n int) {
	for _, it := range batch {
		n += len(it.data) + 10
	}
	return n
}

func (c *Conn) readLoop() {
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case websocket.StatusNormalClosure, websocket.StatusGoingAway:
				c.setReason("client_close")
			case websocket.StatusMessageTooBig:
				c.setReason("limit")
			}
			return
		}
		c.touch(c.hub.cfg.Now())
		c.hub.metrics.Add("instancez_realtime_bytes_total", int64(len(data)), "in")
		c.handle(typ, data)
	}
}

func (c *Conn) handle(typ websocket.MessageType, data []byte) {
	if c.closing.Load() {
		return
	}
	m, err := phx.Decode(c.vsn, data, typ == websocket.MessageBinary)
	if err != nil {
		c.onMalformed(typ, data)
		return
	}
	c.hub.metrics.Inc("instancez_realtime_messages_total", "in", msgType(m.Event))
	if m.Topic == "phoenix" && m.Event == "heartbeat" {
		c.push("phx_reply", `{"status":"ok","response":{}}`, "phoenix", "", deref(m.Ref))
		return
	}
	if m.Event == "broadcast" {
		if c.fastBroadcast(m) {
			return
		}
		if c.rejectOversized(m) {
			return
		}
	}
	c.enqueue(m)
}

func (c *Conn) onMalformed(typ websocket.MessageType, data []byte) {
	c.hub.metrics.Inc("instancez_realtime_messages_dropped_total", "malformed")
	if typ == websocket.MessageText {
		if joinRef, ref, topic := looseRefs(c.vsn, data); ref != "" {
			c.push("phx_reply", `{"status":"error","response":{"reason":"malformed message"}}`, topic, joinRef, ref)
		}
	}
	now := c.hub.cfg.Now()
	c.malformed = append(c.malformed, now)
	for len(c.malformed) > 0 && now.Sub(c.malformed[0]) >= malformedSpan {
		c.malformed = c.malformed[1:]
	}
	if len(c.malformed) >= malformedLimit {
		c.log.Warn("closing socket after malformed frames", "reason", "malformed")
		c.closeConn("error", websocket.StatusUnsupportedData, "too many malformed frames")
	}
}

// looseRefs pulls join_ref, ref and topic out of a frame that failed strict decoding.
func looseRefs(vsn string, data []byte) (joinRef, ref, topic string) {
	topic = "phoenix"
	var jr, r, t *string
	if vsn == phx.V1 {
		o2 := struct {
			JoinRef *string `json:"join_ref"`
			Ref     *string `json:"ref"`
			Topic   *string `json:"topic"`
		}{}
		if json.Unmarshal(data, &o2) != nil {
			return "", "", topic
		}
		jr, r, t = o2.JoinRef, o2.Ref, o2.Topic
	} else {
		var parts []json.RawMessage
		if json.Unmarshal(data, &parts) != nil || len(parts) < 2 {
			return "", "", topic
		}
		_ = json.Unmarshal(parts[0], &jr)
		_ = json.Unmarshal(parts[1], &r)
		if len(parts) > 2 {
			_ = json.Unmarshal(parts[2], &t)
		}
	}
	if t != nil && *t != "" {
		topic = *t
	}
	return deref(jr), deref(r), topic
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func msgType(event string) string {
	switch event {
	case "broadcast", "postgres_changes", "system":
		return event
	case "presence", "presence_state", "presence_diff":
		return "presence"
	}
	return "control"
}

func subTopic(topic string) string { return strings.TrimPrefix(topic, "realtime:") }

// push sends one locally built frame to this socket.
func (c *Conn) push(event, data, topic, joinRef, ref string) {
	a := newAssembled(realtime.Outbound{Event: event, Data: json.RawMessage(data)})
	c.deliver(a, realtime.Recipient{Topic: topic, JoinRef: joinRef, Ref: ref})
}

func (c *Conn) pushSystem(message, topic, joinRef string) {
	d, _ := json.Marshal(struct {
		Extension string `json:"extension"`
		Status    string `json:"status"`
		Message   string `json:"message"`
		Channel   string `json:"channel"`
	}{"system", "error", message, subTopic(topic)})
	c.push("system", string(d), topic, joinRef, "")
}

func (c *Conn) deliver(a *assembled, r realtime.Recipient) {
	if c.closing.Load() {
		return
	}
	if a.m.Event == "broadcast" && len(a.m.Meta) > 0 {
		if meta := a.idMeta(); meta != nil && c.dedupeReplay(r.Topic, *meta) {
			return
		}
	}
	f, err := a.frame(c.vsn, r)
	if err != nil {
		reason := "malformed"
		if errors.Is(err, errBinaryOnV1) {
			reason = "binary_on_v1"
		}
		c.hub.metrics.Inc("instancez_realtime_messages_dropped_total", reason)
		if reason == "malformed" && !a.warned {
			a.warned = true
			c.log.Warn("dropping unencodable message", "event", a.m.Event, "topic", r.Topic, "reason", err.Error())
		}
		return
	}
	typ := websocket.MessageText
	if f.binary {
		typ = websocket.MessageBinary
	}
	if c.enqueueOut(outItem{data: f.data, typ: typ}) {
		c.hub.metrics.Inc("instancez_realtime_messages_total", "out", msgType(a.m.Event))
		c.hub.metrics.Add("instancez_realtime_bytes_total", int64(len(f.data)), "out")
	} else {
		if c.startClose() {
			c.hub.metrics.Inc("instancez_realtime_messages_dropped_total", "queue_full")
			c.log.Warn("slow consumer, closing", "reason", "limit")
			c.sendClose("limit", websocket.StatusPolicyViolation, "slow consumer")
		}
	}
}

// rejectOversized answers a broadcast over its channel's payload limit without queueing it.
func (c *Conn) rejectOversized(m phx.Msg) bool {
	g, ok := c.Grant(m.Topic)
	if !ok {
		return false
	}
	if limit := c.payloadLimit(g); limit > 0 && payloadSize(m) > limit {
		c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "payload")
		if g.Ack {
			c.replyError(m, `{"error":"payload_size_exceeded"}`)
		}
		return true
	}
	return false
}

func msgBytes(m phx.Msg) int { return payloadSize(m) + len(m.Topic) + len(m.Event) }

func (c *Conn) enqueue(m phx.Msg) {
	if c.closing.Load() {
		return
	}
	c.qmu.Lock()
	if len(c.queue) >= queueCap || c.queued+msgBytes(m) > maxQueueBytes {
		c.queue, c.queued = nil, 0
		c.qmu.Unlock()
		c.hub.metrics.Inc("instancez_realtime_messages_dropped_total", "queue_full")
		c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "queue")
		c.log.Warn("forward queue full", "topic", m.Topic, "reason", "queue")
		const msg = "Too many broadcasts queued on this socket"
		c.pushSystem(msg, m.Topic, deref(m.JoinRef))
		c.push("phx_close", "{}", m.Topic, deref(m.JoinRef), "")
		c.closeConn("limit", websocket.StatusPolicyViolation, msg)
		return
	}
	c.queue = append(c.queue, m)
	c.queued += msgBytes(m)
	start := !c.draining
	if start {
		c.draining = true
		// Callers are readLoop (before teardown's Wait) or watch (holds its own count).
		c.wg.Add(1)
	}
	c.qmu.Unlock()
	if start {
		go c.drain()
	}
}

func (c *Conn) drain() {
	defer c.wg.Done()
	for {
		c.qmu.Lock()
		if len(c.queue) == 0 || c.ctx.Err() != nil || c.closing.Load() {
			c.queue, c.queued, c.draining = nil, 0, false
			c.qmu.Unlock()
			return
		}
		m := c.queue[0]
		c.queue[0] = phx.Msg{}
		c.queue = c.queue[1:]
		c.queued -= msgBytes(m)
		c.qmu.Unlock()
		c.process(m)
	}
}

func (c *Conn) process(m phx.Msg) {
	if m.Event == "broadcast" {
		g, ok := c.Grant(m.Topic)
		if !ok {
			c.replyError(m, `{"reason":"unmatched topic"}`)
			return
		}
		if limit := c.payloadLimit(g); limit > 0 && payloadSize(m) > limit {
			c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "payload")
			if g.Ack {
				c.replyError(m, `{"error":"payload_size_exceeded"}`)
			}
			return
		}
		if d := c.bucket.take(c.hub.cfg.Now()); d > 0 {
			c.hub.metrics.Inc("instancez_realtime_rate_limited_total", "messages")
			if c.hub.sleep(c.ctx, d) != nil {
				return
			}
		}
		if fm := c.fastPrepare(m); fm != nil {
			c.fastDeliver(fm)
			return
		}
	}
	c.forward(m)
}

func payloadSize(m phx.Msg) int {
	if m.Bin != nil {
		return len(m.Bin.Payload)
	}
	return len(m.Payload)
}

func (c *Conn) replyError(m phx.Msg, response string) {
	if m.Ref == nil {
		return
	}
	c.push("phx_reply", `{"status":"error","response":`+response+`}`, m.Topic, deref(m.JoinRef), *m.Ref)
}

func (c *Conn) forward(m phx.Msg) {
	f := frameOf(m)
	ev := c.event("frame")
	ev.Frame = &f
	start := time.Now()
	res, err := c.call(ev)
	if err == nil {
		err = realtime.CheckVersion(res.V)
	}
	if err != nil {
		result := "error"
		if errors.Is(err, context.DeadlineExceeded) {
			result = "timeout"
		}
		c.hub.metrics.Observe("instancez_realtime_forward_duration_seconds", time.Since(start).Seconds(), result)
		if c.ctx.Err() != nil {
			return
		}
		c.log.Warn("forward failed", "event", m.Event, "topic", m.Topic, "reason", result)
		if m.Ref != nil {
			c.push("phx_reply", unableToConnect, m.Topic, deref(m.JoinRef), *m.Ref)
		}
		return
	}
	c.hub.metrics.Observe("instancez_realtime_forward_duration_seconds", time.Since(start).Seconds(), "ok")
	c.hub.apply(c.host, res.Messages, res.Channels)
}

func (c *Conn) event(kind string) realtime.Event {
	return realtime.Event{V: realtime.ContractVersion, Gateway: c.hub.cfg.Ref, Host: c.host, Conn: c.id, APIKey: c.apikey, Vsn: c.vsn, Kind: kind}
}

func (c *Conn) call(ev realtime.Event) (realtime.Result, error) {
	ctx, cancel := context.WithTimeout(c.ctx, c.hub.cfg.ForwardTimeout)
	defer cancel()
	return c.hub.forward(ctx, ev)
}

func frameOf(m phx.Msg) realtime.Frame {
	f := realtime.Frame{JoinRef: m.JoinRef, Ref: m.Ref, Topic: m.Topic, Event: m.Event, Payload: m.Payload}
	if b := m.Bin; b != nil {
		p := struct {
			Type    string          `json:"type"`
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload,omitempty"`
			Meta    json.RawMessage `json:"meta,omitempty"`
		}{"broadcast", b.UserEvent, nil, b.Meta}
		if b.JSON {
			p.Payload = b.Payload
		} else {
			f.Binary = true
			f.PayloadB64 = base64.StdEncoding.EncodeToString(b.Payload)
		}
		f.Payload, _ = json.Marshal(p)
	}
	return f
}

// watch enforces heartbeat, idle and grant-expiry deadlines.
func (c *Conn) watch() {
	defer c.wg.Done()
	cfg := c.hub.cfg
	for {
		now := cfg.Now()
		for _, e := range c.takeExpired(now.Unix()) {
			c.log.Warn("grant expired", "topic", e.topic, "reason", "token_expired")
			c.pushSystem("Token has expired 0 seconds ago", e.topic, e.joinRef)
			c.push("phx_close", "{}", e.topic, e.joinRef, "")
			jr := e.joinRef
			c.enqueue(phx.Msg{JoinRef: &jr, Topic: e.topic, Event: "phx_leave", Payload: json.RawMessage("{}")})
		}
		hbAt := c.hub.epoch.Add(time.Duration(c.lastRecv.Load())).Add(cfg.HeartbeatTimeout)
		if !now.Before(hbAt) {
			c.closeConn("heartbeat_timeout", websocket.StatusNormalClosure, "heartbeat timeout")
			return
		}
		next := hbAt
		nextExp, noChanSince := c.schedule()
		if !noChanSince.IsZero() {
			idleAt := noChanSince.Add(cfg.IdleTimeout)
			if !now.Before(idleAt) {
				c.closeConn("idle", websocket.StatusGoingAway, "No channels joined")
				return
			}
			next = minTime(next, idleAt)
		}
		if !nextExp.IsZero() {
			next = minTime(next, nextExp)
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.wake:
		case <-c.hub.after(next.Sub(now)):
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
