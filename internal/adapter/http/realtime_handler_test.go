package http

import (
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
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/config"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

const rtSecret = "s3cret-for-app-test"

type rtEnv struct {
	rd  *RealtimeDeps
	srv *Server
	ts  *httptest.Server
}

func newRTEnv(t *testing.T, env map[string]string, tweak ...func(*domain.Config)) *rtEnv {
	t.Helper()
	return newRTEnvDB(t, &stubDB{}, env, tweak...)
}

func newRTEnvDB(t *testing.T, database domain.Database, env map[string]string, tweak ...func(*domain.Config)) *rtEnv {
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
	db := domain.RequestDB{Database: database}
	rd, err := newRTFromEnv(func(k string) string { return env[k] }, db, stubKeys(t), func() *domain.Config { return cfg }, logger)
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
	plan, err := app.NewMigrator(nil).Plan(context.Background(), nil, &domain.Config{Version: 1})
	if err != nil || !strings.Contains(plan, "CREATE SCHEMA IF NOT EXISTS realtime;") || !strings.Contains(plan, "CREATE UNLOGGED TABLE IF NOT EXISTS realtime.subscriptions") {
		t.Errorf("realtime schema must still be planned when disabled (err %v)", err)
	}
}

func TestRealtimeEnabledInvalidValue(t *testing.T) {
	_, err := newRTFromEnv(func(k string) string {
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
	_, err := newRTFromEnv(func(k string) string {
		return map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "gw:4001"}[k]
	}, domain.RequestDB{}, nil, nil, nil)
	if err == nil {
		t.Fatal("want error for non-http gateway URL")
	}
}

func TestGatewayURLWithoutSecretFailsBoot(t *testing.T) {
	for _, secret := range []string{"", "   "} {
		_, err := newRTFromEnv(func(k string) string {
			return map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw.internal:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": secret}[k]
		}, domain.RequestDB{}, nil, func() *domain.Config { return nil }, nil)
		if err == nil || !strings.Contains(err.Error(), "INSTANCEZ_REALTIME_GATEWAY_SECRET") {
			t.Fatalf("secret %q: want an error naming the secret, got %v", secret, err)
		}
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
		"bad host":      connectEvent("a b", ""),
		"non-ascii":     connectEvent("h\u00e9llo.test", ""),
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
	return dialWSQuery(t, ts, host, "apikey=inz_publishable_rttest&vsn=1.0.0")
}

func dialWSQuery(t *testing.T, ts *httptest.Server, host, query string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	addr := ts.Listener.Addr().String()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, addr)
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, "ws://"+host+"/realtime/v1/websocket?"+query, &websocket.DialOptions{HTTPClient: hc})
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

func TestWebsocketBypassesBodyLimit(t *testing.T) {
	e := newRTEnv(t, nil, func(c *domain.Config) { c.Server.MaxBodySize = "1B" })
	e.serve(t, nil)
	ws, resp, err := dialWS(t, e.ts, "app.test")
	if err != nil {
		t.Fatalf("dial: %v (resp %v)", err, resp)
	}
	defer func() { _ = ws.CloseNow() }()
	heartbeat(t, ws)
}

func TestWebsocketAcceptsIPLiteralHosts(t *testing.T) {
	e := newRTEnv(t, nil)
	e.serve(t, nil)
	for _, host := range []string{"127.0.0.1", "127.0.0.1:54321", "[::1]", "[::1]:54321", "10.1.2.3:8080", "localhost:8080"} {
		ws, resp, err := dialWS(t, e.ts, host)
		if err != nil {
			t.Errorf("dial %s: %v (resp %v)", host, err, resp)
			continue
		}
		heartbeat(t, ws)
		_ = ws.CloseNow()
	}
}

func TestWebsocketRejectsGarbageHostAndMissingKey(t *testing.T) {
	e := newRTEnv(t, nil)
	for _, host := range []string{"a_b.test", "bad host", "h\u00e9llo.test", "1.2.3"} {
		req := httptest.NewRequest(http.MethodGet, "/realtime/v1/websocket?apikey=inz_publishable_rttest", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Errorf("host %q = %d, want 400", host, rec.Code)
		}
	}
	e.serve(t, nil)
	if _, resp, err := dialWSQuery(t, e.ts, "app.test", "vsn=1.0.0"); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Errorf("missing apikey: err %v resp %v, want 401", err, resp)
	}
}

func TestEventsAcceptIPLiteralHosts(t *testing.T) {
	e := newRTEnv(t, map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret})
	for _, host := range []string{"127.0.0.1", "127.0.0.1:8080", "::1", "[::1]:8080", "10.0.0.5"} {
		for _, p := range []string{"_events", "_lease"} {
			body := connectEvent(host, "")
			if p == "_lease" {
				body = fmt.Sprintf(`{"v":2,"host":%q}`, host)
			}
			code, out := e.post(t, "/realtime/v1/"+p, "app.test", rtSecret, body)
			want := 200
			if p == "_lease" {
				want = 400
				if !strings.Contains(out, "unsupported contract version") {
					t.Errorf("%s %s: want version error proving host passed, got %d %s", p, host, code, out)
				}
			}
			if code != want {
				t.Errorf("%s host %q = %d %s, want %d", p, host, code, out, want)
			}
		}
	}
}

func TestNoSecretSenderCountsUnauthorizedOnce(t *testing.T) {
	e := newRTEnv(t, nil)
	before := sendErrors("unauthorized")
	_, err := e.rd.Engine.Route(engine.WithHost(context.Background(), "app.test"), "", []engine.RoutedMsg{{
		Event: "broadcast", Data: []byte(`{}`),
		To: []engine.Target{{Recipient: realtime.Recipient{Conn: "c", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "other", URL: "http://other:1/realtime/v1/_send"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := sendErrors("unauthorized"); got != before+1 {
		t.Errorf("unauthorized send errors = %d, want %d", got, before+1)
	}
}

func sendErrors(reason string) int {
	var sb strings.Builder
	realtime.Default.WriteProm(&sb)
	for _, l := range strings.Split(sb.String(), "\n") {
		if strings.HasPrefix(l, `instancez_realtime_send_errors_total{reason="`+reason+`"}`) {
			var n int
			_, _ = fmt.Sscanf(l[strings.LastIndex(l, " ")+1:], "%d", &n)
			return n
		}
	}
	return 0
}

func TestLeasesStopOnShutdownEvenBeforeStart(t *testing.T) {
	e := newRTEnv(t, nil)
	e.srv.beginLeases()
	if e.srv.stopLeases == nil {
		t.Fatal("leases not started")
	}
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.srv.stopLeases != nil {
		t.Error("leases still running after Shutdown")
	}
	e2 := newRTEnv(t, nil)
	if err := e2.srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	e2.srv.beginLeases()
	if e2.srv.stopLeases != nil {
		t.Error("leases started after Shutdown")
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

func respondLog(t *testing.T, reqCtx context.Context, err error) (code int, logs string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/realtime/v1/_events", nil).WithContext(reqCtx)
	var buf bytes.Buffer
	respond(c, slog.New(slog.NewTextHandler(&buf, nil)), "event", "localhost", nil, err)
	return w.Code, buf.String()
}

func TestRespondClientGoneIsNotWarned(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dbErr := &domain.DatabaseError{Op: "tx_exec", Err: context.Canceled}
	code, logs := respondLog(t, ctx, dbErr)
	if code != http.StatusInternalServerError {
		t.Fatalf("code = %d", code)
	}
	if strings.Contains(logs, "level=WARN") {
		t.Fatalf("canceled request logged a warning: %s", logs)
	}
}

func TestRespondEngineErrorStillWarns(t *testing.T) {
	dbErr := &domain.DatabaseError{Op: "tx_exec", Err: fmt.Errorf("boom")}
	code, logs := respondLog(t, context.Background(), dbErr)
	if code != http.StatusInternalServerError || !strings.Contains(logs, "level=WARN") {
		t.Fatalf("code=%d logs=%s", code, logs)
	}
}

func newRTFromEnv(getenv func(string) string, db domain.RequestDB, keys *app.JWTKeyManager, cfg func() *domain.Config, logger *slog.Logger) (*RealtimeDeps, error) {
	rs, err := realtime.SettingsFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return NewRealtimeFromEnv(context.Background(), getenv, rs, db, keys, cfg, logger)
}

func TestLeaseIntervalFallsBackOnZeroTTL(t *testing.T) {
	if got := leaseInterval(0); got != realtime.DefaultLeaseTTL/3 {
		t.Fatalf("zero ttl gave %v", got)
	}
	if got := leaseInterval(-time.Second); got != realtime.DefaultLeaseTTL/3 {
		t.Fatalf("negative ttl gave %v", got)
	}
	if got := leaseInterval(30 * time.Second); got != 10*time.Second {
		t.Fatalf("30s ttl gave %v", got)
	}
}

func TestEventsEngineErrorIs500(t *testing.T) {
	db := &stubDB{beginFn: func(context.Context) (domain.Tx, error) { return nil, errors.New("db down") }}
	e := newRTEnvDB(t, db, map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": rtSecret})
	join := `{"v":1,"gateway":{"id":"gw1","boot":"b1","url":"http://gw"},"host":"app.test","conn":"c1","apikey":"inz_publishable_rttest","vsn":"2.0.0","kind":"frame",` +
		`"frame":{"join_ref":"1","ref":"1","topic":"realtime:room","event":"phx_join","payload":{"config":{"private":true}}}}`
	code, body := e.post(t, "/realtime/v1/_events", "app.test", rtSecret, join)
	if code != 500 || body != `{"error":"internal error"}` {
		t.Fatalf("got %d %s", code, body)
	}
}
