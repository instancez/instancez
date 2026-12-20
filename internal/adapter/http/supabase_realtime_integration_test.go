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
	"github.com/instancez/instancez/internal/adapter/postgres"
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
			if _, err := be.owner.Exec(ctx, `TRUNCATE realtime.subscriptions, realtime.gateways, realtime.presence CASCADE`); err != nil {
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
	readable := private + " AND realtime.topic() NOT LIKE 'nopresr:%'"
	writable := private + " AND realtime.topic() NOT LIKE 'ro:%' AND realtime.topic() NOT LIKE 'nopresw:%' AND realtime.topic() NOT LIKE 'wdrop:%'"
	cfg := &domain.Config{
		Version: 1,
		Project: domain.Project{Name: "rtcompat"},
		Server:  domain.Server{MaxLimit: 1000},
		Auth: &domain.Auth{
			JWTExpiry: "1h", AllowAnonymous: &allowAnon,
			Email: &domain.AuthEmail{VerifyEmail: false},
		},
		Realtime: &domain.Realtime{Limits: domain.RealtimeLimits{MaxChangesPerTx: intPtr(5)}, Policies: []domain.RealtimePolicy{
			{Operations: []string{"select"}, Using: readable},
			{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "auth.uid() is not null AND realtime.topic() LIKE 'nopresr:%'"},
			{Operations: []string{"insert"}, WithCheck: writable},
			{Operations: []string{"insert"}, Extensions: []string{"broadcast"}, WithCheck: "auth.uid() is not null AND realtime.topic() LIKE 'nopresw:%'"},
			{Operations: []string{"insert"}, Extensions: []string{"presence"}, WithCheck: "realtime.topic() LIKE 'wdrop:%' AND auth.uid() = '00000000-0000-0000-0000-0000000000aa'::uuid"},
			{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "realtime.topic() LIKE 'vault:%'"},
		}},
		Tables: map[string]domain.Table{
			"rt_items": {
				Realtime:   &domain.TableRealtime{},
				RLSEnabled: boolPtr(true),
				Fields: []domain.Field{
					{Name: "id", Type: "bigserial", PrimaryKey: true},
					{Name: "title", Type: "text"},
					{Name: "owner_id", Type: "uuid"},
				},
				RLS: []domain.RLSPolicy{
					{Operations: []string{"select", "update", "delete"}, Using: "owner_id = auth.uid()"},
					{Operations: []string{"insert"}, WithCheck: "owner_id = auth.uid()"},
				},
			},
			"rt_full": {
				Realtime: &domain.TableRealtime{Old: "full"},
				Fields: []domain.Field{
					{Name: "id", Type: "bigserial", PrimaryKey: true},
					{Name: "title", Type: "text"},
					{Name: "n", Type: "integer"},
				},
			},
			"rt_basic": {
				Realtime: &domain.TableRealtime{},
				Fields: []domain.Field{
					{Name: "id", Type: "bigserial", PrimaryKey: true},
					{Name: "title", Type: "text"},
				},
			},
			"rt_bc": {
				Realtime: &domain.TableRealtime{},
				Fields: []domain.Field{
					{Name: "id", Type: "bigserial", PrimaryKey: true},
					{Name: "note", Type: "text"},
				},
			},
			"rt_nopk": {
				Realtime: &domain.TableRealtime{},
				Fields:   []domain.Field{{Name: "title", Type: "text"}},
			},
			"rt_plain": {Fields: []domain.Field{
				{Name: "id", Type: "bigserial", PrimaryKey: true},
				{Name: "title", Type: "text"},
			}},
			"rt_types": {
				Realtime: &domain.TableRealtime{},
				Fields: []domain.Field{
					{Name: "id", Type: "bigint", PrimaryKey: true},
					{Name: "big", Type: "bigint"},
					{Name: "num", Type: "numeric"},
					{Name: "flag", Type: "boolean"},
					{Name: "uid", Type: "uuid"},
					{Name: "ts", Type: "timestamptz"},
					{Name: "doc", Type: "jsonb"},
					{Name: "tags", Type: "text[]"},
					{Name: "nothing", Type: "text"},
				},
			},
		},
		RPC: map[string]domain.Function{
			"rt_add_full": {
				Language: "plpgsql", Security: "invoker", Volatility: "volatile",
				Args:    []domain.FuncArg{{Name: "p_title", Type: "text"}},
				Returns: domain.FuncReturn{Type: "void"},
				Body:    "BEGIN INSERT INTO rt_full (title) VALUES (p_title); END;",
			},
			"rt_announce": {
				Language: "plpgsql", Security: "invoker", Volatility: "volatile",
				Args:    []domain.FuncArg{{Name: "p_topic", Type: "text"}, {Name: "p_event", Type: "text"}, {Name: "p_body", Type: "jsonb"}},
				Returns: domain.FuncReturn{Type: "void"},
				Body:    "BEGIN PERFORM realtime.send(p_body, p_event, p_topic, true); END;",
			},
			"rt_announce_bin": {
				Language: "plpgsql", Security: "invoker", Volatility: "volatile",
				Args:    []domain.FuncArg{{Name: "p_topic", Type: "text"}, {Name: "p_event", Type: "text"}, {Name: "p_hex", Type: "text"}},
				Returns: domain.FuncReturn{Type: "void"},
				Body:    "BEGIN PERFORM realtime.send_binary(decode(p_hex, 'hex'), p_event, p_topic, true); END;",
			},
		},
	}
	if err := app.NewMigrator(owner.Database).Apply(ctx, cfg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := owner.Exec(ctx, `CREATE OR REPLACE FUNCTION rt_bc_fanout() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM realtime.broadcast_changes('bc-changes', TG_OP, TG_OP, TG_TABLE_NAME, TG_TABLE_SCHEMA, NEW, OLD, TG_LEVEL);
  RETURN NULL;
END $$;
CREATE TRIGGER rt_bc_fanout AFTER INSERT OR UPDATE OR DELETE ON rt_bc FOR EACH ROW EXECUTE FUNCTION rt_bc_fanout();`); err != nil {
		t.Fatalf("rt_bc trigger: %v", err)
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

// start boots serve (and the gateway when asked) and returns the single base URL clients use.
func (be *rtBackend) start(t *testing.T, mode string) string {
	t.Helper()
	env := map[string]string{}
	switch mode {
	case "disabled":
		env["INSTANCEZ_REALTIME_ENABLED"] = "false"
	case "gateway":
		return be.startGateway(t, env)
	}
	return be.serve(t, env)
}

// serve starts the instancez handler and returns its URL.
func (be *rtBackend) serve(t *testing.T, env map[string]string) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	env["INSTANCEZ_REALTIME_ADVERTISE_URL"] = "http://" + ts.Listener.Addr().String()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	rs, err := realtime.SettingsFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	rtDB, err := postgres.NewRealtime(context.Background(), be.req, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rtDB.Close() })
	rd, err := instancezhttp.NewRealtimeFromEnv(context.Background(), func(k string) string { return env[k] }, rs, rtDB, be.keys, func() *domain.Config { return be.cfg }, logger)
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

// startGateway retries on a fresh port when another process grabbed the picked one first.
func (be *rtBackend) startGateway(t *testing.T, env map[string]string) string {
	t.Helper()
	secret, err := realtime.DeriveHostSecret(gatewayMasterSecret, "localhost")
	if err != nil {
		t.Fatal(err)
	}
	bin := buildInz(t)
	env["INSTANCEZ_REALTIME_GATEWAY_SECRET"] = secret
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		gwLn, gwPort := mustListen(t)
		_ = gwLn.Close()
		env["INSTANCEZ_REALTIME_GATEWAY_URL"] = "http://localhost:" + gwPort
		serveURL := be.serve(t, env)
		if lastErr = runGateway(t, bin, gwPort, serveURL); lastErr != nil {
			t.Logf("gateway attempt %d on port %s: %v", attempt+1, gwPort, lastErr)
			continue
		}
		front, frontPort := mustListen(t)
		proxy(t, front, serveURL, "http://127.0.0.1:"+gwPort)
		return "http://localhost:" + frontPort
	}
	t.Fatalf("gateway never became ready: %v", lastErr)
	return ""
}

func buildInz(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "inz")
	build := exec.Command("go", "build", "-o", bin, "../../../cmd/inz")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("go build inz: %v", err)
	}
	return bin
}

// runGateway starts the gateway and returns an error if it exits before answering /ready.
func runGateway(t *testing.T, bin, port, serveURL string) error {
	t.Helper()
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
		return err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return fmt.Errorf("gateway exited before ready")
		default:
		}
		if resp, err := http.Get("http://127.0.0.1:" + port + "/ready"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("gateway not ready in 15s")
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

func boolPtr(b bool) *bool { return &b }

func intPtr(i int) *int { return &i }
