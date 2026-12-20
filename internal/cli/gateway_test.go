package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/instancez/instancez/internal/realtime"
)

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func baseGatewayEnv() map[string]string {
	return map[string]string{
		"INSTANCEZ_GATEWAY_UPSTREAM":      "http://serve:3000",
		"INSTANCEZ_GATEWAY_MASTER_SECRET": "master-secret",
	}
}

func resolve(t *testing.T, env map[string]string, f gatewayFlags) (gatewayConfig, error) {
	t.Helper()
	if f.advertise == "" {
		f.advertise = "http://10.0.0.1:4001"
	}
	return resolveGatewayConfig(envMap(env), f)
}

func TestGatewayConfigDefaults(t *testing.T) {
	cfg, err := resolve(t, baseGatewayEnv(), gatewayFlags{id: "gw-1"})
	require.NoError(t, err)
	assert.Equal(t, 4001, cfg.port)
	assert.Equal(t, "gw-1", cfg.id)
	assert.Equal(t, 30*time.Second, cfg.forwardTimeout)
	assert.Equal(t, 20000, cfg.maxConns)
	assert.Equal(t, 0, cfg.maxConnsPerHost)
	assert.Equal(t, 60*time.Second, cfg.drain)
	assert.Equal(t, "http://10.0.0.1:4001/send", cfg.sendURL())
	assert.True(t, cfg.hosts.Allow("anything.example.com"), "fixed upstream with no allowlist is open")
	assert.False(t, cfg.hosts.Allow("127.0.0.1"))
}

func TestGatewayConfigFlagsBeatEnv(t *testing.T) {
	env := baseGatewayEnv()
	env["PORT"] = "5000"
	env["INSTANCEZ_GATEWAY_ID"] = "from-env"
	env["INSTANCEZ_GATEWAY_ADVERTISE_URL"] = "http://env:1"
	cfg, err := resolveGatewayConfig(envMap(env), gatewayFlags{})
	require.NoError(t, err)
	assert.Equal(t, 5000, cfg.port)
	assert.Equal(t, "from-env", cfg.id)
	assert.Equal(t, "http://env:1/send", cfg.sendURL())

	cfg, err = resolveGatewayConfig(envMap(env), gatewayFlags{port: 6000, id: "flag", upstream: "https://flag.example.com", advertise: "https://adv.example.com/"})
	require.NoError(t, err)
	assert.Equal(t, 6000, cfg.port)
	assert.Equal(t, "flag", cfg.id)
	assert.Equal(t, "https://flag.example.com", cfg.upstream)
	assert.Equal(t, "https://adv.example.com/send", cfg.sendURL())
}

func TestStartupRefusesHostUpstreamWithoutAllowlist(t *testing.T) {
	with := func(kv ...string) map[string]string {
		env := baseGatewayEnv()
		for i := 0; i < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		return env
	}
	bad := map[string]map[string]string{
		"placeholder no allowlist":  with("INSTANCEZ_GATEWAY_UPSTREAM", "http://{host}.svc:3000"),
		"forward host no allowlist": with("INSTANCEZ_GATEWAY_FORWARD_HOST", "true"),
		"single host not enough":    with("INSTANCEZ_GATEWAY_FORWARD_HOST", "true", "INSTANCEZ_GATEWAY_SINGLE_HOST", "a.example.com"),
		"blank allowlist entries":   with("INSTANCEZ_GATEWAY_FORWARD_HOST", "true", "INSTANCEZ_GATEWAY_ALLOWED_HOSTS", " , ,"),
		"missing upstream":          with("INSTANCEZ_GATEWAY_UPSTREAM", ""),
		"missing master":            with("INSTANCEZ_GATEWAY_MASTER_SECRET", ""),
		"ftp scheme":                with("INSTANCEZ_GATEWAY_UPSTREAM", "ftp://serve"),
		"no scheme":                 with("INSTANCEZ_GATEWAY_UPSTREAM", "serve:3000"),
		"no host":                   with("INSTANCEZ_GATEWAY_UPSTREAM", "http://"),
		"scheme from placeholder":   with("INSTANCEZ_GATEWAY_UPSTREAM", "{host}://x", "INSTANCEZ_GATEWAY_ALLOWED_HOSTS", "a.example.com"),
		"bad forward host bool":     with("INSTANCEZ_GATEWAY_FORWARD_HOST", "maybe"),
		"bad suffix":                with("INSTANCEZ_GATEWAY_FORWARD_HOST", "true", "INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES", "bad_suffix"),
		"ip in allowed hosts":       with("INSTANCEZ_GATEWAY_FORWARD_HOST", "true", "INSTANCEZ_GATEWAY_ALLOWED_HOSTS", "127.0.0.1"),
		"bad timeout":               with("INSTANCEZ_GATEWAY_FORWARD_TIMEOUT", "soon"),
		"zero timeout":              with("INSTANCEZ_GATEWAY_FORWARD_TIMEOUT", "0s"),
		"negative max conns":        with("INSTANCEZ_GATEWAY_MAX_CONNECTIONS", "-1"),
		"zero max conns":            with("INSTANCEZ_GATEWAY_MAX_CONNECTIONS", "0"),
		"zero per host":             with("INSTANCEZ_GATEWAY_MAX_CONNECTIONS_PER_HOST", "0"),
		"bad per host":              with("INSTANCEZ_GATEWAY_MAX_CONNECTIONS_PER_HOST", "x"),
		"negative drain":            with("INSTANCEZ_GATEWAY_DRAIN_SECONDS", "-5"),
		"bad port env":              with("PORT", "99999"),
	}
	for name, env := range bad {
		_, err := resolveGatewayConfig(envMap(env), gatewayFlags{advertise: "http://10.0.0.1:4001", id: "x"})
		assert.Error(t, err, name)
	}
	good := map[string]map[string]string{
		"placeholder + suffix": with("INSTANCEZ_GATEWAY_UPSTREAM", "http://{host}.svc:3000", "INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES", ".instancez.app"),
		"forward + hosts":      with("INSTANCEZ_GATEWAY_FORWARD_HOST", "TRUE", "INSTANCEZ_GATEWAY_ALLOWED_HOSTS", "app.customer.com"),
		"zero drain":           with("INSTANCEZ_GATEWAY_DRAIN_SECONDS", "0"),
	}
	for name, env := range good {
		_, err := resolveGatewayConfig(envMap(env), gatewayFlags{advertise: "http://10.0.0.1:4001", id: "x"})
		assert.NoError(t, err, name)
	}
}

func TestGatewayConfigBadAdvertise(t *testing.T) {
	for _, adv := range []string{"ftp://x", "10.0.0.1:4001", "http://"} {
		_, err := resolveGatewayConfig(envMap(baseGatewayEnv()), gatewayFlags{advertise: adv, id: "x"})
		assert.Error(t, err, adv)
	}
}

func TestGatewayHostPolicyModes(t *testing.T) {
	env := baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_FORWARD_HOST"] = "true"
	env["INSTANCEZ_GATEWAY_ALLOWED_HOST_SUFFIXES"] = ".instancez.app"
	env["INSTANCEZ_GATEWAY_ALLOWED_HOSTS"] = "app.customer.com"
	cfg, err := resolve(t, env, gatewayFlags{id: "x"})
	require.NoError(t, err)
	for h, want := range map[string]bool{"a.instancez.app": true, "app.customer.com": true, "evil.com": false, "instancez.app.evil.com": false, "127.0.0.1": false} {
		assert.Equal(t, want, cfg.hosts.Allow(h), h)
	}

	env = baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_SINGLE_HOST"] = "only.example.com"
	cfg, err = resolve(t, env, gatewayFlags{id: "x"})
	require.NoError(t, err)
	assert.True(t, cfg.hosts.Allow("only.example.com"))
	assert.False(t, cfg.hosts.Allow("other.example.com"))

	env = baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_ALLOWED_HOSTS"] = "one.example.com"
	cfg, err = resolve(t, env, gatewayFlags{id: "x"})
	require.NoError(t, err)
	assert.True(t, cfg.hosts.Allow("one.example.com"))
	assert.False(t, cfg.hosts.Allow("two.example.com"), "an explicit list must not fall back to open mode")
}

func TestGatewaySecretCmd(t *testing.T) {
	raw, err := os.ReadFile("../realtime/testdata/realtime_secret_vectors.json")
	require.NoError(t, err)
	var vs []struct{ Master, Host, Secret string }
	require.NoError(t, json.Unmarshal(raw, &vs))
	require.NotEmpty(t, vs)
	for _, v := range vs {
		t.Setenv("INSTANCEZ_GATEWAY_MASTER_SECRET", v.Master)
		cmd := newGatewayCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"secret", "--host", v.Host})
		require.NoError(t, cmd.Execute(), v.Host)
		assert.Equal(t, v.Secret+"\n", out.String(), v.Host)
	}
}

func TestGatewaySecretCmdErrors(t *testing.T) {
	run := func(master string, args ...string) error {
		t.Setenv("INSTANCEZ_GATEWAY_MASTER_SECRET", master)
		cmd := newGatewayCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"secret"}, args...))
		return cmd.Execute()
	}
	assert.Error(t, run("", "--host", "a.example.com"), "missing master")
	assert.Error(t, run("m"), "missing --host")
	assert.Error(t, run("m", "--host", ""), "empty host")
	assert.Error(t, run("m", "--host", "127.0.0.1"), "ip host")
	assert.Error(t, run("m", "--host", "bad_host"), "bad host")
}

func TestGatewayCmdHelp(t *testing.T) {
	cmd := newGatewayCmd()
	assert.Equal(t, "Run the realtime WebSocket gateway", cmd.Short)
	assert.NotEmpty(t, cmd.Long)
	for _, f := range []string{"port", "upstream", "advertise-url", "id"} {
		assert.NotNil(t, cmd.Flags().Lookup(f), f)
	}
	assert.Nil(t, cmd.Flags().Lookup("master-secret"), "master secret must never be a flag")
}

func TestGatewayRegisteredInRoot(t *testing.T) {
	found := false
	for _, c := range NewRootCmd().Commands() {
		found = found || c.Name() == "gateway"
	}
	assert.True(t, found)
	assert.True(t, skipsTelemetry("gateway"))
	assert.True(t, skipsTelemetry("gateway secret"))
}

type upstreamSpy struct {
	disconnectDelay time.Duration
	hang            bool
	mu              sync.Mutex
	events          []realtime.Event
	auths           []string
}

func (u *upstreamSpy) handler(w http.ResponseWriter, r *http.Request) {
	var ev realtime.Event
	_ = json.NewDecoder(r.Body).Decode(&ev)
	if ev.Kind == "disconnect" {
		if u.hang {
			<-r.Context().Done()
			return
		}
		time.Sleep(u.disconnectDelay)
	}
	u.mu.Lock()
	u.events = append(u.events, ev)
	u.auths = append(u.auths, r.Header.Get("Authorization"))
	u.mu.Unlock()
	_, _ = w.Write([]byte(`{"v":1}`))
}

func (u *upstreamSpy) reasons() (out []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, e := range u.events {
		if e.Kind == "disconnect" {
			out = append(out, e.Reason)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		require.True(t, time.Now().Before(deadline), "timed out waiting for %s", what)
		time.Sleep(5 * time.Millisecond)
	}
}

func status(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestReadyFlipsOnSIGTERM(t *testing.T) {
	spy := &upstreamSpy{}
	up := httptest.NewServer(http.HandlerFunc(spy.handler))
	defer up.Close()
	env := baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_UPSTREAM"] = up.URL
	env["INSTANCEZ_GATEWAY_FORWARD_HOST"] = "true"
	env["INSTANCEZ_GATEWAY_ALLOWED_HOSTS"] = "gw.example.com"
	env["INSTANCEZ_GATEWAY_DRAIN_SECONDS"] = "30"
	cfg, err := resolveGatewayConfig(envMap(env), gatewayFlags{advertise: "http://127.0.0.1:1", id: "gw-test"})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sigs := make(chan os.Signal, 2)
	done := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { done <- runGateway(context.Background(), cfg, ln, sigs, logger) }()
	base := "http://" + ln.Addr().String()

	waitFor(t, "ready", func() bool { resp, err := http.Get(base + "/ready"); return err == nil && resp.StatusCode == 200 })
	assert.Equal(t, 200, status(t, base+"/live"))

	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, ln.Addr().String())
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://gw.example.com/realtime/v1/websocket?apikey=k", &websocket.DialOptions{HTTPClient: hc})
	require.NoError(t, err)
	defer func() { _ = ws.CloseNow() }()
	closed := make(chan websocket.StatusCode, 1)
	go func() { _, _, err := ws.Read(ctx); closed <- websocket.CloseStatus(err) }()
	waitFor(t, "connect forwarded", func() bool { spy.mu.Lock(); defer spy.mu.Unlock(); return len(spy.events) == 1 })
	spy.mu.Lock()
	assert.Equal(t, "Bearer "+hostSecretFor(t, "master-secret", "gw.example.com"), spy.auths[0])
	assert.Equal(t, "connect", spy.events[0].Kind)
	spy.mu.Unlock()

	sigs <- syscall.SIGTERM
	waitFor(t, "ready flips", func() bool { return status(t, base+"/ready") == 503 })
	assert.Equal(t, 200, status(t, base+"/live"))

	select {
	case code := <-closed:
		assert.Equal(t, websocket.StatusGoingAway, code)
	case <-time.After(5 * time.Second):
		t.Fatal("socket not closed by drain")
	}
	waitFor(t, "disconnect forwarded", func() bool { return len(spy.reasons()) == 1 })
	assert.Equal(t, []string{"drain"}, spy.reasons())

	sigs <- syscall.SIGTERM
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("runGateway did not exit")
	}
}

func hostSecretFor(t *testing.T, master, host string) string {
	t.Helper()
	s, err := realtime.DeriveHostSecret(master, host)
	require.NoError(t, err)
	return s
}

func TestRunGatewayExitsWhenListenerDies(t *testing.T) {
	cfg, err := resolveGatewayConfig(envMap(baseGatewayEnv()), gatewayFlags{advertise: "http://127.0.0.1:1", id: "x"})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_ = ln.Close()
	err = runGateway(context.Background(), cfg, ln, make(chan os.Signal), slog.New(slog.NewTextHandler(io.Discard, nil)))
	assert.Error(t, err)
	assert.False(t, strings.Contains(err.Error(), "master-secret"))
}

func TestGatewayIDFallsBackWhenHostnameUnavailable(t *testing.T) {
	old := hostname
	defer func() { hostname = old }()
	for name, fn := range map[string]func() (string, error){
		"error": func() (string, error) { return "", errors.New("boom") },
		"empty": func() (string, error) { return "", nil },
	} {
		hostname = fn
		cfg, err := resolve(t, baseGatewayEnv(), gatewayFlags{})
		require.NoError(t, err, name)
		assert.True(t, strings.HasPrefix(cfg.id, "gw-") && len(cfg.id) > 10, "%s: %q", name, cfg.id)
	}
	hostname = func() (string, error) { return "pod-1", nil }
	cfg, err := resolve(t, baseGatewayEnv(), gatewayFlags{})
	require.NoError(t, err)
	assert.Equal(t, "pod-1", cfg.id)
}

// startDrainGateway connects one socket, signals twice, and returns how long runGateway took to exit and the disconnects seen by then.
func startDrainGateway(t *testing.T, spy *upstreamSpy) (time.Duration, []string) {
	t.Helper()
	return startDrainGatewayVia(t, spy, false)
}

// startDrainGatewayVia stops the gateway with a canceled parent context instead of signals when viaCtx is set.
func startDrainGatewayVia(t *testing.T, spy *upstreamSpy, viaCtx bool) (time.Duration, []string) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(spy.handler))
	defer up.Close()
	env := baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_UPSTREAM"] = up.URL
	env["INSTANCEZ_GATEWAY_DRAIN_SECONDS"] = "30"
	cfg, err := resolveGatewayConfig(envMap(env), gatewayFlags{advertise: "http://127.0.0.1:1", id: "gw-test"})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sigs := make(chan os.Signal, 2)
	done := make(chan error, 1)
	parent, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		done <- runGateway(parent, cfg, ln, sigs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, ln.Addr().String())
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var ws *websocket.Conn
	waitFor(t, "dial", func() bool {
		ws, _, err = websocket.Dial(ctx, "ws://gw.example.com/realtime/v1/websocket?apikey=k", &websocket.DialOptions{HTTPClient: hc})
		return err == nil
	})
	defer func() { _ = ws.CloseNow() }()
	go func() { _, _, _ = ws.Read(ctx) }()
	start := time.Now()
	if viaCtx {
		stop()
	} else {
		sigs <- syscall.SIGTERM
		sigs <- syscall.SIGTERM
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("runGateway did not exit")
	}
	return time.Since(start), spy.reasons()
}

func TestRegressionDrainWaitsForDisconnectForwards(t *testing.T) {
	spy := &upstreamSpy{disconnectDelay: 200 * time.Millisecond}
	_, seen := startDrainGateway(t, spy)
	assert.Equal(t, []string{"drain"}, seen, "disconnect must be delivered before exit")
}

func TestRegressionDrainSurvivesParentContextCancel(t *testing.T) {
	spy := &upstreamSpy{disconnectDelay: 200 * time.Millisecond}
	_, seen := startDrainGatewayVia(t, spy, true)
	assert.Equal(t, []string{"drain"}, seen, "a canceled parent context must not cut the drain short")
}

func TestDrainBoundedWhenUpstreamHangs(t *testing.T) {
	elapsed, _ := startDrainGateway(t, &upstreamSpy{hang: true})
	assert.Less(t, elapsed, 4*time.Second)
	assert.GreaterOrEqual(t, elapsed, 1500*time.Millisecond, "should have waited for the forward budget")
}

func TestGatewayConfigSocketKnobs(t *testing.T) {
	cfg, err := resolve(t, baseGatewayEnv(), gatewayFlags{id: "gw-1"})
	require.NoError(t, err)
	assert.Equal(t, realtime.GatewaySettings{HeartbeatTimeout: time.Minute, IdleTimeout: 10 * time.Minute, OutboundQueue: 1024}, cfg.socket)

	env := baseGatewayEnv()
	env["INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT"] = "45s"
	env["INSTANCEZ_GATEWAY_IDLE_TIMEOUT"] = "2m"
	env["INSTANCEZ_GATEWAY_OUTBOUND_QUEUE"] = "32"
	cfg, err = resolve(t, env, gatewayFlags{id: "gw-1"})
	require.NoError(t, err)
	assert.Equal(t, realtime.GatewaySettings{HeartbeatTimeout: 45 * time.Second, IdleTimeout: 2 * time.Minute, OutboundQueue: 32}, cfg.socket)

	env["INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT"] = "10s"
	_, err = resolve(t, env, gatewayFlags{id: "gw-1"})
	require.ErrorContains(t, err, "INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT")
}
