package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
)

const maxIdleOutCap = 64

func stallQueue(c *Conn, n int) {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	for i := 0; i < n; i++ {
		c.outQ = append(c.outQ, outItem{data: []byte("x"), typ: websocket.MessageText})
	}
}

func TestOutboundQueueStartsEmptyAndShrinks(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	sc.outMu.Lock()
	if cap(sc.outQ) != 0 {
		t.Errorf("cap %d at connect, want 0", cap(sc.outQ))
	}
	sc.outMu.Unlock()
	for i := 0; i < 3; i++ {
		c.heartbeat(fmt.Sprint(i))
	}
	sc.outMu.Lock()
	defer sc.outMu.Unlock()
	if len(sc.outQ) != 0 || cap(sc.outQ) > maxIdleOutCap {
		t.Errorf("after drain len=%d cap=%d", len(sc.outQ), cap(sc.outQ))
	}
}

func TestOutboundQueueDropsLargeBackingArray(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	stallQueue(sc, 500)
	sc.wakeWriter()
	for i := 0; i < 500; i++ {
		if got := c.recv(); got != "x" {
			t.Fatalf("frame %d = %q", i, got)
		}
	}
	c.heartbeat("h")
	sc.outMu.Lock()
	defer sc.outMu.Unlock()
	if cap(sc.outQ) > maxIdleOutCap {
		t.Errorf("cap %d kept after a 500-frame burst", cap(sc.outQ))
	}
}

func TestOutboundQueueLimit(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.OutboundQueue = 4 })
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	if len(sc.outWake) != 0 {
		t.Fatal("writer already woken before the stall")
	}
	stallQueue(sc, 4)
	sc.push("system", `{}`, "t", "1", "")
	c.expectClose(websocket.StatusPolicyViolation, "slow consumer")
}

func TestOutboundCapCountsInflightBatch(t *testing.T) {
	h := NewHub(Config{OutboundQueue: 4})
	c := &Conn{hub: h, outWake: make(chan struct{}, 1)}
	c.outInflight = 3
	if !c.enqueueOut(outItem{}) {
		t.Fatal("4th pending frame (3 in flight + 1) refused")
	}
	if c.enqueueOut(outItem{}) {
		t.Error("5th pending frame accepted: cap is 4 in total, not 4 queued plus the batch")
	}
	c.outMu.Lock()
	n := len(c.outQ)
	c.outMu.Unlock()
	if n != 1 {
		t.Errorf("queued %d, want 1", n)
	}
}

func TestSlowConsumerCapsTotalPendingFrames(t *testing.T) {
	const limit = 4
	e := newEnv(t, func(c *Config, _ *env) { c.OutboundQueue = limit })
	e.dial("p1.example.com") // never reads
	sc := e.onlyConn("p1.example.com")
	big := []byte(strings.Repeat("x", 1<<20))
	for i := 0; i < 2000 && !sc.closing.Load(); i++ {
		if !sc.enqueueOut(outItem{data: big, typ: websocket.MessageText}) {
			sc.closeConn("limit", websocket.StatusPolicyViolation, "slow consumer")
		}
		sc.outMu.Lock()
		pending := len(sc.outQ) + sc.outInflight
		sc.outMu.Unlock()
		if pending > limit {
			t.Fatalf("pending %d frames, cap %d", pending, limit)
		}
	}
	if !sc.closing.Load() {
		t.Fatal("slow consumer never closed")
	}
}

func TestEnqueueOutRespectsLimitAndOrder(t *testing.T) {
	h := NewHub(Config{OutboundQueue: 3})
	c := &Conn{hub: h, outWake: make(chan struct{}, 1)}
	for i := 0; i < 3; i++ {
		if !c.enqueueOut(outItem{data: []byte{byte(i)}}) {
			t.Fatalf("enqueue %d refused", i)
		}
	}
	if c.enqueueOut(outItem{}) {
		t.Error("4th enqueue accepted past the limit")
	}
	if len(c.outWake) != 1 {
		t.Errorf("wake len %d, want exactly 1", len(c.outWake))
	}
	for i, it := range c.outQ {
		if it.data[0] != byte(i) {
			t.Errorf("order broken at %d", i)
		}
	}
}

func TestSlowConsumerClosesImmediatelyWhenQueueFull(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.OutboundQueue = 4 })
	e.dial("p1.example.com") // never reads
	id := e.onlyConn("p1.example.com").id
	data := json.RawMessage(`{"event":"big","payload":{"p":"` + strings.Repeat("x", 256*1024) + `"}}`)
	to := make([]realtime.Recipient, 200)
	for i := range to {
		to[i] = realtime.Recipient{Conn: id, Topic: "realtime:r", JoinRef: "1"}
	}
	start := time.Now()
	if _, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Messages: []realtime.Outbound{{Event: "broadcast", Data: data, To: to}}}); err != nil {
		t.Fatal(err)
	}
	e.up.waitKind(t, "disconnect", 1)
	if d := time.Since(start); d >= writeTimeout/2 {
		t.Errorf("server took %s to drop a stalled peer, want well under the %s write timeout", d, writeTimeout)
	}
}

func TestCloseFlushesQueuedFrames(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	stallQueue(sc, 3)
	sc.closeConn("drain", websocket.StatusGoingAway, "going away")
	for i := 0; i < 3; i++ {
		if got := c.recv(); got != "x" {
			t.Fatalf("frame %d = %q before close", i, got)
		}
	}
	c.expectClose(websocket.StatusGoingAway, "going away")
}

func TestCloseOnFullQueueDoesNotGrowQueue(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.OutboundQueue = 4 })
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	stallQueue(sc, 4)
	sc.closeConn("drain", websocket.StatusGoingAway, "going away")
	c.expectClose(websocket.StatusGoingAway, "going away")
	sc.outMu.Lock()
	defer sc.outMu.Unlock()
	if len(sc.outQ) != 4 {
		t.Errorf("queue grew to %d past the cap", len(sc.outQ))
	}
}

func TestEnqueueAfterWriterExitDoesNotBlock(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	_ = c.ws.CloseNow()
	<-sc.writerDone
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5000; i++ {
			sc.enqueueOut(outItem{})
		}
		sc.sendClose("error", websocket.StatusGoingAway, "x")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue after writer exit blocked")
	}
}

func TestOutboundOrderUnderConcurrentEnqueue(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	const n = 800
	go func() {
		for i := 0; i < n; i++ {
			for !sc.enqueueOut(outItem{data: []byte(fmt.Sprint(i)), typ: websocket.MessageText}) {
				runtime.Gosched()
			}
		}
	}()
	for i := 0; i < n; i++ {
		if got := c.recv(); got != fmt.Sprint(i) {
			t.Fatalf("frame %d = %q", i, got)
		}
	}
}

func BenchmarkHubConnMemory(b *testing.B) {
	const n = 500
	for i := 0; i < b.N; i++ {
		policy, _ := realtime.NewHostPolicy([]string{"example.com"}, nil, "")
		hub := NewHub(Config{
			Ref: realtime.GatewayRef{ID: "gw", Boot: "b", URL: "http://gw"}, Upstream: &fakeUp{},
			Hosts: policy, SingleProject: true, Metrics: realtime.NewMetrics(),
		})
		srv := httptest.NewServer(http.HandlerFunc(hub.ServeWS))
		addr := srv.Listener.Addr().String()
		hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, n, addr)
		}}}
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		conns := make([]*websocket.Conn, 0, n)
		for j := 0; j < n; j++ {
			ws, _, err := websocket.Dial(context.Background(), "ws://p1.example.com/realtime/v1/websocket?apikey=k&vsn=2.0.0", &websocket.DialOptions{HTTPClient: hc})
			if err != nil {
				b.Fatal(err)
			}
			conns = append(conns, ws)
		}
		for {
			hub.mu.RLock()
			c := len(hub.conns)
			hub.mu.RUnlock()
			if c >= n {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		runtime.GC()
		runtime.ReadMemStats(&m1)
		b.ReportMetric(float64(m1.HeapAlloc-m0.HeapAlloc)/n, "B/conn")
		for _, ws := range conns {
			_ = ws.CloseNow()
		}
		srv.Close()
	}
}

func TestLearnRenewKeepsSmallestPositive(t *testing.T) {
	h := &Hub{}
	for _, ms := range []int64{0, -5, 10000, 0, 20000, 4000} {
		h.learnRenew(ms)
	}
	if got := h.renew.Load(); got != 4000 {
		t.Fatalf("renew = %d, want 4000", got)
	}
	if got := (&Hub{}).renewEvery(7 * time.Second); got != 7*time.Second {
		t.Fatalf("unlearned hub must use the fallback, got %v", got)
	}
	h2 := &Hub{}
	h2.learnRenew(0)
	if h2.renew.Load() != 0 {
		t.Fatal("non-positive ms must not be learned")
	}
}
