package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

func TestFastPathInvalidFramesSpendTokens(t *testing.T) {
	r := newRig(t, withClock())
	g := fastGrant
	g.Ack = true
	s := r.conn("a.example.com", "s", phx.V2, g)
	for i := 0; i < int(bucketBurst); i++ {
		if !r.send(s, jsonBC(room, "1", "", "{}")) {
			t.Fatalf("invalid frame %d not rejected inline", i)
		}
	}
	if len(s.frames()) != int(bucketBurst) {
		t.Fatal("burst replies missing")
	}
	if r.send(s, jsonBC(room, "1", "", "{}")) || len(s.frames()) != 0 {
		t.Fatal("invalid frames over the bucket must queue, not reply")
	}
	t.Run("queued frames keep reply order", func(t *testing.T) {
		r.e.clk.Advance(time.Second)
		s.qmu.Lock()
		s.queue = append(s.queue, phx.Msg{})
		s.qmu.Unlock()
		if r.send(s, jsonBC(room, "1", "", "{}")) || len(s.frames()) != 0 {
			t.Fatal("error reply overtook the queue")
		}
	})
}

const room = "realtime:room"

var fastGrant = realtime.Grant{Read: true, Write: true, Fanout: "local"}

func readGrant() realtime.Grant { return realtime.Grant{Read: true, Fanout: "local"} }

// fakeConn registers a socketless conn whose frames land in c.outQ.
func fakeConn(h *Hub, host, id, vsn string) *Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.hosts[host]
	if hs == nil {
		hs = &hostState{conns: map[string]*Conn{}}
		h.hosts[host] = hs
	}
	c := &Conn{hub: h, id: id, host: host, vsn: vsn, log: h.log, maxPayload: 1 << 20,
		outWake: make(chan struct{}, 1), chans: map[string]*chanState{},
		bucket: bucket{tokens: bucketBurst, last: h.cfg.Now()}}
	hs.conns[id] = c
	hs.count++
	h.conns[id] = c
	return c
}

func (c *Conn) frames() []outItem {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	out := c.outQ
	c.outQ = nil
	return out
}

func jsonBC(topic, ref, event, payload string) phx.Msg {
	r := ref
	jr := "1"
	p := fmt.Sprintf(`{"type":"broadcast","event":%q,"payload":%s}`, event, payload)
	return phx.Msg{JoinRef: &jr, Ref: &r, Topic: topic, Event: "broadcast", Payload: json.RawMessage(p)}
}

func binBC(topic, event string, payload []byte, isJSON bool, meta string) phx.Msg {
	b := &phx.UserBroadcast{UserEvent: event, JSON: isJSON, Payload: payload}
	if meta != "" {
		b.Meta = json.RawMessage(meta)
	}
	return phx.Msg{Topic: topic, Event: "broadcast", Bin: b}
}

type k4 struct {
	topic, event, meta string
	json               bool
	payload            []byte
}

func decodeK4(t *testing.T, b []byte) k4 {
	t.Helper()
	if len(b) < 5 || b[0] != 4 {
		t.Fatalf("not a kind 4 frame: %v", b)
	}
	tl, el, ml := int(b[1]), int(b[2]), int(b[3])
	off := 5
	f := k4{json: b[4] == 1}
	f.topic, off = string(b[off:off+tl]), off+tl
	f.event, off = string(b[off:off+el]), off+el
	f.meta, off = string(b[off:off+ml]), off+ml
	f.payload = b[off:]
	return f
}

type fastRig struct {
	e *env
	h *Hub
}

func newRig(t *testing.T, opts ...envOpt) *fastRig {
	e := newEnv(t, opts...)
	return &fastRig{e: e, h: e.hub}
}

func (r *fastRig) conn(host, id, vsn string, g realtime.Grant) *Conn {
	c := fakeConn(r.h, host, id, vsn)
	c.setGrant(room, "jr-"+id, g)
	return c
}

func (r *fastRig) send(c *Conn, m phx.Msg) bool { return (*r.h.filter.Load())(c, m) }

func (r *fastRig) broadcasts(path string) string {
	return fmt.Sprintf(`instancez_realtime_broadcasts_total{path=%q} 1`, path)
}

func TestFastPathEligibility(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	past := time.Now().Add(-time.Hour).Unix()
	cases := []struct {
		name string
		mod  func(*realtime.Grant)
		meta string
		fast bool
	}{
		{"eligible", func(*realtime.Grant) {}, "", true},
		{"future exp", func(g *realtime.Grant) { g.Exp = exp }, "", true},
		{"past exp", func(g *realtime.Grant) { g.Exp = past }, "", false},
		{"exp now", func(g *realtime.Grant) { g.Exp = time.Now().Unix() }, "", false},
		{"no write", func(g *realtime.Grant) { g.Write = false }, "", false},
		{"persist true", func(*realtime.Grant) {}, `{"persist":true}`, false},
		{"persist ttl", func(*realtime.Grant) {}, `{"persist":{"ttl":5}}`, false},
		{"persist escaped key", func(*realtime.Grant) {}, `{"pers\u0069st":true}`, false},
		{"persist garbage meta", func(*realtime.Grant) {}, `[1`, false},
		{"other meta", func(*realtime.Grant) {}, `{"x":1}`, true},
		{"persist false", func(*realtime.Grant) {}, `{"persist":false}`, false},
		{"fanout serve", func(g *realtime.Grant) { g.Fanout = "serve" }, "", false},
		{"fanout unset", func(g *realtime.Grant) { g.Fanout = "" }, "", false},
		{"fanout junk", func(g *realtime.Grant) { g.Fanout = "LOCAL" }, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			g := fastGrant
			tc.mod(&g)
			s := r.conn("a.example.com", "s", phx.V2, g)
			rx := r.conn("a.example.com", "r", phx.V2, readGrant())
			got := r.send(s, binBC(room, "e", []byte(`{"x":1}`), true, tc.meta))
			if got != tc.fast {
				t.Fatalf("handled = %v, want %v", got, tc.fast)
			}
			if n := len(rx.frames()); (n == 1) != tc.fast || n > 1 {
				t.Errorf("receiver frames = %d", n)
			}
			if has := strings.Contains(r.e.prom(), r.broadcasts("fast")); has != tc.fast {
				t.Errorf("fast counter = %v", has)
			}
		})
	}
	t.Run("persist inside json payload meta", func(t *testing.T) {
		r := newRig(t)
		s := r.conn("a.example.com", "s", phx.V2, fastGrant)
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		m := jsonBC(room, "1", "e", "{}")
		m.Payload = json.RawMessage(`{"type":"broadcast","event":"e","payload":{},"meta":{"persist":{"ttl":5}}}`)
		if r.send(s, m) || len(rx.frames()) != 0 {
			t.Error("persist in payload.meta took the fast path")
		}
	})
	t.Run("no grant", func(t *testing.T) {
		r := newRig(t)
		s := fakeConn(r.h, "a.example.com", "s", phx.V2)
		if r.send(s, jsonBC(room, "1", "e", "{}")) {
			t.Error("handled without grant")
		}
	})
	t.Run("sender needs no read", func(t *testing.T) {
		r := newRig(t)
		s := r.conn("a.example.com", "s", phx.V2, realtime.Grant{Write: true, Fanout: "local"})
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		if !r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 1 {
			t.Error("write-only sender must fan out")
		}
	})
	t.Run("recipient without read or expired gets nothing", func(t *testing.T) {
		r := newRig(t)
		s := r.conn("a.example.com", "s", phx.V2, fastGrant)
		noRead := r.conn("a.example.com", "n", phx.V2, realtime.Grant{Fanout: "local"})
		expired := r.conn("a.example.com", "x", phx.V2, realtime.Grant{Read: true, Exp: past})
		ok := r.conn("a.example.com", "ok", phx.V2, readGrant())
		r.send(s, jsonBC(room, "1", "e", "{}"))
		if len(noRead.frames())+len(expired.frames()) != 0 || len(ok.frames()) != 1 {
			t.Error("recipient filtering wrong")
		}
	})
}

func TestFastPathSelfExcludesSender(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(s.frames()) != 0 || len(rx.frames()) != 1 {
		t.Error("sender must not receive its own broadcast")
	}
}

func TestFastPathSelfIncludesSender(t *testing.T) {
	r := newRig(t)
	g := fastGrant
	g.Self = true
	s := r.conn("a.example.com", "s", phx.V2, g)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(s.frames()) != 1 || len(rx.frames()) != 1 {
		t.Error("self must deliver to sender and peers")
	}
}

func TestFastPathSelfNeedsRead(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, realtime.Grant{Write: true, Self: true, Fanout: "local"})
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(s.frames()) != 0 {
		t.Error("self must not bypass read")
	}
}

func TestFastPathAckReply(t *testing.T) {
	r := newRig(t)
	g := fastGrant
	g.Ack = true
	s := r.conn("a.example.com", "s", phx.V2, g)
	r.conn("a.example.com", "r", phx.V2, readGrant())
	r.send(s, jsonBC(room, "7", "e", "{}"))
	fr := s.frames()
	want := `["1","7","realtime:room","phx_reply",{"status":"ok","response":{}}]`
	if len(fr) != 1 || string(fr[0].data) != want {
		t.Fatalf("ack frames %v", fr)
	}
	t.Run("ack without ref is silent", func(t *testing.T) {
		m := jsonBC(room, "", "e", "{}")
		m.Ref = nil
		r.send(s, m)
		if len(s.frames()) != 0 {
			t.Error("ack without ref")
		}
	})
	t.Run("ack on v1 sender", func(t *testing.T) {
		s1 := r.conn("a.example.com", "s1", phx.V1, g)
		r.send(s1, jsonBC(room, "9", "e", "{}"))
		fr := s1.frames()
		if len(fr) != 1 || !strings.Contains(string(fr[0].data), `"ref":"9"`) || !strings.Contains(string(fr[0].data), `"phx_reply"`) {
			t.Errorf("v1 ack %v", fr)
		}
	})
}

func TestFastPathNoAckNoReply(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	r.send(s, jsonBC(room, "7", "e", "{}"))
	if len(s.frames()) != 0 {
		t.Error("reply without ack")
	}
	r.send(s, jsonBC(room, "8", "", "{}"))
	if len(s.frames()) != 0 {
		t.Error("error reply without ack")
	}
}

func TestFastPathPublicPrivateIsolation(t *testing.T) {
	for _, senderPrivate := range []bool{false, true} {
		t.Run(fmt.Sprintf("sender private=%v", senderPrivate), func(t *testing.T) {
			r := newRig(t)
			g := fastGrant
			g.Private = senderPrivate
			s := r.conn("a.example.com", "s", phx.V2, g)
			same := r.conn("a.example.com", "same", phx.V2, realtime.Grant{Read: true, Private: senderPrivate, Fanout: "local"})
			other := r.conn("a.example.com", "other", phx.V2, realtime.Grant{Read: true, Private: !senderPrivate, Fanout: "local"})
			r.send(s, jsonBC(room, "1", "e", "{}"))
			if len(same.frames()) != 1 || len(other.frames()) != 0 {
				t.Error("private and public topics leaked into each other")
			}
		})
	}
}

func TestFastPathHostScoped(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	same := r.conn("a.example.com", "same", phx.V2, readGrant())
	foreign := r.conn("b.example.com", "foreign", phx.V2, readGrant())
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(same.frames()) != 1 || len(foreign.frames()) != 0 {
		t.Error("broadcast crossed hosts")
	}
}

func TestFanoutControlUpdate(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	op := func(mode string, private bool) {
		r.h.apply("a.example.com", nil, []realtime.ChannelOp{{Op: "fanout", Topic: room, Private: private, Fanout: mode}})
	}
	op("serve", false)
	if r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 0 {
		t.Fatal("serve mode must not fast path")
	}
	op("local", true)
	if r.send(s, jsonBC(room, "1", "e", "{}")) {
		t.Fatal("fanout for the private topic must not flip the public one")
	}
	op("local", false)
	if !r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 1 {
		t.Fatal("local mode must fast path")
	}
}

func TestFastPathEncodesOncePerVsn(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	var v2, v1 []*Conn
	for i := 0; i < 20; i++ {
		v2 = append(v2, r.conn("a.example.com", fmt.Sprintf("v2-%d", i), phx.V2, readGrant()))
		v1 = append(v1, r.conn("a.example.com", fmt.Sprintf("v1-%d", i), phx.V1, readGrant()))
	}
	r.send(s, jsonBC(room, "1", "e", `{"a":1}`))
	same := func(cs []*Conn, joinRefDiffers bool) {
		first := cs[0].frames()[0].data
		for _, c := range cs[1:] {
			d := c.frames()[0].data
			if !joinRefDiffers && &d[0] != &first[0] {
				t.Fatalf("%s frame re-encoded", c.vsn)
			}
		}
	}
	same(v2, false)
	for _, c := range v1 {
		fr := c.frames()
		if len(fr) != 1 || !strings.Contains(string(fr[0].data), `"join_ref":"jr-`+c.id+`"`) {
			t.Fatalf("v1 frame must carry the recipient join_ref: %v", fr)
		}
	}
	t.Run("allocs do not scale with recipients", func(t *testing.T) {
		measure := func(n int) float64 {
			r := newRig(t)
			s := r.conn("a.example.com", "s", phx.V2, fastGrant)
			var rx []*Conn
			for i := 0; i < n; i++ {
				rx = append(rx, r.conn("a.example.com", fmt.Sprintf("r%d", i), phx.V2, readGrant()))
			}
			m := jsonBC(room, "1", "e", `{"a":1}`)
			return testing.AllocsPerRun(20, func() {
				r.send(s, m)
				s.bucket.tokens = bucketBurst
				for _, c := range rx {
					c.frames()
				}
			})
		}
		small, large := measure(5), measure(200)
		// deliver metrics cost 2 allocs per recipient; an encode would make it 3
		if perRecipient := (large - small) / 195; perRecipient > 2.2 {
			t.Errorf("%.2f allocs per recipient (%v for 5, %v for 200)", perRecipient, small, large)
		}
	})
}

func TestBinaryToV1RecipientSkipped(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	v1 := r.conn("a.example.com", "v1", phx.V1, readGrant())
	v2 := r.conn("a.example.com", "v2", phx.V2, readGrant())
	if !r.send(s, binBC(room, "blob", []byte{0, 1, 2}, false, "")) {
		t.Fatal("binary broadcast not handled")
	}
	if len(v1.frames()) != 0 {
		t.Error("v1 recipient got binary")
	}
	fr := v2.frames()
	if len(fr) != 1 || fr[0].typ != websocket.MessageBinary {
		t.Fatalf("v2 frames %v", fr)
	}
	if f := decodeK4(t, fr[0].data); f.json || !bytes.Equal(f.payload, []byte{0, 1, 2}) || f.event != "blob" {
		t.Errorf("%+v", f)
	}
	if !strings.Contains(r.e.prom(), `instancez_realtime_messages_dropped_total{reason="binary_on_v1"} 1`) {
		t.Error("skip not counted")
	}
}

func TestBroadcastPayloadVariants(t *testing.T) {
	jsonCases := []string{`null`, `0`, `""`, `[]`, `{}`, `false`, `-1.5e3`, `{"é":{"日本":["😀",null]}}`}
	for _, p := range jsonCases {
		t.Run("json "+p, func(t *testing.T) {
			r := newRig(t)
			s := r.conn("a.example.com", "s", phx.V2, fastGrant)
			v2 := r.conn("a.example.com", "v2", phx.V2, readGrant())
			v1 := r.conn("a.example.com", "v1", phx.V1, readGrant())
			if !r.send(s, jsonBC(room, "1", "e", p)) {
				t.Fatal("not handled")
			}
			if f := decodeK4(t, v2.frames()[0].data); string(f.payload) != p || !f.json {
				t.Errorf("v2 payload %q", f.payload)
			}
			if got := string(v1.frames()[0].data); !strings.Contains(got, `"payload":`+p+`}`) {
				t.Errorf("v1 frame %s", got)
			}
		})
	}
	t.Run("missing payload becomes null", func(t *testing.T) {
		r := newRig(t)
		s := r.conn("a.example.com", "s", phx.V2, fastGrant)
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		m := jsonBC(room, "1", "e", "")
		m.Payload = json.RawMessage(`{"type":"broadcast","event":"e"}`)
		r.send(s, m)
		if f := decodeK4(t, rx.frames()[0].data); string(f.payload) != "null" {
			t.Errorf("payload %q", f.payload)
		}
	})
	t.Run("zero byte binary", func(t *testing.T) {
		r := newRig(t)
		s := r.conn("a.example.com", "s", phx.V2, fastGrant)
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		if !r.send(s, binBC(room, "e", nil, false, "")) {
			t.Fatal("not handled")
		}
		if f := decodeK4(t, rx.frames()[0].data); len(f.payload) != 0 || f.json {
			t.Errorf("%+v", f)
		}
	})
	t.Run("max payload boundary", func(t *testing.T) {
		const max = 64
		r := newRig(t)
		g := fastGrant
		g.Ack = true
		g.Limits.MaxPayload = max
		s := r.conn("a.example.com", "s", phx.V2, g)
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		ref := "r1"
		at := binBC(room, "e", bytes.Repeat([]byte{1}, max), false, "")
		at.Ref = &ref
		if !r.send(s, at) || len(rx.frames()) != 1 || !strings.Contains(string(s.frames()[0].data), `"status":"ok"`) {
			t.Fatal("exactly max_payload must pass")
		}
		over := binBC(room, "e", bytes.Repeat([]byte{1}, max+1), false, "")
		over.Ref = &ref
		if !r.send(s, over) {
			t.Fatal("oversize must be handled locally")
		}
		reply := s.frames()
		if len(rx.frames()) != 0 || len(reply) != 1 || !strings.Contains(string(reply[0].data), `{"status":"error","response":{"error":"payload_size_exceeded"}}`) {
			t.Fatalf("oversize reply %v", reply)
		}
		if !strings.Contains(r.e.prom(), `instancez_realtime_rate_limited_total{kind="payload"} 1`) {
			t.Error("oversize not counted")
		}
	})
	t.Run("oversize without ack is silent", func(t *testing.T) {
		r := newRig(t)
		g := fastGrant
		g.Limits.MaxPayload = 4
		s := r.conn("a.example.com", "s", phx.V2, g)
		rx := r.conn("a.example.com", "r", phx.V2, readGrant())
		r.send(s, binBC(room, "e", []byte("12345"), false, ""))
		if len(s.frames())+len(rx.frames()) != 0 {
			t.Error("silent drop expected")
		}
	})
}

func TestBroadcastEventLength(t *testing.T) {
	cases := []struct {
		name  string
		event string
		ok    bool
	}{
		{"empty", "", false},
		{"one", "a", true},
		{"255", strings.Repeat("a", 255), true},
		{"256", strings.Repeat("a", 256), false},
		{"multibyte 254 bytes", strings.Repeat("é", 127), true},
		{"multibyte 256 bytes", strings.Repeat("é", 128), false},
		{"emoji 252 bytes", strings.Repeat("😀", 63), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			g := fastGrant
			g.Ack = true
			s := r.conn("a.example.com", "s", phx.V2, g)
			rx := r.conn("a.example.com", "r", phx.V2, readGrant())
			if !r.send(s, jsonBC(room, "1", tc.event, "{}")) {
				t.Fatal("must be handled locally either way")
			}
			got := rx.frames()
			reply := string(s.frames()[0].data)
			if tc.ok {
				if len(got) != 1 || decodeK4(t, got[0].data).event != tc.event || !strings.Contains(reply, `"ok"`) {
					t.Errorf("valid event rejected: %v %s", got, reply)
				}
				return
			}
			if len(got) != 0 || !strings.Contains(reply, `{"status":"error","response":{"error":"invalid_event"}}`) {
				t.Errorf("invalid event delivered or wrong reply: %s", reply)
			}
		})
	}
}

func TestSocketBucketDelay(t *testing.T) {
	r := newRig(t, withClock())
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	for i := 0; i < int(bucketBurst); i++ {
		if !r.send(s, jsonBC(room, "1", "e", "{}")) {
			t.Fatalf("burst frame %d not handled inline", i)
		}
	}
	if len(rx.frames()) != int(bucketBurst) {
		t.Fatal("burst not delivered")
	}
	if r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 0 {
		t.Fatal("frame over the burst must wait for a token")
	}
	r.e.clk.Advance(5 * time.Millisecond)
	if r.send(s, jsonBC(room, "1", "e", "{}")) {
		t.Fatal("half a token must not pass")
	}
	r.e.clk.Advance(10 * time.Millisecond)
	if !r.send(s, jsonBC(room, "1", "e", "{}")) {
		t.Fatal("refilled token must pass")
	}
}

func TestFastPathRespectsQueueOrder(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	s.qmu.Lock()
	s.queue = append(s.queue, phx.Msg{})
	s.qmu.Unlock()
	if r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 0 {
		t.Error("fast path must not overtake queued frames")
	}
}

func TestFastPathBurstOverBucketIsDelayedAndCounted(t *testing.T) {
	e := newEnv(t, withClock())
	e.hub.sleep = func(_ context.Context, d time.Duration) error { e.clk.Advance(d); return nil }
	e.up.setHandler(joinHandler(fastGrant))
	c := e.dial("p1.example.com")
	c.join(room, "1")
	rx := fakeConn(e.hub, "p1.example.com", "rx", phx.V2)
	rx.setGrant(room, "9", readGrant())
	const n = 1100
	for i := 0; i < n; i++ {
		c.send(fmt.Sprintf(`["1","b%d","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{"i":%d}}]`, i, i))
	}
	var got [][]byte
	eventually(t, "all fast delivered", func() bool {
		for _, it := range rx.frames() {
			got = append(got, it.data)
		}
		return len(got) == n
	})
	for i, b := range got {
		if want := fmt.Sprintf(`{"i":%d}`, i); string(decodeK4(t, b).payload) != want {
			t.Fatalf("frame %d out of order: %s", i, decodeK4(t, b).payload)
		}
	}
	if e.up.kinds("frame") != 1 {
		t.Errorf("fast path leaked %d frames to serve", e.up.kinds("frame")-1)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_rate_limited_total{kind="messages"}`) ||
		strings.Contains(e.prom(), `instancez_realtime_rate_limited_total{kind="messages"} 0`) {
		t.Errorf("over-bucket broadcasts not counted:\n%s", e.prom())
	}
	if !strings.Contains(e.prom(), fmt.Sprintf(`instancez_realtime_broadcasts_total{path="fast"} %d`, n)) {
		t.Error("fast counter")
	}
}

func TestRegressionKind3MultiByteLengths(t *testing.T) {
	topic := "realtime:café-日本-😀"
	event := strings.Repeat("日", 85)
	meta := `{"k":"é"}`
	payload := []byte(`{"msg":"héllo"}`)
	parts := []string{"1", "2", topic, event, meta}
	frame := []byte{3}
	for _, p := range parts {
		frame = append(frame, byte(len(p)))
	}
	frame = append(frame, 1)
	for _, p := range parts {
		frame = append(frame, p...)
	}
	frame = append(frame, payload...)
	m, err := phx.Decode(phx.V2, frame, true)
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	g := fastGrant
	s := fakeConn(r.h, "a.example.com", "s", phx.V2)
	s.setGrant(topic, "1", g)
	rx := fakeConn(r.h, "a.example.com", "r", phx.V2)
	rx.setGrant(topic, "5", readGrant())
	if !r.send(s, m) {
		t.Fatal("not handled")
	}
	f := decodeK4(t, rx.frames()[0].data)
	if f.topic != topic || f.event != event || f.meta != "" || string(f.payload) != string(payload) || !f.json {
		t.Errorf("%+v", f)
	}
}

func TestRegressionJSONPayloadBytesNotReencoded(t *testing.T) {
	odd := "{ \"b\" : 1,\t\"a\":\"\\u00e9\\/\" ,\"c\":[1.0,  2e2 ] }"
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	v2 := r.conn("a.example.com", "v2", phx.V2, readGrant())
	v1 := r.conn("a.example.com", "v1", phx.V1, readGrant())
	t.Run("json frame", func(t *testing.T) {
		r.send(s, jsonBC(room, "1", "e", odd))
		if got := string(decodeK4(t, v2.frames()[0].data).payload); got != odd {
			t.Errorf("v2 payload %q", got)
		}
		if got := string(v1.frames()[0].data); !strings.Contains(got, `"payload":`+odd+`}`) {
			t.Errorf("v1 frame %s", got)
		}
	})
	t.Run("kind 3 json", func(t *testing.T) {
		r.send(s, binBC(room, "e", []byte(odd), true, ""))
		if got := string(decodeK4(t, v2.frames()[0].data).payload); got != odd {
			t.Errorf("v2 payload %q", got)
		}
		if got := string(v1.frames()[0].data); !strings.Contains(got, `"payload":`+odd+`}`) {
			t.Errorf("v1 frame %s", got)
		}
	})
}

func TestRegressionExpiredGrantBlocksFastPath(t *testing.T) {
	r := newRig(t, withClock())
	g := fastGrant
	g.Exp = r.e.clk.Now().Unix() + 10
	s := r.conn("a.example.com", "s", phx.V2, g)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	if !r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 1 {
		t.Fatal("live grant must fast path")
	}
	r.e.clk.Advance(10 * time.Second)
	if r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 0 {
		t.Fatal("expired grant must not fast path")
	}
	rx2 := r.conn("a.example.com", "r2", phx.V2, realtime.Grant{Read: true, Exp: g.Exp})
	s.setGrant(room, "jr-s", fastGrant)
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(rx2.frames()) != 0 {
		t.Fatal("expired recipient must not receive")
	}
}

func TestRegressionRevokedWriteBlocksFastPath(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	revoked := fastGrant
	revoked.Write = false
	s.setGrant(room, "jr-s", revoked)
	if r.send(s, jsonBC(room, "1", "e", "{}")) || len(rx.frames()) != 0 {
		t.Fatal("revoked write must not fast path")
	}
	s.delGrant(room, "jr-s")
	if r.send(s, jsonBC(room, "1", "e", "{}")) {
		t.Fatal("deleted grant must not fast path")
	}
}

func TestFastPathConcurrent(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			c := fakeConn(r.h, "a.example.com", fmt.Sprintf("c%d", i), phx.V2)
			c.setGrant(room, "j", readGrant())
			r.h.apply("a.example.com", nil, []realtime.ChannelOp{{Op: "fanout", Topic: room, Fanout: "local"}})
			c.releaseGrants()
			r.h.mu.Lock()
			delete(r.h.hosts["a.example.com"].conns, c.id)
			r.h.mu.Unlock()
		}
	}()
	for i := 0; i < 300; i++ {
		s.qmu.Lock()
		s.bucket.tokens = bucketBurst
		s.qmu.Unlock()
		r.send(s, jsonBC(room, "1", "e", "{}"))
	}
	<-done
}

func BenchmarkFastPathFanout100(b *testing.B) {
	e := newEnvB(b)
	h := e.hub
	s := fakeConn(h, "a.example.com", "s", phx.V2)
	s.setGrant(room, "j", fastGrant)
	rx := make([]*Conn, 100)
	for i := range rx {
		rx[i] = fakeConn(h, "a.example.com", fmt.Sprintf("r%d", i), phx.V2)
		rx[i].setGrant(room, "j", readGrant())
	}
	m := jsonBC(room, "1", "e", `{"hello":"world"}`)
	f := *h.filter.Load()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.bucket.tokens = bucketBurst
		f(s, m)
		for _, c := range rx {
			c.outQ = c.outQ[:0]
		}
	}
	b.ReportMetric(float64(b.N*100)/b.Elapsed().Seconds(), "deliveries/s")
}

func BenchmarkKind4Encode(b *testing.B) {
	payload := []byte(`{"hello":"world","n":[1,2,3]}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := phx.EncodeUserBroadcast(room, "event", nil, payload, true); err != nil {
			b.Fatal(err)
		}
	}
}

func newEnvB(b *testing.B) *env {
	policy, _ := realtime.NewHostPolicy([]string{"example.com"}, nil, "")
	m := realtime.NewMetrics()
	h := NewHub(Config{Hosts: policy, Metrics: m, Upstream: &fakeUp{}})
	return &env{hub: h, metrics: m}
}

func TestFastPathSingleProjectCrossesHosts(t *testing.T) {
	r := newRig(t)
	r.h.cfg.SingleProject = true
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	other := r.conn("b.example.com", "other", phx.V2, readGrant())
	r.send(s, jsonBC(room, "1", "e", "{}"))
	if len(other.frames()) != 1 {
		t.Error("same-project conn on another hostname must receive the fast broadcast")
	}
}

func TestFastPathCountsBeforeDelivery(t *testing.T) {
	r := newRig(t)
	s := r.conn("a.example.com", "s", phx.V2, fastGrant)
	rx := r.conn("a.example.com", "r", phx.V2, readGrant())
	rx.outMu.Lock()
	done := make(chan struct{})
	go func() {
		r.send(s, jsonBC(room, "1", "e", "{}"))
		close(done)
	}()
	eventually(t, "fast counter bumped while delivery is still blocked", func() bool {
		return strings.Contains(r.e.prom(), r.broadcasts("fast"))
	})
	rx.outMu.Unlock()
	<-done
	if n := len(rx.frames()); n != 1 {
		t.Errorf("receiver frames = %d", n)
	}
}
