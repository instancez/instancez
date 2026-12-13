//go:build integration

package http_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	tc "github.com/testcontainers/testcontainers-go"
	pgcontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/cli"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

const gatewayMasterSecret = "compat-gateway-master"

type rtBackend struct {
	owner       domain.OwnerDB
	req         domain.RequestDB
	keys        *app.JWTKeyManager
	cfg         *domain.Config
	publishable string
	secret      string
}

// TestSupabaseJSRealtimeCompat drives unmodified supabase-js realtime against in-process, gateway and disabled modes.
func TestSupabaseJSRealtimeCompat(t *testing.T) {
	for _, bin := range []string{"node", "npm"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed; skipping supabase-js realtime test", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	be := startRTBackend(t, ctx)
	harnessDir := ensureHarnessDeps(t, ctx)

	for _, mode := range []string{"inprocess", "gateway", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			if _, err := be.owner.Exec(ctx, `TRUNCATE realtime.subscriptions, realtime.gateways CASCADE`); err != nil {
				t.Fatal(err)
			}
			base := be.start(t, mode)
			cmd := exec.CommandContext(ctx, "node", "realtime.mjs")
			cmd.Dir = harnessDir
			cmd.Env = append(os.Environ(),
				"INSTANCEZ_URL="+base,
				"INSTANCEZ_PUBLISHABLE_KEY="+be.publishable,
				"INSTANCEZ_SECRET_KEY="+be.secret,
				"RT_MODE="+mode,
			)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("realtime harness (%s) failed: %v", mode, err)
			}
			if mode != "disabled" {
				be.waitNoSubscriptions(t, ctx)
			}
		})
	}
}

func startRTBackend(t *testing.T, ctx context.Context) *rtBackend {
	t.Helper()
	container, err := pgcontainer.Run(ctx, dbboot.PostgresImage(),
		pgcontainer.WithDatabase("instancez_test"), pgcontainer.WithUsername("instancez"), pgcontainer.WithPassword("instancez"),
		tc.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dbURL, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	owner, req, err := dbboot.Bootstrap(ctx, dbURL, domain.PoolConfig{Max: 8, Min: 1})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	t.Cleanup(func() { owner.Close(); req.Close() })

	allowAnon := true
	private := "auth.uid() is not null AND realtime.topic() <> 'denied'"
	cfg := &domain.Config{
		Version: 1,
		Project: domain.Project{Name: "rtcompat"},
		Server:  domain.Server{MaxLimit: 1000},
		Auth: &domain.Auth{
			JWTExpiry: "1h", AllowAnonymous: &allowAnon,
			Email: &domain.AuthEmail{VerifyEmail: false},
		},
		Realtime: &domain.Realtime{Policies: []domain.RealtimePolicy{
			{Operations: []string{"select"}, Using: private},
			{Operations: []string{"insert"}, WithCheck: private},
		}},
		Tables: map[string]domain.Table{
			"rt_items": {Fields: []domain.Field{
				{Name: "id", Type: "bigserial", PrimaryKey: true},
				{Name: "title", Type: "text"},
			}},
		},
	}
	if err := app.NewMigrator(owner.Database).Apply(ctx, cfg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	keys := app.NewJWTKeyManager(owner.Database)
	if _, err := keys.Active(ctx); err != nil {
		t.Fatalf("jwt key: %v", err)
	}
	nonce := fmt.Sprintf("%d", time.Now().UnixNano())
	be := &rtBackend{owner: owner, req: req, keys: keys, cfg: cfg, publishable: "inz_publishable_" + nonce, secret: "inz_secret_" + nonce}
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", be.publishable)
	t.Setenv("INSTANCEZ_SECRET_KEY", be.secret)
	return be
}

func ensureHarnessDeps(t *testing.T, ctx context.Context) string {
	t.Helper()
	dir, err := filepath.Abs("../../../test/integration/supabase-js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); os.IsNotExist(err) {
		install := exec.CommandContext(ctx, "npm", "install", "--no-audit", "--no-fund", "--loglevel=error")
		install.Dir, install.Stdout, install.Stderr = dir, os.Stderr, os.Stderr
		if err := install.Run(); err != nil {
			t.Fatalf("npm install: %v", err)
		}
	}
	return dir
}

// start boots serve (and the gateway when asked) and returns the single base URL clients use.
func (be *rtBackend) start(t *testing.T, mode string) string {
	t.Helper()
	env := map[string]string{}
	switch mode {
	case "disabled":
		env["INSTANCEZ_REALTIME_ENABLED"] = "false"
	case "gateway":
		secret, err := realtime.DeriveHostSecret(gatewayMasterSecret, "localhost")
		if err != nil {
			t.Fatal(err)
		}
		gwLn, gwPort := mustListen(t)
		_ = gwLn.Close()
		env["INSTANCEZ_REALTIME_GATEWAY_URL"] = "http://localhost:" + gwPort
		env["INSTANCEZ_REALTIME_GATEWAY_SECRET"] = secret
		serveURL := be.serve(t, env, nil)
		be.runGateway(t, gwPort, serveURL)
		front, frontPort := mustListen(t)
		proxy(t, front, serveURL, "http://127.0.0.1:"+gwPort)
		return "http://localhost:" + frontPort
	}
	return be.serve(t, env, nil)
}

// serve starts the instancez handler; a non-nil ln is used as its listener.
func (be *rtBackend) serve(t *testing.T, env map[string]string, ln net.Listener) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	if ln != nil {
		_ = ts.Listener.Close()
		ts.Listener = ln
	}
	env["INSTANCEZ_REALTIME_ADVERTISE_URL"] = "http://" + ts.Listener.Addr().String()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	rd, err := instancezhttp.NewRealtimeFromEnv(context.Background(), func(k string) string { return env[k] }, be.req, be.keys, func() *domain.Config { return be.cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := cli.NewLocalStore(filepath.Join(t.TempDir(), "storage"), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := instancezhttp.NewServer(instancezhttp.ServerDeps{
		Config: be.cfg, DB: be.req, OwnerDB: be.owner, Logger: logger, DashboardMode: instancezhttp.DashboardDisabled,
		JWTKeys: be.keys, Storage: storage, Realtime: rd,
	})
	ts.Config.Handler = be.withMint(srv.Handler())
	ts.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return ts.URL
}

// withMint adds a test-only token minter so the harness can get short-lived and expired JWTs.
func (be *rtBackend) withMint(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", next)
	mux.HandleFunc("/__test/mint", func(w http.ResponseWriter, r *http.Request) {
		ttl, err := strconv.Atoi(r.URL.Query().Get("ttl"))
		sub := r.URL.Query().Get("sub")
		key, kerr := be.keys.Active(r.Context())
		if err != nil || sub == "" || kerr != nil {
			http.Error(w, "bad mint request", http.StatusBadRequest)
			return
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"sub": sub, "role": "authenticated", "exp": time.Now().Add(time.Duration(ttl) * time.Second).Unix(),
		})
		tok.Header["kid"] = key.KID
		signed, err := tok.SignedString(key.PrivateKey)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, signed)
	})
	return mux
}

func (be *rtBackend) runGateway(t *testing.T, port, serveURL string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "inz")
	build := exec.Command("go", "build", "-o", bin, "../../../cmd/inz")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("go build inz: %v", err)
	}
	cmd := exec.Command(bin, "gateway")
	cmd.Env = append(os.Environ(),
		"PORT="+port,
		"INSTANCEZ_GATEWAY_ID=compat-gw",
		"INSTANCEZ_GATEWAY_UPSTREAM="+serveURL,
		"INSTANCEZ_GATEWAY_MASTER_SECRET="+gatewayMasterSecret,
		"INSTANCEZ_GATEWAY_FORWARD_HOST=true",
		"INSTANCEZ_GATEWAY_ALLOWED_HOSTS=localhost",
		"INSTANCEZ_GATEWAY_ADVERTISE_URL=http://localhost:"+port,
		"INSTANCEZ_GATEWAY_DRAIN_SECONDS=0",
	)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start gateway: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://127.0.0.1:" + port + "/ready")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway not ready: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// proxy fronts serve and the gateway on one origin, routing only the realtime websocket to the gateway.
func proxy(t *testing.T, ln net.Listener, serveURL, gatewayURL string) {
	t.Helper()
	serveRP := httputil.NewSingleHostReverseProxy(mustParse(t, serveURL))
	gwRP := httputil.NewSingleHostReverseProxy(mustParse(t, gatewayURL))
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/realtime/v1/websocket") {
			gwRP.ServeHTTP(w, r)
			return
		}
		serveRP.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func (be *rtBackend) waitNoSubscriptions(t *testing.T, ctx context.Context) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var n any
	for time.Now().Before(deadline) {
		rows, err := be.owner.Query(ctx, `SELECT count(*) AS n FROM realtime.subscriptions`)
		if err == nil && len(rows) == 1 {
			if n = rows[0]["n"]; n == int64(0) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("subscriptions left behind after harness: %v", n)
}

func mustListen(t *testing.T) (net.Listener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return ln, port
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

