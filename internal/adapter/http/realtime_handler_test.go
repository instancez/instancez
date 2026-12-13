package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
)

const rtSecret = "s3cret-for-app-test"

type rtEnv struct {
	rd  *RealtimeDeps
	srv *Server
	ts  *httptest.Server
}

func newRTEnv(t *testing.T, env map[string]string, tweak ...func(*domain.Config)) *rtEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_rttest")
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_rttest")
	cfg, err := config.ParseBytes([]byte("version: 1\nproject:\n  name: \"test\"\ntables: {}\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range tweak {
		f(cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := domain.RequestDB{Database: &stubDB{}}
	rd, err := NewRealtimeFromEnv(context.Background(), func(k string) string { return env[k] }, db, stubKeys(t), func() *domain.Config { return cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerDeps{
		Config: cfg, DB: db, Logger: logger, DashboardMode: DashboardDisabled,
		JWTKeys: stubKeys(t), Realtime: rd,
	})
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return &rtEnv{rd: rd, srv: srv}
}

func (e *rtEnv) serve(t *testing.T, wrap func(http.Handler) http.Handler) {
	t.Helper()
	h := e.srv.Handler()
	if wrap != nil {
		h = wrap(h)
	}
	e.ts = httptest.NewServer(h)
	t.Cleanup(e.ts.Close)
}

func (e *rtEnv) post(t *testing.T, path, host, bearer, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Host = host
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (e *rtEnv) get(path string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "app.test"
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func connectEvent(host, apikey string) string {
	b, _ := json.Marshal(map[string]any{
		"v": 1, "gateway": map[string]string{"id": "gw1", "boot": "b1", "url": "http://gw"},
		"host": host, "conn": "c1", "apikey": apikey, "vsn": "2.0.0", "kind": "connect",
	})
	return string(b)
}

func TestRealtimeEnabledFalse(t *testing.T) {
	e := newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_ENABLED": "false", "INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret})
	if e.rd.Enabled || e.rd.Hub != nil || e.rd.Engine != nil {
		t.Fatalf("disabled realtime must have no hub or engine: %+v", e.rd)
	}
	if c := e.get("/realtime/v1/websocket"); c != 404 {
		t.Errorf("websocket = %d, want 404", c)
	}
	for _, p := range []string{"_events", "_lease", "_send"} {
		if c, _ := e.post(t, "/realtime/v1/"+p, "app.test", rtSecret, connectEvent("app.test", "")); c != 404 {
			t.Errorf("%s = %d, want 404", p, c)
		}
	}
}

func TestRealtimeEnabledInvalidValue(t *testing.T) {
	_, err := NewRealtimeFromEnv(context.Background(), func(k string) string {
		return map[string]string{"INSTANCEZ_REALTIME_ENABLED": "maybe"}[k]
	}, domain.RequestDB{}, nil, nil, nil)
	if err == nil {
		t.Fatal("want error for non-boolean INSTANCEZ_REALTIME_ENABLED")
	}
}

func TestGatewayURLDisablesInProcess(t *testing.T) {
	e := newRTEnv(t, map[string]string{
		"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw.internal:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret,
	})
	if e.rd.Hub != nil {
		t.Fatal("remote gateway must not start an in-process hub")
	}
	if c := e.get("/realtime/v1/websocket"); c != 404 {
		t.Errorf("websocket = %d, want 404", c)
	}
	code, body := e.post(t, "/realtime/v1/_events", "app.test", rtSecret, connectEvent("app.test", ""))
	if code != 200 || !strings.Contains(body, "API key is missing") {
		t.Errorf("_events = %d %s, want 200 with reject", code, body)
	}
	if c, _ := e.post(t, "/realtime/v1/_send", "app.test", rtSecret, `{"v":1,"host":"app.test"}`); c != 404 {
		t.Errorf("_send = %d, want 404 without a hub", c)
	}
}

func TestGatewayURLInvalid(t *testing.T) {
	_, err := NewRealtimeFromEnv(context.Background(), func(k string) string {
		return map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "gw:4001"}[k]
	}, domain.RequestDB{}, nil, nil, nil)
	if err == nil {
		t.Fatal("want error for non-http gateway URL")
	}
}

func TestEventsWithoutSecret404(t *testing.T) {
	e := newRTEnv(t, nil)
	for _, p := range []string{"_events", "_lease", "_send"} {
		if c, _ := e.post(t, "/realtime/v1/"+p, "app.test", "anything", connectEvent("app.test", "")); c != 404 {
			t.Errorf("%s = %d, want 404 with no secret", p, c)
		}
	}
}

func TestEventsWrongSecret401(t *testing.T) {
	e := newRTEnv(t, map[string]string{
		"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret, "INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS": "old-secret",
	})
	body := connectEvent("app.test", "")
	for name, tok := range map[string]string{"none": "", "wrong": "nope", "prefix": rtSecret[:5], "longer": rtSecret + "x"} {
		for _, p := range []string{"_events", "_lease", "_send"} {
			if c, _ := e.post(t, "/realtime/v1/"+p, "app.test", tok, body); c != 401 {
				t.Errorf("%s with %s token = %d, want 401", p, name, c)
			}
		}
	}
	for _, tok := range []string{rtSecret, "old-secret"} {
		if c, b := e.post(t, "/realtime/v1/_events", "app.test", tok, body); c != 200 {
			t.Errorf("secret %q = %d %s, want 200", tok, c, b)
		}
	}
}

func TestEventsRejectBadInput(t *testing.T) {
	e := newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret})
	cases := map[string]string{
		"empty host":    connectEvent("", ""),
		"ip host":       connectEvent("127.0.0.1", ""),
		"bad host":      connectEvent("a b", ""),
		"bad json":      `{`,
		"empty body":    ``,
		"wrong version": strings.Replace(connectEvent("app.test", ""), `"v":1`, `"v":2`, 1),
	}
	for name, body := range cases {
		for _, p := range []string{"_events", "_lease"} {
			if c, b := e.post(t, "/realtime/v1/"+p, "app.test", rtSecret, body); c != 400 {
				t.Errorf("%s %s = %d %s, want 400", p, name, c, b)
			}
		}
	}
	_, b := e.post(t, "/realtime/v1/_events", "app.test", rtSecret, cases["wrong version"])
	if b != `{"error":"unsupported contract version","v":1}` {
		t.Errorf("version body = %s", b)
	}
}

func TestEventsLargeBodyNotCappedByAPILimit(t *testing.T) {
	e := newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret}, func(c *domain.Config) { c.Server.MaxBodySize = "1KB" })
	code, body := e.post(t, "/realtime/v1/_events", "app.test", rtSecret, connectEvent("app.test", strings.Repeat("k", 64<<10)))
	if code != 200 || !strings.Contains(body, "Invalid API key") {
		t.Errorf("large _events = %d %.80s, want 200 reject", code, body)
	}
}

func TestInProcessSendRequiresSecret(t *testing.T) {
	e := newRTEnv(t, nil)
	if e.rd.Hub == nil {
		t.Fatal("default config must start the in-process hub")
	}
	if c, _ := e.post(t, "/realtime/v1/_send", "app.test", "x", `{"v":1,"host":"app.test"}`); c != 404 {
		t.Errorf("no secret: _send = %d, want 404", c)
	}
	e = newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret})
	if c, _ := e.post(t, "/realtime/v1/_send", "app.test", "wrong", `{"v":1,"host":"app.test"}`); c != 401 {
		t.Errorf("wrong secret: _send = %d, want 401", c)
	}
	code, body := e.post(t, "/realtime/v1/_send", "app.test", rtSecret, `{"v":1,"host":"app.test","messages":[{"event":"broadcast","data":{},"to":[{"c":"nope","t":"realtime:r","j":"1"}]}]}`)
	if code != 200 || !strings.Contains(body, `"unknown":["nope"]`) {
		t.Errorf("_send = %d %s, want unknown conn", code, body)
	}
	if c, _ := e.post(t, "/realtime/v1/_send", "app.test", rtSecret, `{"v":2,"host":"app.test"}`); c != 400 {
		t.Errorf("v2 _send = %d, want 400", c)
	}
	if c, _ := e.post(t, "/realtime/v1/_send", "app.test", rtSecret, `{"v":1,"host":""}`); c != 400 {
		t.Errorf("empty host _send = %d, want 400", c)
	}
}

func dialWS(t *testing.T, ts *httptest.Server, host string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	addr := ts.Listener.Addr().String()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, addr)
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, "ws://"+host+"/realtime/v1/websocket?apikey=inz_publishable_rttest&vsn=1.0.0", &websocket.DialOptions{HTTPClient: hc})
}

func heartbeat(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"topic":"phoenix","event":"heartbeat","payload":{},"ref":"7"}`)); err != nil {
		t.Fatal(err)
	}
	_, b, err := ws.Read(ctx)
	if err != nil || !bytes.Contains(b, []byte(`"ref":"7"`)) {
		t.Fatalf("heartbeat reply %s err %v", b, err)
	}
}

func TestWebsocketThroughOtelHandler(t *testing.T) {
	e := newRTEnv(t, nil)
	e.serve(t, func(h http.Handler) http.Handler { return otelhttp.NewHandler(h, "instancez.http") })
	ws, resp, err := dialWS(t, e.ts, "app.test")
	if err != nil {
		t.Fatalf("dial through otelhttp: %v (resp %v)", err, resp)
	}
	defer func() { _ = ws.CloseNow() }()
	heartbeat(t, ws)
}

func TestWebsocketBypassesBodyLimitAndDeadline(t *testing.T) {
	e := newRTEnv(t, nil, func(c *domain.Config) {
		c.Server.MaxBodySize = "1B"
		c.Server.Timeouts.Request = "50ms"
	})
	e.serve(t, nil)
	ws, resp, err := dialWS(t, e.ts, "app.test")
	if err != nil {
		t.Fatalf("dial: %v (resp %v)", err, resp)
	}
	defer func() { _ = ws.CloseNow() }()
	time.Sleep(300 * time.Millisecond)
	heartbeat(t, ws)
}

func TestWebsocketRejectsBadHostAndMissingKey(t *testing.T) {
	e := newRTEnv(t, nil)
	e.serve(t, nil)
	if _, resp, err := dialWS(t, e.ts, "127.0.0.1"); err == nil || resp == nil || resp.StatusCode != 400 {
		t.Errorf("ip host: err %v resp %v, want 400", err, resp)
	}
}

func TestShutdownDrainsHub(t *testing.T) {
	e := newRTEnv(t, nil)
	e.serve(t, nil)
	ws, _, err := dialWS(t, e.ts, "app.test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		_, _, err := ws.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusGoingAway {
			t.Errorf("close status = %v, want going away", websocket.CloseStatus(err))
		}
		close(done)
	}()
	if err := e.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("socket not closed by shutdown")
	}
}
