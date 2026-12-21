package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/instancez/instancez/internal/realtime"
)

const (
	testMaster   = "master-secret"
	testPrevious = "old-master"
)

func hostSecret(t *testing.T, master, host string) string {
	t.Helper()
	s, err := realtime.DeriveHostSecret(master, host)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) api(master, previous string) *httptest.Server {
	srv := httptest.NewServer(e.hub.Handler(master, previous))
	e.t.Cleanup(srv.Close)
	return srv
}

func doReq(t *testing.T, method, url, token string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(raw))
}

func sysMsg(conn, topic, joinRef string) realtime.Outbound {
	return realtime.Outbound{Event: "presence_state", Data: json.RawMessage(`{}`),
		To: []realtime.Recipient{{Conn: conn, Topic: topic, JoinRef: joinRef}}}
}

func TestSendRequiresSecret(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	batch := realtime.Batch{V: 1, Host: "a.example.com"}
	for name, tok := range map[string]string{
		"missing":       "",
		"wrong":         "nope",
		"master itself": testMaster,
		"other host":    hostSecret(t, testMaster, "b.example.com"),
		"other master":  hostSecret(t, "other", "a.example.com"),
	} {
		code, body := doReq(t, "POST", api.URL+"/send", tok, batch)
		if code != 401 || body != `{"error":"unauthorized"}` {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	code, body := doReq(t, "POST", api.URL+"/send", hostSecret(t, testMaster, "a.example.com"), batch)
	if code != 200 || body != `{"v":1}` {
		t.Errorf("valid: %d %s", code, body)
	}
}

func TestSendEmptyMasterNeverAuthorizes(t *testing.T) {
	e := newEnv(t)
	api := e.api("", "")
	for _, tok := range []string{"", "x"} {
		if code, _ := doReq(t, "POST", api.URL+"/send", tok, realtime.Batch{V: 1, Host: "a.example.com"}); code != 401 {
			t.Errorf("token %q: %d", tok, code)
		}
		if code, _ := doReq(t, "GET", api.URL+"/metrics", tok, nil); code != 401 {
			t.Errorf("metrics token %q: %d", tok, code)
		}
	}
}

func TestSendBadInput(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	tok := hostSecret(t, testMaster, "a.example.com")
	if code, _ := doReq(t, "POST", api.URL+"/send", tok, "{not json"); code != 400 {
		t.Errorf("malformed json: %d", code)
	}
	if code, _ := doReq(t, "POST", api.URL+"/send", tok, ""); code != 400 {
		t.Errorf("empty body: %d", code)
	}
	if code, _ := doReq(t, "POST", api.URL+"/send", tok, `{"v":1,"host":""}`); code != 401 {
		t.Errorf("empty host: %d", code)
	}
	if code, _ := doReq(t, "POST", api.URL+"/send", tok, `{"v":1,"host":"127.0.0.1"}`); code != 401 {
		t.Errorf("ip host: %d", code)
	}
	if code, _ := doReq(t, "GET", api.URL+"/send", tok, nil); code != 405 {
		t.Errorf("GET /send: %d", code)
	}
	big := `{"v":1,"host":"a.example.com","pad":"` + strings.Repeat("x", 17<<20) + `"}`
	if code, _ := doReq(t, "POST", api.URL+"/send", tok, big); code != 413 {
		t.Errorf("oversized body: %d", code)
	}
}

func TestRotationAcceptsPrevious(t *testing.T) {
	e := newEnv(t)
	api := e.api("new-master", testPrevious)
	batch := realtime.Batch{V: 1, Host: "a.example.com"}
	for name, c := range map[string]struct {
		tok  string
		want int
	}{
		"new":       {hostSecret(t, "new-master", "a.example.com"), 200},
		"previous":  {hostSecret(t, testPrevious, "a.example.com"), 200},
		"older":     {hostSecret(t, "older", "a.example.com"), 401},
		"prev host": {hostSecret(t, testPrevious, "b.example.com"), 401},
	} {
		if code, _ := doReq(t, "POST", api.URL+"/send", c.tok, batch); code != c.want {
			t.Errorf("%s: %d want %d", name, code, c.want)
		}
	}
	for tok, want := range map[string]int{"new-master": 200, testPrevious: 200, "older": 401} {
		if code, _ := doReq(t, "GET", api.URL+"/metrics", tok, nil); code != want {
			t.Errorf("metrics %q: %d want %d", tok, code, want)
		}
	}
	api2 := e.api("new-master", "")
	if code, _ := doReq(t, "POST", api2.URL+"/send", hostSecret(t, testPrevious, "a.example.com"), batch); code != 401 {
		t.Errorf("previous without rotation configured: %d", code)
	}
}

func TestSendDeliversToBoundConn(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	api := e.api(testMaster, "")
	c := e.dial("a.example.com")
	c.join("realtime:room", "1")
	conn := e.onlyConn("a.example.com")
	tok := hostSecret(t, testMaster, "a.example.com")
	code, body := doReq(t, "POST", api.URL+"/send", tok, realtime.Batch{V: 1, Host: "A.Example.com:443",
		Messages: []realtime.Outbound{sysMsg(conn.ID(), "realtime:room", "1"), sysMsg("ghost", "realtime:room", "1")}})
	if code != 200 || body != `{"v":1,"unknown":["ghost"]}` {
		t.Fatalf("%d %s", code, body)
	}
	if got := c.recv(); !strings.Contains(got, "presence_state") {
		t.Errorf("client got %s", got)
	}
}

func TestRegressionSendCrossHostRejected(t *testing.T) {
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	api := e.api(testMaster, "")
	victim := e.dial("a.example.com")
	victim.join("realtime:room", "1")
	conn := e.onlyConn("a.example.com")

	tokB := hostSecret(t, testMaster, "b.example.com")
	code, body := doReq(t, "POST", api.URL+"/send", tokB, realtime.Batch{V: 1, Host: "b.example.com",
		Messages: []realtime.Outbound{sysMsg(conn.ID(), "realtime:room", "1")},
		Channels: []realtime.ChannelOp{{Op: "del", Conn: conn.ID(), Topic: "realtime:room"}}})
	if code != 200 || strings.Contains(body, conn.ID()) {
		t.Fatalf("foreign conn must be dropped, not reported unknown: %d %s", code, body)
	}
	if _, ok := conn.Grant("realtime:room"); !ok {
		t.Error("foreign host deleted the grant")
	}
	victim.heartbeat("hb")
	if code, _ := doReq(t, "POST", api.URL+"/send", hostSecret(t, testMaster, "a.example.com"), realtime.Batch{V: 1, Host: "b.example.com"}); code != 401 {
		t.Errorf("host secret reused for another body host: %d", code)
	}
	if !strings.Contains(e.prom(), `reason="foreign_conn"`) {
		t.Error("foreign_conn drop not counted")
	}
}

func TestContractVersionMismatch400(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	tok := hostSecret(t, testMaster, "a.example.com")
	for _, v := range []int{0, 2, -1} {
		code, body := doReq(t, "POST", api.URL+"/send", tok, realtime.Batch{V: v, Host: "a.example.com"})
		if code != 400 || body != `{"error":"unsupported contract version","v":1}` {
			t.Errorf("v=%d: %d %s", v, code, body)
		}
	}
	// serve answers with another major: the client sees UnableToConnectToProject.
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "frame" {
			return realtime.Result{V: 2}, nil
		}
		return realtime.Result{V: 1}, nil
	})
	c := e.dial("a.example.com")
	c.send(`["1","1","realtime:room","phx_join",{}]`)
	if got := c.recv(); !strings.Contains(got, "UnableToConnectToProject") {
		t.Errorf("client got %s", got)
	}
}

func TestContractUnknownFieldsIgnored(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	tok := hostSecret(t, testMaster, "a.example.com")
	body := `{"v":1,"host":"a.example.com","future":{"x":1},"messages":[{"event":"x","data":{},"to":[{"c":"ghost","t":"t","j":"1","zzz":1}],"new":true}],"channels":[{"op":"del","conn":"ghost","topic":"t","new":1}]}`
	code, resp := doReq(t, "POST", api.URL+"/send", tok, body)
	if code != 200 || resp != `{"v":1,"unknown":["ghost"]}` {
		t.Fatalf("%d %s", code, resp)
	}
}

func TestMetricsRequiresSecret(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	e.metrics.Inc("instancez_realtime_messages_dropped_total", "unknown_host")
	for name, tok := range map[string]string{"missing": "", "wrong": "x", "host secret": hostSecret(t, testMaster, "a.example.com")} {
		code, body := doReq(t, "GET", api.URL+"/metrics", tok, nil)
		if code != 401 || body != `{"error":"unauthorized"}` {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	code, body := doReq(t, "GET", api.URL+"/metrics", testMaster, nil)
	if code != 200 || !strings.Contains(body, `instancez_realtime_messages_dropped_total{reason="unknown_host"} 1`) {
		t.Errorf("%d %s", code, body)
	}
}

func TestLiveAndReady(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	for _, p := range []string{"/live", "/ready"} {
		if code, _ := doReq(t, "GET", api.URL+p, "", nil); code != 200 {
			t.Errorf("%s: %d", p, code)
		}
	}
	if code, _ := doReq(t, "POST", api.URL+"/live", "", nil); code != 405 {
		t.Errorf("POST /live: %d", code)
	}
	if code, _ := doReq(t, "GET", api.URL+"/nope", "", nil); code != 404 {
		t.Errorf("unknown path: %d", code)
	}
}

func TestReadyFlipsOnDrain(t *testing.T) {
	e := newEnv(t)
	api := e.api(testMaster, "")
	e.hub.Drain(context.Background(), time.Second)
	if code, _ := doReq(t, "GET", api.URL+"/ready", "", nil); code != 503 {
		t.Errorf("ready while draining: %d", code)
	}
	if code, _ := doReq(t, "GET", api.URL+"/live", "", nil); code != 200 {
		t.Errorf("live while draining: %d", code)
	}
}

func TestUpgradeDuringDrain503(t *testing.T) {
	e := newEnv(t)
	e.hub.Drain(context.Background(), time.Second)
	_, resp, err := e.client("a.example.com", "apikey=k")
	if err == nil || resp == nil || resp.StatusCode != 503 {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	if strings.TrimSpace(string(raw)) != `{"error":"Gateway draining"}` {
		t.Errorf("body %s", raw)
	}
	if e.up.count() != 0 {
		t.Error("draining gateway still forwarded a connect")
	}
}

func (c *tc) readUntilClose() <-chan websocket.StatusCode {
	out := make(chan websocket.StatusCode, 1)
	go func() {
		for {
			if _, _, err := c.read(); err != nil {
				out <- websocket.CloseStatus(err)
				return
			}
		}
	}()
	return out
}

func withIdleLimits() envOpt {
	return func(c *Config, _ *env) { c.HeartbeatTimeout = 100 * time.Hour; c.IdleTimeout = 100 * time.Hour }
}

func disconnects(u *fakeUp, reason string) int {
	n := 0
	for _, ev := range u.kind("disconnect") {
		if ev.Reason == reason {
			n++
		}
	}
	return n
}

func TestDrainSpreadsClosesAndForwardsDisconnect(t *testing.T) {
	e := newEnv(t, withClock())
	const n = 10
	var closes []<-chan websocket.StatusCode
	for range n {
		closes = append(closes, e.dial("a.example.com").readUntilClose())
	}
	eventually(t, "all connected", func() bool { return len(e.hub.hostConns("a.example.com")) == n })
	eventually(t, "watchers armed", func() bool { return e.clk.registered() >= n })
	base := e.clk.registered()

	done := make(chan struct{})
	go func() { e.hub.Drain(context.Background(), n*time.Second); close(done) }()

	for i := 1; i <= n; i++ {
		if i < n {
			eventually(t, "drain timer", func() bool { return e.clk.registered() >= base+i })
		}
		eventually(t, "closes so far", func() bool { return disconnects(e.up, "drain") == i })
		if i < n {
			time.Sleep(5 * time.Millisecond)
			if got := disconnects(e.up, "drain"); got != i {
				t.Fatalf("after %d s: %d closes, want %d", i-1, got, i)
			}
			e.clk.Advance(time.Second)
		}
	}
	<-done
	closed := 0
	for _, ch := range closes {
		if <-ch == websocket.StatusGoingAway {
			closed++
		}
	}
	if closed != n {
		t.Errorf("%d clients saw 1001, want %d", closed, n)
	}
	if !strings.Contains(e.prom(), `instancez_realtime_disconnects_total{reason="drain"} 10`) {
		t.Errorf("metrics:\n%s", e.prom())
	}
}

func TestDrainSecondSignalClosesAll(t *testing.T) {
	e := newEnv(t, withClock())
	for range 4 {
		e.dial("a.example.com").readUntilClose()
	}
	eventually(t, "connected", func() bool { return len(e.hub.hostConns("a.example.com")) == 4 })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.hub.Drain(ctx, time.Hour); close(done) }()
	eventually(t, "first close", func() bool { return disconnects(e.up, "drain") >= 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not return after cancel")
	}
	eventually(t, "rest closed", func() bool { return disconnects(e.up, "drain") == 4 })
}

func TestDrainNoConnsReturnsImmediately(t *testing.T) {
	e := newEnv(t)
	done := make(chan struct{})
	go func() { e.hub.Drain(context.Background(), time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Drain hung with no sockets")
	}
}

func TestDrainZeroSpreadClosesAllAtOnce(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		e.dial("a.example.com").readUntilClose()
	}
	eventually(t, "connected", func() bool { return len(e.hub.hostConns("a.example.com")) == 3 })
	e.hub.Drain(context.Background(), 0)
	eventually(t, "closed", func() bool { return disconnects(e.up, "drain") == 3 })
}

func TestRegressionDrainClosesConnRacingTheSnapshot(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	var once sync.Once
	e.up.setHandler(func(_ context.Context, ev realtime.Event) (realtime.Result, error) {
		if ev.Kind == "connect" {
			once.Do(func() { <-release })
		}
		return realtime.Result{V: 1}, nil
	})
	dialed := make(chan *tc, 1)
	go func() { c, _, _ := e.client("a.example.com", "apikey=k"); dialed <- c }()
	eventually(t, "connect in flight", func() bool { return len(e.up.kind("connect")) == 1 })
	e.hub.Drain(context.Background(), time.Second)
	close(release)
	c := <-dialed
	if c == nil {
		t.Fatal("the in-flight connect should still upgrade, then be drained")
	}
	c.readUntilClose()
	eventually(t, "late conn drained", func() bool { return disconnects(e.up, "drain") == 1 })
}

type leaseUp struct {
	*fakeUp
	mu    sync.Mutex
	reqs  []realtime.LeaseReq
	reply func(realtime.LeaseReq) (realtime.LeaseResp, error)
}

func (u *leaseUp) Lease(_ context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	u.mu.Lock()
	u.reqs = append(u.reqs, r)
	u.mu.Unlock()
	if u.reply == nil {
		return realtime.LeaseResp{V: 1}, nil
	}
	return u.reply(r)
}

func (u *leaseUp) hosts() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []string
	for _, r := range u.reqs {
		out = append(out, r.Host)
	}
	return out
}

func withLeases(e *env) *leaseUp {
	lu := &leaseUp{fakeUp: e.up}
	e.hub.cfg.Upstream = lu
	return lu
}

func TestLeaseMissingSendsPhxError(t *testing.T) {
	e := newEnv(t)
	lu := withLeases(e)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	c := e.dial("a.example.com")
	c.join("realtime:gone", "1")
	c.join("realtime:kept", "2")
	conn := e.onlyConn("a.example.com")
	lu.reply = func(realtime.LeaseReq) (realtime.LeaseResp, error) {
		return realtime.LeaseResp{V: 1, LeaseMS: 30000, Missing: [][3]string{{conn.ID(), "realtime:gone", "1"}, {"ghost", "realtime:x", "1"}, {conn.ID(), "realtime:never-joined", "1"}, {conn.ID(), "realtime:kept", "stale"}}}, nil
	}
	e.hub.leaseOnce(context.Background())

	if got := c.recv(); got != `["1",null,"realtime:gone","phx_error",{}]` {
		t.Errorf("client got %s", got)
	}
	if _, ok := conn.Grant("realtime:gone"); ok {
		t.Error("grant for a missing channel must be dropped")
	}
	if _, ok := conn.Grant("realtime:kept"); !ok {
		t.Error("other channels must be untouched")
	}
	req := lu.reqs[0]
	if req.V != 1 || req.Host != "a.example.com" || req.Gateway.ID != "gw-1" || len(req.Channels) != 2 {
		t.Errorf("lease request %+v", req)
	}
	c.heartbeat("hb")
}

func TestLeaseAppliesFanoutCorrections(t *testing.T) {
	e := newEnv(t)
	lu := withLeases(e)
	e.up.setHandler(joinHandler(realtime.Grant{Fanout: "local"}))
	c := e.dial("a.example.com")
	c.join("realtime:room", "1")
	conn := e.onlyConn("a.example.com")
	lu.reply = func(realtime.LeaseReq) (realtime.LeaseResp, error) {
		return realtime.LeaseResp{V: 1, Channels: []realtime.ChannelOp{{Op: "fanout", Topic: "realtime:room", Fanout: "serve"}}}, nil
	}
	e.hub.leaseOnce(context.Background())
	if g, _ := conn.Grant("realtime:room"); g.Fanout != "serve" {
		t.Errorf("fanout = %q", g.Fanout)
	}
}

func TestLeaseOnlyHostsWithSockets(t *testing.T) {
	e := newEnv(t)
	lu := withLeases(e)
	e.hub.leaseOnce(context.Background())
	if len(lu.hosts()) != 0 {
		t.Fatalf("leased with no sockets: %v", lu.hosts())
	}
	a := e.dial("a.example.com")
	e.dial("b.example.com")
	eventually(t, "both hosts", func() bool { return len(e.hub.Hosts()) == 2 })
	e.hub.leaseOnce(context.Background())
	got := lu.hosts()
	slices.Sort(got)
	if !slices.Equal(got, []string{"a.example.com", "b.example.com"}) {
		t.Fatalf("hosts leased: %v", got)
	}
	_ = a.ws.Close(websocket.StatusNormalClosure, "")
	eventually(t, "a gone", func() bool { return len(e.hub.Hosts()) == 1 })
	lu.mu.Lock()
	lu.reqs = nil
	lu.mu.Unlock()
	e.hub.leaseOnce(context.Background())
	if got := lu.hosts(); len(got) != 1 || got[0] != "b.example.com" {
		t.Fatalf("after disconnect: %v", got)
	}
}

func TestLeaseErrorsDoNotStopOtherHosts(t *testing.T) {
	e := newEnv(t)
	lu := withLeases(e)
	e.dial("a.example.com")
	e.dial("b.example.com")
	eventually(t, "both hosts", func() bool { return len(e.hub.Hosts()) == 2 })
	lu.reply = func(r realtime.LeaseReq) (realtime.LeaseResp, error) {
		if r.Host == "a.example.com" {
			return realtime.LeaseResp{}, context.DeadlineExceeded
		}
		return realtime.LeaseResp{V: 2, Missing: [][3]string{{"x", "y", "1"}}}, nil
	}
	e.hub.leaseOnce(context.Background())
	if len(lu.hosts()) != 2 {
		t.Fatalf("hosts leased: %v", lu.hosts())
	}
}

func TestRunLeasesTicks(t *testing.T) {
	e := newEnv(t, withClock(), withIdleLimits())
	lu := withLeases(e)
	e.dial("a.example.com")
	eventually(t, "connected", func() bool { return len(e.hub.Hosts()) == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := e.clk.Now()
	go func() { e.hub.RunLeases(ctx, 20*time.Second); close(done) }()
	eventually(t, "lease timer armed", func() bool { return slices.Contains(e.clk.pending(), start.Add(20*time.Second)) })
	if len(lu.hosts()) != 0 {
		t.Fatalf("leased before the interval: %v", lu.hosts())
	}
	for round := 1; round <= 2; round++ {
		eventually(t, "lease sent", func() bool {
			if len(lu.hosts()) < round {
				e.clk.Advance(20 * time.Second)
			}
			return len(lu.hosts()) >= round
		})
		if n := len(lu.hosts()); n != round {
			t.Fatalf("round %d: %d lease attempts, want exactly %d", round, n, round)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunLeases ignored cancel")
	}
}

func calledFromRunLeases() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for f, more := frames.Next(); ; f, more = frames.Next() {
		if strings.HasSuffix(f.Function, ".RunLeases") {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestRunLeasesFollowsServeLease(t *testing.T) {
	for _, c := range []struct {
		name    string
		leaseMS map[string]int
		want    time.Duration
	}{
		{"learned", map[string]int{"a.example.com": 3000}, time.Second},
		{"none learned", map[string]int{"a.example.com": 0}, 10 * time.Second},
		{"longer than every", map[string]int{"a.example.com": 90000}, 30 * time.Second},
		{"clamped to 1s", map[string]int{"a.example.com": 600}, time.Second},
		{"smallest of two hosts", map[string]int{"a.example.com": 3000, "b.example.com": 90000}, time.Second},
		{"smallest of two hosts, reversed", map[string]int{"a.example.com": 90000, "b.example.com": 3000}, time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			lu := withLeases(e)
			lu.reply = func(r realtime.LeaseReq) (realtime.LeaseResp, error) {
				return realtime.LeaseResp{V: 1, LeaseMS: c.leaseMS[r.Host]}, nil
			}
			waits := make(chan time.Duration, 4)
			e.hub.after = func(d time.Duration) <-chan time.Time {
				if !calledFromRunLeases() {
					return time.After(d)
				}
				waits <- d
				return nil
			}
			for host := range c.leaseMS {
				e.dial(host)
			}
			eventually(t, "connected", func() bool { return len(e.hub.Hosts()) == len(c.leaseMS) })
			e.hub.leaseOnce(context.Background())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go e.hub.RunLeases(ctx, 10*time.Second)
			select {
			case got := <-waits:
				if got != c.want {
					t.Fatalf("wait %v, want %v", got, c.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("RunLeases never waited")
			}
		})
	}
}

func TestSendRejectedLogsHost(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	e.hub.log = slog.New(slog.NewTextHandler(&buf, nil))
	api := e.api(testMaster, "")
	doReq(t, "POST", api.URL+"/send", "wrong", realtime.Batch{V: 1, Host: "a.example.com"})
	if !strings.Contains(buf.String(), "send rejected") || !strings.Contains(buf.String(), "host=a.example.com") {
		t.Errorf("log: %s", buf.String())
	}
}

func TestSendStalledBodyTimesOut(t *testing.T) {
	old := sendReadTimeout
	sendReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sendReadTimeout = old })
	e := newEnv(t)
	api := e.api(testMaster, "")
	conn, err := net.Dial("tcp", strings.TrimPrefix(api.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("POST /send HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer abc\r\nContent-Length: 1000\r\n\r\n{\"host\":"))
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("a stalled body must be answered, not held open: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestLeaseFailureKeepsConnsAndRetries(t *testing.T) {
	e := newEnv(t, withClock(), withIdleLimits())
	lu := withLeases(e)
	var calls atomic.Int32
	lu.reply = func(realtime.LeaseReq) (realtime.LeaseResp, error) {
		if calls.Add(1) == 1 {
			return realtime.LeaseResp{}, errors.New("upstream down")
		}
		return realtime.LeaseResp{V: 1}, nil
	}
	c := e.dial("a.example.com")
	eventually(t, "connected", func() bool { return len(e.hub.Hosts()) == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.hub.RunLeases(ctx, 20*time.Second); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for round := 1; round <= 2; round++ {
		eventually(t, "lease attempted", func() bool {
			e.clk.Advance(20 * time.Second)
			return len(lu.hosts()) >= round
		})
		eventually(t, "lease finished", func() bool { _, busy := e.hub.leasing.Load("a.example.com"); return !busy })
		c.heartbeat(fmt.Sprint("h", round))
		if n := len(e.hub.Hosts()); n != 1 {
			t.Fatalf("round %d: hosts = %d, want 1", round, n)
		}
		if n := e.up.kinds("disconnect"); n != 0 {
			t.Fatalf("round %d: %d disconnects", round, n)
		}
	}
}
