package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

func TestHeartbeatEchoesRef(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	c.heartbeat("5")
	if n := len(e.up.kind("frame")); n != 0 {
		t.Errorf("heartbeat must not reach upstream, got %d frames", n)
	}
	v1 := e.dialQ("p1.example.com", "apikey=k")
	v1.send(`{"topic":"phoenix","event":"heartbeat","payload":{},"ref":"7"}`)
	if got := v1.recv(); got != `{"join_ref":null,"ref":"7","topic":"phoenix","event":"phx_reply","payload":{"status":"ok","response":{}}}` {
		t.Errorf("v1 reply: %s", got)
	}
}

func TestRegressionHeartbeatRefEchoed(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	for _, ref := range []string{"1", "42", "abcé", strings.Repeat("9", 100)} {
		c.heartbeat(ref)
	}
	c.send(`[null,null,"phoenix","heartbeat",{}]`)
	if got := c.recv(); got != `[null,null,"phoenix","phx_reply",{"status":"ok","response":{}}]` {
		t.Errorf("null ref: %s", got)
	}
}

func TestUnmatchedTopicReply(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	c.send(`["1","9","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{}}]`)
	if got := c.recv(); got != `["1","9","realtime:room","phx_reply",{"status":"error","response":{"reason":"unmatched topic"}}]` {
		t.Errorf("got %s", got)
	}
	c.send(`["1",null,"realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{}}]`)
	c.heartbeat("2")
	if n := len(e.up.kind("frame")); n != 0 {
		t.Errorf("unmatched broadcasts must not reach upstream, got %d", n)
	}
}

func TestPipelinedJoinThenBroadcastIsForwarded(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Write: true}))
	c := e.dial("p1.example.com")
	c.send(`["1","1","realtime:room","phx_join",{}]`)
	c.send(`["1","2","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{}}]`)
	if got := c.recv(); !strings.Contains(got, `"phx_reply"`) || strings.Contains(got, "unmatched") {
		t.Fatalf("got %s", got)
	}
	eventually(t, "broadcast forwarded", func() bool { return len(e.up.kind("frame")) == 2 })
}

type gate struct {
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{release: make(chan struct{}), started: make(chan struct{}, 1)} }

func (g *gate) handler(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	if ev.Kind != "frame" {
		return realtime.Result{V: 1}, nil
	}
	g.once.Do(func() { g.started <- struct{}{} })
	select {
	case <-g.release:
	case <-ctx.Done():
	}
	return realtime.Result{V: 1}, nil
}

func frameN(i int) string {
	return fmt.Sprintf(`["1","%d","realtime:room","access_token",{"access_token":"t"}]`, i)
}

// fillBacklog parks one frame in flight and queues exactly 2000 behind it.
func fillBacklog(t *testing.T) (*env, *tc, *gate) {
	e := newEnv(t)
	g := newGate()
	e.up.setHandler(g.handler)
	c := e.dial("p1.example.com")
	c.send(frameN(0))
	<-g.started
	for i := 1; i <= queueCap; i++ {
		c.send(frameN(i))
	}
	c.heartbeat("hb")
	return e, c, g
}

func TestQueueOverflowRepliesError(t *testing.T) {
	_, c, _ := fillBacklog(t)
	c.send(frameN(queueCap + 1))
	if got := c.recv(); got != `["1",null,"realtime:room","system",{"extension":"system","status":"error","message":"Too many broadcasts queued on this socket","channel":"room"}]` {
		t.Errorf("system: %s", got)
	}
	if got := c.recv(); got != `["1",null,"realtime:room","phx_close",{}]` {
		t.Errorf("close: %s", got)
	}
}

func TestSocketBacklogShutdown(t *testing.T) {
	e, c, _ := fillBacklog(t)
	c.send(frameN(queueCap + 1))
	c.expectClose(websocket.StatusPolicyViolation, "Too many broadcasts queued")
	ds := e.up.waitKind(t, "disconnect", 1)
	if ds[0].Reason != "limit" {
		t.Errorf("reason %q", ds[0].Reason)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="queue_full"}`) {
		t.Error("queue_full not counted")
	}
}

func TestHeartbeatTimeoutCloses(t *testing.T) {
	e := newEnv(t, withClock())
	c := e.dial("p1.example.com")
	eventually(t, "watchdog armed", func() bool { return e.clk.registered() >= 1 })

	e.clk.Advance(59 * time.Second)
	c.heartbeat("1")
	n := e.clk.registered()
	e.clk.Advance(59 * time.Second) // timer due, heartbeat reset the deadline
	eventually(t, "watchdog re-armed", func() bool { return e.clk.registered() > n })
	c.heartbeat("2")
	e.clk.Advance(61 * time.Second)
	c.expectClose(websocket.StatusNormalClosure, "heartbeat timeout")
	if r := e.up.waitKind(t, "disconnect", 1)[0].Reason; r != "heartbeat_timeout" {
		t.Errorf("reason %q", r)
	}
}

func TestIdleNoChannelsCloses(t *testing.T) {
	t.Run("closes after ten minutes", func(t *testing.T) {
		e := newEnv(t, withClock())
		c := e.dial("p1.example.com")
		eventually(t, "armed", func() bool { return e.clk.registered() >= 1 })
		for i := 0; i < 11; i++ {
			n := e.clk.registered()
			e.clk.Advance(50 * time.Second)
			if i > 0 {
				eventually(t, "re-armed", func() bool { return e.clk.registered() > n })
			}
			c.heartbeat(fmt.Sprint(i))
		}
		e.clk.Advance(50 * time.Second)
		c.expectClose(websocket.StatusGoingAway, "No channels joined")
		if r := e.up.waitKind(t, "disconnect", 1)[0].Reason; r != "idle" {
			t.Errorf("reason %q", r)
		}
	})
	t.Run("joined channel keeps it open", func(t *testing.T) {
		e := newEnv(t, withClock())
		e.up.setHandler(joinHandler(realtime.Grant{}))
		c := e.dial("p1.example.com")
		c.join("realtime:room", "1")
		for i := 0; i < 25; i++ {
			e.clk.Advance(30 * time.Second)
			c.heartbeat(fmt.Sprint(i))
		}
	})
}

func TestForwardFIFOPerConn(t *testing.T) {
	e := newEnv(t)
	var inflight, maxInflight atomic.Int32
	var mu sync.Mutex
	var order []string
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind != "frame" {
			return realtime.Result{V: 1}, nil
		}
		n := inflight.Add(1)
		if n > maxInflight.Load() {
			maxInflight.Store(n)
		}
		time.Sleep(time.Duration(ev.Frame.Topic[len(ev.Frame.Topic)-1]%3) * 100 * time.Microsecond)
		mu.Lock()
		order = append(order, *ev.Frame.Ref)
		mu.Unlock()
		inflight.Add(-1)
		return realtime.Result{V: 1}, nil
	})
	c := e.dial("p1.example.com")
	const n = 60
	for i := 0; i < n; i++ {
		c.send(fmt.Sprintf(`["1","%d","realtime:r%d","access_token",{}]`, i, i))
	}
	eventually(t, "all forwarded", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == n })
	for i, ref := range order {
		if ref != fmt.Sprint(i) {
			t.Fatalf("order[%d]=%s", i, ref)
		}
	}
	if maxInflight.Load() != 1 {
		t.Errorf("max in flight %d", maxInflight.Load())
	}
}

const unableReply = `["1","3","realtime:room","phx_reply",{"status":"error","response":{"reason":"UnableToConnectToProject: Realtime was unable to connect to the project database"}}]`

func TestUpstreamDownRepliesUnableToConnect(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" {
			return realtime.Result{}, errors.New("boom")
		}
		return realtime.Result{V: 1}, nil
	})
	c := e.dial("p1.example.com")
	c.send(`["1","3","realtime:room","phx_join",{}]`)
	if got := c.recv(); got != unableReply {
		t.Errorf("got %s", got)
	}
	c.send(`["1",null,"realtime:room","access_token",{}]`)
	c.heartbeat("x")

	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		return realtime.Result{V: 2}, nil
	})
	c.send(`["1","3","realtime:room","phx_join",{}]`)
	if got := c.recv(); got != unableReply {
		t.Errorf("contract mismatch: %s", got)
	}
}

func TestUpstreamTimeoutRepliesError(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.ForwardTimeout = 30 * time.Millisecond })
	e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" {
			<-ctx.Done()
			return realtime.Result{}, ctx.Err()
		}
		return realtime.Result{V: 1}, nil
	})
	c := e.dial("p1.example.com")
	c.send(`["1","3","realtime:room","phx_join",{}]`)
	if got := c.recv(); got != unableReply {
		t.Errorf("got %s", got)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_forward_duration_seconds_count{result="timeout"} 1`) {
		t.Errorf("timeout not observed:\n%s", e.prom())
	}
}

func TestConnectRejectMapsStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		msg    string
		want   int
	}{{401, "API key is missing", 401}, {429, "Too many connected users", 429}, {503, "Error connecting to Realtime", 503}, {200, "weird", 503}, {0, "", 503}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			e := newEnv(t)
			e.up.setHandler(func(context.Context, realtime.Event) (realtime.Result, error) {
				return realtime.Result{V: 1, Reject: &realtime.Reject{Status: tc.status, Error: tc.msg}}, nil
			})
			_, resp, err := e.client("p1.example.com", "apikey=k&vsn=2.0.0")
			if err == nil || resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("err=%v resp=%v", err, resp)
			}
			body, _ := io.ReadAll(resp.Body)
			var got map[string]string
			if json.Unmarshal(body, &got) != nil || got["error"] == "" {
				t.Errorf("body %q", body)
			}
			if tc.want == tc.status && got["error"] != tc.msg {
				t.Errorf("body %q", body)
			}
			if resp.Header.Get("Content-Type") != "application/json" {
				t.Errorf("content-type %q", resp.Header.Get("Content-Type"))
			}
		})
	}
	t.Run("upstream error", func(t *testing.T) {
		e := newEnv(t)
		e.up.setHandler(func(context.Context, realtime.Event) (realtime.Result, error) {
			return realtime.Result{}, errors.New("down")
		})
		_, resp, err := e.client("p1.example.com", "apikey=k")
		if err == nil || resp.StatusCode != 503 {
			t.Fatal(err, resp)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != `{"error":"Error connecting to Realtime"}`+"\n" && string(body) != `{"error":"Error connecting to Realtime"}` {
			t.Errorf("body %q", body)
		}
	})
}

func TestConnectForwardsIdentityBeforeUpgrade(t *testing.T) {
	e := newEnv(t)
	e.dial("P1.Example.com")
	ev := e.up.waitKind(t, "connect", 1)[0]
	if ev.V != 1 || ev.Host != "p1.example.com" || ev.APIKey != "k" || ev.Vsn != "2.0.0" || ev.Gateway.ID != "gw-1" || len(ev.Conn) != 22 || ev.Frame != nil {
		t.Errorf("%+v", ev)
	}
}

func TestConnectBadVsn400(t *testing.T) {
	e := newEnv(t)
	for _, q := range []string{"apikey=k&vsn=3.0.0", "apikey=k&vsn=2", "apikey=k&vsn=%00"} {
		_, resp, err := e.client("p1.example.com", q)
		if err == nil || resp.StatusCode != 400 {
			t.Fatalf("%s: %v %v", q, err, resp)
		}
		body, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(body), `{"error":"Unsupported serializer version"}`) {
			t.Errorf("body %q", body)
		}
	}
	if e.up.count() != 0 {
		t.Error("upstream must not be called")
	}
	e.dialQ("p1.example.com", "apikey=k&vsn=1.0.0")
	e.dialQ("p1.example.com", "apikey=k&vsn=")
}

func TestUnknownHost400(t *testing.T) {
	e := newEnv(t)
	for _, h := range []string{"evil.com", "example.com", "127.0.0.1", "[::1]", "xn--.example.com", "-bad.example.com"} {
		_, resp, err := e.client(h, "apikey=k&vsn=2.0.0")
		if err == nil || resp == nil || resp.StatusCode != 400 {
			t.Fatalf("%s: %v %v", h, err, resp)
		}
	}
	if e.up.count() != 0 {
		t.Errorf("upstream called %d times", e.up.count())
	}
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="unknown_host"} 6`) {
		t.Errorf("unknown_host not counted:\n%s", e.prom())
	}
}

func TestGrantExpiryTimerSendsSystemAndClose(t *testing.T) {
	e := newEnv(t, withClock())
	e.up.setHandler(joinHandler(realtime.Grant{Exp: e.clk.Now().Unix() + 30, Write: true}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	conn := e.onlyConn("p1.example.com")
	if _, ok := conn.Grant("realtime:room"); !ok {
		t.Fatal("grant missing")
	}
	e.clk.Advance(29 * time.Second)
	c.heartbeat("a")
	e.clk.Advance(2 * time.Second)
	conn.nudge()
	if got := c.recv(); got != `["1",null,"realtime:room","system",{"extension":"system","status":"error","message":"Token has expired 0 seconds ago","channel":"room"}]` {
		t.Errorf("system: %s", got)
	}
	if got := c.recv(); got != `["1",null,"realtime:room","phx_close",{}]` {
		t.Errorf("close: %s", got)
	}
	frames := e.up.kind("frame")
	eventually(t, "leave forwarded", func() bool {
		frames = e.up.kind("frame")
		return len(frames) == 2
	})
	if f := frames[1].Frame; f.Event != "phx_leave" || f.Topic != "realtime:room" || deref(f.JoinRef) != "1" || f.Ref != nil {
		t.Errorf("leave frame %+v", f)
	}
	if _, ok := conn.Grant("realtime:room"); ok {
		t.Error("grant must be gone")
	}
	if len(e.hub.HostChannels("p1.example.com")) != 0 {
		t.Error("HostChannels not empty")
	}
}

func TestGrantWithoutExpiryNeverTimesOut(t *testing.T) {
	e := newEnv(t, withClock())
	e.up.setHandler(joinHandler(realtime.Grant{Exp: 0}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	for i := 0; i < 5; i++ {
		e.clk.Advance(30 * time.Second)
		c.heartbeat(fmt.Sprint(i))
	}
	if len(e.hub.HostChannels("p1.example.com")) != 1 {
		t.Error("grant lost")
	}
}

func TestEventsResponseForeignConnDropped(t *testing.T) {
	e := newEnv(t)
	a := e.dial("a.example.com")
	b := e.dial("b.example.com")
	bID := e.onlyConn("b.example.com").id
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind != "frame" {
			return realtime.Result{V: 1}, nil
		}
		return realtime.Result{V: 1,
			Channels: []realtime.ChannelOp{{Op: "set", Conn: bID, Topic: "realtime:room", JoinRef: "1", Grant: &realtime.Grant{}}},
			Messages: []realtime.Outbound{
				{Event: "system", Data: json.RawMessage(`{"leak":true}`), To: []realtime.Recipient{{Conn: bID, Topic: "realtime:room", JoinRef: "1"}}},
				{Event: "system", Data: json.RawMessage(`{"own":true}`), To: []realtime.Recipient{{Conn: ev.Conn, Topic: "realtime:room", JoinRef: "1"}}},
			}}, nil
	})
	a.send(`["1","2","realtime:room","access_token",{}]`)
	if got := a.recv(); !strings.Contains(got, `"own":true`) {
		t.Errorf("a got %s", got)
	}
	b.heartbeat("1")
	if n := len(e.hub.HostChannels("b.example.com")); n != 0 {
		t.Errorf("foreign grant applied: %d", n)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="foreign_conn"} 2`) {
		t.Errorf("foreign_conn count:\n%s", e.prom())
	}
}

func TestFanoutOpScopedToHost(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Private: true, Fanout: "local"}))
	a := e.dial("a.example.com")
	b := e.dial("b.example.com")
	a.join("realtime:room", "1")
	b.join("realtime:room", "1")
	ca, cb := e.onlyConn("a.example.com"), e.onlyConn("b.example.com")
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		return realtime.Result{V: 1, Channels: []realtime.ChannelOp{
			{Op: "fanout", Topic: "realtime:room", Private: true, Fanout: "serve"},
			{Op: "fanout", Topic: "realtime:room", Private: false, Fanout: "serve"},
		}}, nil
	})
	a.send(`["1","2","realtime:room","access_token",{}]`)
	eventually(t, "fanout applied", func() bool { g, _ := ca.Grant("realtime:room"); return g.Fanout == "serve" })
	if g, _ := cb.Grant("realtime:room"); g.Fanout != "local" {
		t.Errorf("other host changed: %q", g.Fanout)
	}
}

func TestStaleDelDoesNotRemoveNewerJoin(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "2")
	conn := e.onlyConn("p1.example.com")
	_, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Channels: []realtime.ChannelOp{{Op: "del", Conn: conn.id, Topic: "realtime:room", JoinRef: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := conn.Grant("realtime:room"); !ok {
		t.Error("stale del removed the new grant")
	}
	_, _ = e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Channels: []realtime.ChannelOp{{Op: "del", Conn: conn.id, Topic: "realtime:room", JoinRef: "2"}}})
	if _, ok := conn.Grant("realtime:room"); ok {
		t.Error("matching del must remove")
	}
}

func TestSendUnknownConnsReported(t *testing.T) {
	e := newEnv(t)
	c := e.dial("p1.example.com")
	id := e.onlyConn("p1.example.com").id
	msg := realtime.Outbound{Event: "system", Data: json.RawMessage(`{"hi":1}`), To: []realtime.Recipient{
		{Conn: "nope", Topic: "realtime:r", JoinRef: "1"}, {Conn: id, Topic: "realtime:r", JoinRef: "1"}, {Conn: "nope", Topic: "realtime:r2", JoinRef: "1"}, {Conn: "", Topic: "t"}}}
	resp, err := e.hub.Send(context.Background(), "ignored", realtime.Batch{V: 1, Host: "P1.example.com:443", Messages: []realtime.Outbound{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.V != 1 || len(resp.Unknown) != 2 || resp.Unknown[0] != "nope" || resp.Unknown[1] != "" {
		t.Errorf("unknown %v", resp.Unknown)
	}
	if got := c.recv(); got != `["1",null,"realtime:r","system",{"hi":1}]` {
		t.Errorf("got %s", got)
	}
	for _, b := range []realtime.Batch{{V: 2, Host: "p1.example.com"}, {V: 1, Host: ""}, {V: 1, Host: "1.2.3.4"}} {
		if _, err := e.hub.Send(context.Background(), "", b); err == nil {
			t.Errorf("batch %+v must error", b)
		}
	}
	if _, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com"}); err != nil {
		t.Errorf("empty batch: %v", err)
	}
}

func TestSendCrossHostUnknown(t *testing.T) {
	e := newEnv(t)
	b := e.dial("b.example.com")
	id := e.onlyConn("b.example.com").id
	resp, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "a.example.com",
		Messages: []realtime.Outbound{{Event: "system", Data: json.RawMessage(`{}`), To: []realtime.Recipient{{Conn: id, Topic: "t", JoinRef: "1"}}}},
		Channels: []realtime.ChannelOp{{Op: "set", Conn: id, Topic: "t", JoinRef: "1", Grant: &realtime.Grant{}}, {Op: "fanout", Topic: "t", Fanout: "serve"}}})
	if err != nil || len(resp.Unknown) != 0 {
		t.Fatalf("a foreign conn is not missing: %v %v", resp, err)
	}
	b.heartbeat("1")
	if len(e.hub.HostChannels("b.example.com")) != 0 {
		t.Error("cross-host grant applied")
	}
}

func TestSendDeliversPostgresChangesAndBinary(t *testing.T) {
	e := newEnv(t)
	v2 := e.dial("p1.example.com")
	v1 := e.dialQ("p1.example.com", "apikey=k&vsn=1.0.0")
	ids := map[string]*Conn{}
	eventually(t, "both conns", func() bool {
		e.hub.mu.RLock()
		defer e.hub.mu.RUnlock()
		hs := e.hub.hosts["p1.example.com"]
		if hs == nil || len(hs.conns) != 2 {
			return false
		}
		for id, c := range hs.conns {
			ids[id] = c
		}
		return true
	})
	var id1, id2 string
	for id, c := range ids {
		if c.vsn == "1.0.0" {
			id1 = id
		} else {
			id2 = id
		}
	}
	bin := []byte{9, 8, 7}
	_, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Messages: []realtime.Outbound{
		{Event: "postgres_changes", Data: json.RawMessage(`{"x":1}`), To: []realtime.Recipient{{Conn: id1, Topic: "realtime:r", JoinRef: "1", IDs: []int{5}}, {Conn: id2, Topic: "realtime:r", JoinRef: "1", IDs: []int{6}}}},
		{Event: "broadcast", Data: json.RawMessage(`{"event":"blob"}`), BinaryB64: base64.StdEncoding.EncodeToString(bin), To: []realtime.Recipient{{Conn: id1, Topic: "realtime:r", JoinRef: "1"}, {Conn: id2, Topic: "realtime:r", JoinRef: "1"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := v2.recv(); got != `["1",null,"realtime:r","postgres_changes",{"ids":[6],"data":{"x":1}}]` {
		t.Errorf("v2 pg: %s", got)
	}
	if b := v2.recvBin(); b[0] != 4 || string(b[len(b)-3:]) != string(bin) {
		t.Errorf("v2 binary %v", b)
	}
	if got := v1.recv(); got != `{"join_ref":"1","ref":null,"topic":"realtime:r","event":"postgres_changes","payload":{"ids":[5],"data":{"x":1}}}` {
		t.Errorf("v1 pg: %s", got)
	}
	v1.heartbeat2(t)
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="binary_on_v1"} 1`) {
		t.Errorf("binary_on_v1 not counted:\n%s", e.prom())
	}
}

func (c *tc) heartbeat2(t *testing.T) {
	t.Helper()
	c.send(`{"topic":"phoenix","event":"heartbeat","payload":{},"ref":"z"}`)
	if got := c.recv(); !strings.Contains(got, `"ref":"z"`) {
		t.Fatalf("expected heartbeat reply (binary must be skipped), got %s", got)
	}
}

func TestMaxConnectionsPerHost429(t *testing.T) {
	t.Run("gateway cap", func(t *testing.T) {
		e := newEnv(t, func(c *Config, _ *env) { c.MaxConnsPerHost = 1 })
		first := e.dial("a.example.com")
		_, resp, err := e.client("a.example.com", "apikey=k&vsn=2.0.0")
		if err == nil || resp.StatusCode != 429 {
			t.Fatalf("%v %v", err, resp)
		}
		if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), `{"error":"Too many connected users"}`) {
			t.Errorf("body %q", body)
		}
		e.dial("b.example.com")
		_ = first.ws.Close(websocket.StatusNormalClosure, "")
		eventually(t, "slot freed", func() bool {
			c, _, err := e.client("a.example.com", "apikey=k&vsn=2.0.0")
			return err == nil && c != nil
		})
	})
	t.Run("limit from connect reply", func(t *testing.T) {
		e := newEnv(t)
		e.up.setHandler(func(context.Context, realtime.Event) (realtime.Result, error) {
			return realtime.Result{V: 1, Limits: &realtime.Limits{MaxConnections: 1}}, nil
		})
		e.dial("a.example.com")
		_, resp, err := e.client("a.example.com", "apikey=k&vsn=2.0.0")
		if err == nil || resp.StatusCode != 429 {
			t.Fatalf("%v %v", err, resp)
		}
		e.dial("b.example.com")
	})
}

func TestGatewayProcessCap503(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.MaxConns = 1 })
	e.dial("a.example.com")
	before := e.up.count()
	_, resp, err := e.client("b.example.com", "apikey=k&vsn=2.0.0")
	if err == nil || resp.StatusCode != 503 {
		t.Fatalf("%v %v", err, resp)
	}
	if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), `{"error":"Gateway at capacity"}`) {
		t.Errorf("body %q", body)
	}
	if e.up.count() != before {
		t.Error("rejected conn must not reach upstream")
	}
}

func TestSocketBucketDelaysNotDrops(t *testing.T) {
	e := newEnv(t, withClock())
	var slept atomic.Int64
	e.hub.sleep = func(ctx context.Context, d time.Duration) error {
		slept.Add(int64(d))
		e.clk.Advance(d)
		return nil
	}
	e.up.setHandler(joinHandler(realtime.Grant{Write: true}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	const n = 1100
	for i := 0; i < n; i++ {
		c.send(fmt.Sprintf(`["1","b%d","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{"i":%d}}]`, i, i))
	}
	eventually(t, "all delivered", func() bool { return len(e.up.kind("frame")) == n+1 })
	frames := e.up.kind("frame")
	for i := 0; i < n; i++ {
		if got := deref(frames[i+1].Frame.Ref); got != fmt.Sprintf("b%d", i) {
			t.Fatalf("frame %d ref %s", i, got)
		}
	}
	// 100 broadcasts past the burst at 100/s is about one second of delay
	if d := time.Duration(slept.Load()); d < 900*time.Millisecond || d > 1100*time.Millisecond {
		t.Errorf("slept %v", d)
	}
}

func TestMalformedThreeTimesCloses1003(t *testing.T) {
	t.Run("three in a row", func(t *testing.T) {
		e := newEnv(t)
		c := e.dial("p1.example.com")
		c.send(`["1","2","t","e"]`)
		if got := c.recv(); got != `["1","2","t","phx_reply",{"status":"error","response":{"reason":"malformed message"}}]` {
			t.Errorf("reply %s", got)
		}
		c.send(`not json at all`)
		c.sendBin([]byte{3, 1})
		c.expectClose(websocket.StatusUnsupportedData, "")
		if r := e.up.waitKind(t, "disconnect", 1)[0].Reason; r != "error" {
			t.Errorf("reason %q", r)
		}
		if e.up.count() != 2 {
			t.Errorf("malformed frames must not reach upstream: %d events", e.up.count())
		}
	})
	t.Run("spread over more than ten seconds survives", func(t *testing.T) {
		e := newEnv(t, withClock())
		c := e.dial("p1.example.com")
		for i := 0; i < 5; i++ {
			c.send(`garbage`)
			c.heartbeat(fmt.Sprint(i))
			e.clk.Advance(6 * time.Second)
		}
	})
	t.Run("binary on v1 is malformed", func(t *testing.T) {
		e := newEnv(t)
		c := e.dialQ("p1.example.com", "apikey=k&vsn=1.0.0")
		c.sendBin([]byte{3})
		c.heartbeat2(t)
		if !strings.Contains(e.prom(), `reason="malformed"} 1`) {
			t.Error("not counted")
		}
	})
}

func TestFrameTooLargeCloses1009(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(func(context.Context, realtime.Event) (realtime.Result, error) {
		return realtime.Result{V: 1, Limits: &realtime.Limits{MaxPayload: 1000}}, nil
	})
	c := e.dial("p1.example.com")
	pad := strings.Repeat("a", 1000+64*1024)
	c.send(`["1","1","realtime:r","broadcast",{"p":"` + pad + `"}]`)
	c.expectClose(websocket.StatusMessageTooBig, "")
}

func TestBroadcastPayloadTooLarge(t *testing.T) {
	for _, ack := range []bool{true, false} {
		t.Run(fmt.Sprint("ack=", ack), func(t *testing.T) {
			e := newEnv(t)
			e.up.setHandler(joinHandler(realtime.Grant{Write: true, Ack: ack, Limits: realtime.Limits{MaxPayload: 100}}))
			c := e.dial("p1.example.com")
			c.join("realtime:room", "1")
			c.send(`["1","2","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{"p":"` + strings.Repeat("x", 200) + `"}}]`)
			if ack {
				if got := c.recv(); got != `["1","2","realtime:room","phx_reply",{"status":"error","response":{"error":"payload_size_exceeded"}}]` {
					t.Errorf("got %s", got)
				}
			}
			c.heartbeat("h")
			if n := len(e.up.kind("frame")); n != 1 {
				t.Errorf("oversized broadcast reached upstream (%d frames)", n)
			}
		})
	}
}

func TestBinaryClientBroadcastForwarded(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Write: true}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	push := func(enc byte, payload string) []byte {
		hdr := []byte{3, 1, 1, byte(len("realtime:room")), byte(len("blob")), byte(len(`{"persist":true}`)), enc}
		out := append(hdr, "1"+"2"+"realtime:room"+"blob"+`{"persist":true}`...)
		return append(out, payload...)
	}
	c.sendBin(push(0, "\x00\x01\x02"))
	c.sendBin(push(1, `{"x":1}`))
	eventually(t, "forwarded", func() bool { return len(e.up.kind("frame")) == 3 })
	fr := e.up.kind("frame")
	b := fr[1].Frame
	if !b.Binary || b.PayloadB64 != base64.StdEncoding.EncodeToString([]byte{0, 1, 2}) || b.Event != "broadcast" || deref(b.Ref) != "2" || deref(b.JoinRef) != "1" {
		t.Errorf("binary frame %+v", b)
	}
	var p map[string]json.RawMessage
	if json.Unmarshal(b.Payload, &p) != nil || string(p["event"]) != `"blob"` || string(p["type"]) != `"broadcast"` || string(p["meta"]) != `{"persist":true}` {
		t.Errorf("binary payload %s", b.Payload)
	}
	j := fr[2].Frame
	if j.Binary || j.PayloadB64 != "" || !strings.Contains(string(j.Payload), `"payload":{"x":1}`) {
		t.Errorf("json frame %+v %s", j, j.Payload)
	}
}

func TestBroadcastFilter(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Write: true}))
	var seen atomic.Int32
	e.hub.SetBroadcastFilter(func(c *Conn, m phx.Msg) bool {
		seen.Add(1)
		return strings.Contains(string(m.Payload), `"handle"`)
	})
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	c.send(`["1","2","realtime:room","broadcast",{"handle":true}]`)
	c.send(`["1","3","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{}}]`)
	eventually(t, "unhandled forwarded", func() bool { return len(e.up.kind("frame")) == 2 })
	if seen.Load() != 2 {
		t.Errorf("filter saw %d", seen.Load())
	}
	if f := e.up.kind("frame")[1].Frame; deref(f.Ref) != "3" {
		t.Errorf("handled frame was forwarded: %+v", f)
	}
	e.hub.SetBroadcastFilter(nil)
	c.send(`["1","4","realtime:room","broadcast",{"handle":true}]`)
	eventually(t, "nil filter forwards", func() bool { return len(e.up.kind("frame")) == 3 })
}

func TestDisconnectForwardedAndStateCleaned(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Private: true}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	if hs := e.hub.Hosts(); len(hs) != 1 || hs[0] != "p1.example.com" {
		t.Errorf("hosts %v", hs)
	}
	conn := e.onlyConn("p1.example.com")
	if ch := e.hub.HostChannels("p1.example.com"); len(ch) != 1 || ch[0] != [3]string{conn.id, "realtime:room", "1"} {
		t.Errorf("channels %v", ch)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_channels{type="private"} 1`) {
		t.Error("channel gauge")
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "bye")
	d := e.up.waitKind(t, "disconnect", 1)[0]
	if d.Reason != "client_close" || d.Conn != conn.id || d.Host != "p1.example.com" {
		t.Errorf("%+v", d)
	}
	eventually(t, "cleaned", func() bool { return len(e.hub.Hosts()) == 0 })
	p := e.prom()
	if !strings.Contains(p, "instancez_realtime_connections 0") || !strings.Contains(p, `instancez_realtime_channels{type="private"} 0`) {
		t.Errorf("gauges not reset:\n%s", p)
	}
	if e.hub.HostChannels("unknown.example.com") != nil && len(e.hub.HostChannels("unknown.example.com")) != 0 {
		t.Error("unknown host must be empty")
	}
}

type recHandler struct {
	mu   sync.Mutex
	attr []map[string]string
}

func (h *recHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.String(); return true })
	h.attr = append(h.attr, m)
	return nil
}
func (h *recHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &withAttrs{h, as}
}
func (h *recHandler) WithGroup(string) slog.Handler { return h }

type withAttrs struct {
	*recHandler
	as []slog.Attr
}

func (w *withAttrs) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(w.as...)
	return w.recHandler.Handle(ctx, r)
}
func (w *withAttrs) WithAttrs(as []slog.Attr) slog.Handler {
	return &withAttrs{w.recHandler, append(append([]slog.Attr{}, w.as...), as...)}
}

func TestGatewayLogsCarryHost(t *testing.T) {
	rec := &recHandler{}
	e := newEnv(t, func(c *Config, _ *env) { c.Logger = slog.New(rec) })
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" {
			return realtime.Result{}, errors.New("boom")
		}
		return realtime.Result{V: 1}, nil
	})
	c := e.dial("p1.example.com")
	c.send(`["1","3","realtime:room","phx_join",{}]`)
	c.recv()
	c.send(`garbage`)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e.up.waitKind(t, "disconnect", 1)
	_, _, _ = e.client("evil.com", "apikey=k")
	eventually(t, "logs", func() bool { rec.mu.Lock(); defer rec.mu.Unlock(); return len(rec.attr) >= 3 })
	rec.mu.Lock()
	defer rec.mu.Unlock()
	hosts := map[string]bool{}
	for _, a := range rec.attr {
		if a["host"] == "" {
			t.Errorf("log line without host: %v", a)
		}
		hosts[a["host"]] = true
		for k, v := range a {
			if strings.Contains(v, `"phx_join"`) || strings.Contains(strings.ToLower(k), "token") || strings.Contains(strings.ToLower(k), "apikey") {
				t.Errorf("log leaks frame data: %v", a)
			}
		}
	}
	if !hosts["p1.example.com"] || !hosts["evil.com"] {
		t.Errorf("hosts %v", hosts)
	}
}

func TestSendRacesWithConnChurn(t *testing.T) {
	e := newEnv(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Messages: []realtime.Outbound{
					{Event: "system", Data: json.RawMessage(`{}`), To: []realtime.Recipient{{Conn: "x", Topic: "t", JoinRef: "1"}}}}})
				e.hub.HostChannels("p1.example.com")
				e.hub.Hosts()
			}
		}()
	}
	for i := 0; i < 20; i++ {
		c := e.dial("p1.example.com")
		c.heartbeat("1")
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
	}
	close(stop)
	wg.Wait()
	e.up.waitKind(t, "disconnect", 20)
}

func countMsgs(rec *recHandler, msg string) int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	n := 0
	for _, a := range rec.attr {
		if a["msg"] == msg {
			n++
		}
	}
	return n
}

func TestSlowConsumerClosedOnce(t *testing.T) {
	rec := &recHandler{}
	e := newEnv(t, func(c *Config, _ *env) { c.Logger = slog.New(rec) })
	e.dial("p1.example.com")
	id := e.onlyConn("p1.example.com").id
	data := json.RawMessage(`{"event":"big","payload":{"p":"` + strings.Repeat("x", 256*1024) + `"}}`)
	to := make([]realtime.Recipient, 3000)
	for i := range to {
		to[i] = realtime.Recipient{Conn: id, Topic: "realtime:r", JoinRef: "1"}
	}
	before := runtime.NumGoroutine()
	if _, err := e.hub.Send(context.Background(), "", realtime.Batch{V: 1, Host: "p1.example.com", Messages: []realtime.Outbound{{Event: "broadcast", Data: data, To: to}}}); err != nil {
		t.Fatal(err)
	}
	if n := countMsgs(rec, "slow consumer, closing"); n != 1 {
		t.Errorf("%d slow consumer warnings", n)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="queue_full"} 1`+"\n") {
		t.Errorf("queue_full must be counted once:\n%s", e.prom())
	}
	if d := runtime.NumGoroutine() - before; d > 20 {
		t.Errorf("goroutine delta %d", d)
	}
}

func TestNoForwardAfterOverflow(t *testing.T) {
	e, c, g := fillBacklog(t)
	c.send(frameN(queueCap + 1))
	eventually(t, "closing", func() bool { return e.onlyConn("p1.example.com").closing.Load() })
	go func() {
		for {
			if _, _, err := c.ws.Read(c.ctx); err != nil {
				return
			}
		}
	}()
	for i := 0; i < 5; i++ {
		_ = c.ws.Write(c.ctx, websocket.MessageText, []byte(frameN(i)))
		_ = c.ws.Write(c.ctx, websocket.MessageText, []byte(`[null,"h","phoenix","heartbeat",{}]`))
	}
	close(g.release)
	e.up.waitKind(t, "disconnect", 1)
	if n := len(e.up.kind("frame")); n != 1 {
		t.Errorf("%d frames forwarded, want only the in-flight one", n)
	}
}

func TestSlotReleasedBeforeDisconnectForward(t *testing.T) {
	e := newEnv(t, func(c *Config, _ *env) { c.MaxConnsPerHost = 1 })
	block := make(chan struct{})
	e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "disconnect" {
			select {
			case <-block:
			case <-ctx.Done():
			}
		}
		return realtime.Result{V: 1}, nil
	})
	t.Cleanup(func() { close(block) })
	c := e.dial("p1.example.com")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e.up.waitKind(t, "disconnect", 1)
	eventually(t, "slot free while disconnect forward is stuck", func() bool {
		n, _, err := e.client("p1.example.com", "apikey=k&vsn=2.0.0")
		return err == nil && n != nil
	})
}

func TestRegressionDisconnectResultDeliveredToPeers(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	recips := map[string]realtime.Recipient{}
	join := joinHandler(realtime.Grant{})
	e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" && ev.Frame.Event == "phx_join" {
			mu.Lock()
			recips[deref(ev.Frame.JoinRef)] = realtime.Recipient{Conn: ev.Conn, Topic: ev.Frame.Topic, JoinRef: deref(ev.Frame.JoinRef)}
			mu.Unlock()
		}
		if ev.Kind == "disconnect" && ev.Conn == recips["1"].Conn {
			mu.Lock()
			defer mu.Unlock()
			to := []realtime.Recipient{recips["2"], recips["1"], recips["3"]}
			return realtime.Result{V: 1, Messages: []realtime.Outbound{{Event: "presence_diff", Data: json.RawMessage(`{"joins":{},"leaves":{"a":{"metas":[]}}}`), To: to}}}, nil
		}
		return join(ctx, ev)
	})
	leaver := e.dial("p1.example.com")
	leaver.join("realtime:room", "1")
	stayer := e.dial("p1.example.com")
	stayer.join("realtime:room", "2")
	foreign := e.dial("p2.example.com")
	foreign.join("realtime:room", "3")
	_ = leaver.ws.Close(websocket.StatusNormalClosure, "bye")
	if got := stayer.recv(); got != `["2",null,"realtime:room","presence_diff",{"joins":{},"leaves":{"a":{"metas":[]}}}]` {
		t.Errorf("peer frame: %s", got)
	}
	for _, c := range []*tc{leaver, foreign} {
		ctx, cancel := context.WithTimeout(c.ctx, 300*time.Millisecond)
		typ, b, err := c.ws.Read(ctx)
		cancel()
		if err == nil {
			t.Errorf("unexpected frame type %v: %s", typ, b)
		}
	}
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="foreign_conn"} 1`) {
		t.Errorf("foreign_conn not counted:\n%s", e.prom())
	}
}

func TestQueuedBytesCapClosesSocket(t *testing.T) {
	e := newEnv(t)
	g := newGate()
	e.up.setHandler(g.handler)
	c := e.dial("p1.example.com")
	c.send(frameN(0))
	<-g.started
	big := strings.Repeat("x", 1<<20)
	for i := 1; i <= 24; i++ {
		c.send(fmt.Sprintf(`["1","%d","realtime:room","access_token",{"access_token":"%s"}]`, i, big))
	}
	c.expectClose(websocket.StatusPolicyViolation, "Too many broadcasts queued")
	if !strings.Contains(e.prom(), `instancez_realtime_messages_dropped_total{reason="queue_full"}`) {
		t.Error("queue_full not counted")
	}
}

func TestOversizedBroadcastIsRejectedBeforeQueueing(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{Read: true, Write: true, Ack: true, Fanout: "serve", Limits: realtime.Limits{MaxPayload: 1024}}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	before := e.up.kinds("frame")
	c.send(`["1","9","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{"d":"` + strings.Repeat("y", 4096) + `"}}]`)
	if got := c.recv(); !strings.Contains(got, "payload_size_exceeded") {
		t.Fatalf("got %s", got)
	}
	if n := e.up.kinds("frame"); n != before {
		t.Errorf("oversized frame was forwarded: %d -> %d", before, n)
	}
}

type slowLeaseUp struct {
	*fakeUp
	slow  string
	calls sync.Map
}

func (u *slowLeaseUp) Lease(ctx context.Context, req realtime.LeaseReq) (realtime.LeaseResp, error) {
	n, _ := u.calls.LoadOrStore(req.Host, new(atomic.Int64))
	n.(*atomic.Int64).Add(1)
	if req.Host == u.slow {
		<-ctx.Done()
		return realtime.LeaseResp{}, ctx.Err()
	}
	return realtime.LeaseResp{V: 1}, nil
}

func (u *slowLeaseUp) count(host string) int64 {
	n, ok := u.calls.Load(host)
	if !ok {
		return 0
	}
	return n.(*atomic.Int64).Load()
}

func TestHangingHostDoesNotStallOtherHostLeases(t *testing.T) {
	up := &slowLeaseUp{fakeUp: &fakeUp{}, slow: "slow.example.com"}
	e := newEnv(t, func(c *Config, _ *env) { c.Upstream = up })
	e.dial("slow.example.com")
	e.dial("fast.example.com")
	eventually(t, "both hosts registered", func() bool { return len(e.hub.Hosts()) == 2 })
	ctx := t.Context()
	for i := range 3 {
		done := make(chan struct{})
		go func() { e.hub.leaseCycle(ctx); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("leaseCycle waited on the hanging host")
		}
		eventually(t, "fast host lease done", func() bool {
			_, busy := e.hub.leasing.Load("fast.example.com")
			return !busy && up.count("fast.example.com") == int64(i+1)
		})
		eventually(t, "slow host call started", func() bool { return up.count("slow.example.com") == 1 })
	}
	if n := up.count("slow.example.com"); n != 1 {
		t.Errorf("a host with a call in flight must not get a second one: %d", n)
	}
}

func TestSetGrantAfterTeardownIsIgnoredAndGaugeStaysZero(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	conn := e.onlyConn("p1.example.com")
	_ = c.ws.Close(websocket.StatusNormalClosure, "bye")
	e.up.waitKind(t, "disconnect", 1)
	eventually(t, "conn torn down", func() bool { return len(e.hub.Hosts()) == 0 })
	conn.setGrant("realtime:late", "9", realtime.Grant{Read: true})
	if _, ok := conn.Grant("realtime:late"); ok {
		t.Error("a torn-down conn must not accept a grant")
	}
	if !strings.Contains(e.prom(), `instancez_realtime_channels{type="public"} 0`) {
		t.Errorf("channels gauge drifted:\n%s", e.prom())
	}
}

func TestReserveCountsInflightFromAdmission(t *testing.T) {
	e := newEnv(t)
	if status, _ := e.hub.reserve("p1.example.com"); status != 0 || e.hub.inflight.Load() != 1 {
		t.Fatalf("an admitted socket is inflight before the handshake: status=%d inflight=%d", status, e.hub.inflight.Load())
	}
	e.hub.cfg.MaxConns = 1
	if status, _ := e.hub.reserve("p1.example.com"); status == 0 || e.hub.inflight.Load() != 1 {
		t.Fatalf("a refused socket is never inflight: status=%d inflight=%d", status, e.hub.inflight.Load())
	}
}

func TestQueuedOversizedBroadcastAfterJoin(t *testing.T) {
	for _, ack := range []bool{true, false} {
		t.Run(fmt.Sprint("ack=", ack), func(t *testing.T) {
			e := newEnv(t)
			release := make(chan struct{})
			join := joinHandler(realtime.Grant{Write: true, Ack: ack, Limits: realtime.Limits{MaxPayload: 100}})
			e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
				if ev.Kind == "frame" && ev.Frame.Event == "phx_join" {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return join(ctx, ev)
			})
			c := e.dial("p1.example.com")
			c.send(`["1","1","realtime:room","phx_join",{}]`)
			c.send(`["1","2","realtime:room","broadcast",{"type":"broadcast","event":"e","payload":{"p":"` + strings.Repeat("x", 200) + `"}}]`)
			sc := e.onlyConn("p1.example.com")
			eventually(t, "broadcast queued behind join", func() bool {
				sc.qmu.Lock()
				defer sc.qmu.Unlock()
				return len(sc.queue) == 1
			})
			close(release)
			if got := c.recv(); !strings.Contains(got, `"phx_reply"`) || !strings.Contains(got, `"ok"`) {
				t.Fatalf("join reply: %s", got)
			}
			if ack {
				if got := c.recv(); got != `["1","2","realtime:room","phx_reply",{"status":"error","response":{"error":"payload_size_exceeded"}}]` {
					t.Errorf("got %s", got)
				}
			}
			c.heartbeat("h")
			if n := len(e.up.kind("frame")); n != 1 {
				t.Errorf("queued oversized broadcast reached upstream (%d frames)", n)
			}
		})
	}
}

func TestTeardownWaitsForInflightForward(t *testing.T) {
	e := newEnv(t)
	entered := make(chan struct{})
	disconnectSeen := make(chan struct{})
	var late atomic.Bool
	join := joinHandler(realtime.Grant{})
	e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
		switch {
		case ev.Kind == "disconnect":
			close(disconnectSeen)
		case ev.Kind == "frame" && ev.Frame.Event == "phx_join":
			close(entered)
			<-ctx.Done()
			select {
			case <-disconnectSeen:
				late.Store(true)
			case <-time.After(100 * time.Millisecond):
			}
		}
		return join(ctx, ev)
	})
	c := e.dial("p1.example.com")
	c.send(`["1","1","realtime:room","phx_join",{}]`)
	<-entered
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e.up.waitKind(t, "disconnect", 1)
	if late.Load() {
		t.Error("disconnect forwarded while the join forward was still running")
	}
}

// connGoroutines counts this conn's goroutines by the receiver address in the stack dump.
func connGoroutines(c *Conn) (writer, watch, drain int) {
	buf := make([]byte, 1<<22)
	stacks := string(buf[:runtime.Stack(buf, true)])
	ptr := fmt.Sprintf("(%p", c)
	return strings.Count(stacks, "(*Conn).writeLoop"+ptr), strings.Count(stacks, "(*Conn).watch"+ptr), strings.Count(stacks, "(*Conn).drain"+ptr)
}

func TestIdleConnRunsOnlyWriterAndWatcher(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	join := joinHandler(realtime.Grant{})
	e.up.setHandler(func(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" && ev.Frame.Event == "phx_join" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return join(ctx, ev)
	})
	c := e.dial("p1.example.com")
	sc := e.onlyConn("p1.example.com")
	eventually(t, "idle conn has writer and watcher only", func() bool {
		w, wa, d := connGoroutines(sc)
		return w == 1 && wa == 1 && d == 0
	})
	c.send(`["1","1","realtime:room","phx_join",{}]`)
	eventually(t, "drain runs while work is queued", func() bool {
		_, _, d := connGoroutines(sc)
		return d == 1
	})
	close(release)
	c.recv()
	eventually(t, "drain exits once the queue is empty", func() bool {
		_, _, d := connGoroutines(sc)
		return d == 0
	})
}
