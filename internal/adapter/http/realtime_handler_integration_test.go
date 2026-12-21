//go:build integration

package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type replica struct {
	rd  *RealtimeDeps
	ts  *httptest.Server
	srv *Server
}

func startReplica(t *testing.T, owner domain.OwnerDB, req domain.RequestDB, km *app.JWTKeyManager, secret string) *replica {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{}}
	ts := httptest.NewUnstartedServer(nil)
	env := map[string]string{
		"INSTANCEZ_REALTIME_GATEWAY_SECRET": secret,
		"INSTANCEZ_REALTIME_ADVERTISE_URL":  "http://" + ts.Listener.Addr().String(),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rd, err := newRTFromEnv(func(k string) string { return env[k] }, req, km, func() *domain.Config { return cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerDeps{Config: cfg, DB: req, OwnerDB: owner, Logger: logger, DashboardMode: DashboardDisabled, JWTKeys: km, Realtime: rd})
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return &replica{rd: rd, ts: ts, srv: srv}
}

func TestTwoServeReplicasInProcessCrossDelivery(t *testing.T) {
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_rttest")
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_rttest")
	owner, req := dbboot.StartContainer(t)
	if err := app.NewMigrator(owner).Apply(context.Background(), &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{}}); err != nil {
		t.Fatal(err)
	}
	km := stubKeys(t)

	cases := []struct {
		name          string
		secretA       string
		secretB       string
		wantDelivered bool
	}{
		{"shared secret delivers", rtSecret, rtSecret, true},
		{"mismatched secret is refused", "other-secret", rtSecret, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := owner.Exec(context.Background(), `TRUNCATE realtime.subscriptions, realtime.gateways CASCADE`); err != nil {
				t.Fatal(err)
			}
			a := startReplica(t, owner, req, km, tc.secretA)
			b := startReplica(t, owner, req, km, tc.secretB)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			ws, _, err := dialWS(t, b.ts, "app.test")
			if err != nil {
				t.Fatalf("dial B: %v", err)
			}
			defer func() { _ = ws.CloseNow() }()
			join := `{"topic":"realtime:room","event":"phx_join","payload":{"config":{}},"ref":"1","join_ref":"1"}`
			if err := ws.Write(ctx, websocket.MessageText, []byte(join)); err != nil {
				t.Fatal(err)
			}
			if _, msg, err := ws.Read(ctx); err != nil || !strings.Contains(string(msg), `"status":"ok"`) {
				t.Fatalf("join reply %s err %v", msg, err)
			}

			rows, err := owner.Query(ctx, `SELECT s.conn_id, g.id AS gw, g.url FROM realtime.subscriptions s JOIN realtime.gateways g ON g.id = s.gateway_id`)
			if err != nil || len(rows) != 1 {
				t.Fatalf("subscription rows %v err %v", rows, err)
			}
			rc := rows[0]
			data, _ := json.Marshal(map[string]any{"event": "hello", "payload": map[string]any{"n": 1}, "type": "broadcast"})
			before := sendErrors("unauthorized")
			_, err = a.rd.Engine.Route(engine.WithHost(ctx, "app.test"), "", []engine.RoutedMsg{{
				Event: "broadcast", Data: data,
				To: []engine.Target{{
					Recipient: realtime.Recipient{Conn: fmt.Sprint(rc["conn_id"]), Topic: "realtime:room", JoinRef: "1"},
					GatewayID: fmt.Sprint(rc["gw"]), URL: fmt.Sprint(rc["url"]),
				}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
			defer rcancel()
			_, msg, err := ws.Read(rctx)
			if tc.wantDelivered {
				if err != nil || !strings.Contains(string(msg), `"hello"`) {
					t.Fatalf("frame from A not delivered on B: %s err %v", msg, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("frame delivered despite wrong secret: %s", msg)
			}
			if sendErrors("unauthorized") != before+1 {
				t.Errorf("unauthorized send errors did not increase")
			}
		})
	}
}

func TestRealtimeAndRESTPoolsDoNotStarve(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_rttest")
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_starve")
	ctx := context.Background()
	owner, base := dbboot.StartContainer(t)
	public := true
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{PublicChannels: &public},
		Tables: map[string]domain.Table{"items": {Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}}}}}
	if err := app.NewMigrator(owner).Apply(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	restDB, err := postgres.NewRealtime(ctx, base, 2)
	if err != nil {
		t.Fatal(err)
	}
	rtDB, err := postgres.NewRealtime(ctx, base, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restDB.Close(); _ = rtDB.Close() })

	km := stubKeys(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewUnstartedServer(nil)
	env := map[string]string{"INSTANCEZ_REALTIME_ADVERTISE_URL": "http://" + ts.Listener.Addr().String()}
	rd, err := newRTFromEnv(func(k string) string { return env[k] }, rtDB, km, func() *domain.Config { return cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerDeps{Config: cfg, DB: restDB, OwnerDB: owner, Logger: logger, DevMode: true, JWTKeys: km, Realtime: rd})
	ts.Config.Handler = srv.Handler()
	ts.Start()
	srv.beginLeases()
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		ts.Close()
	})

	hold := func(db domain.RequestDB) (release func()) {
		var txs []domain.Tx
		for range 2 {
			tx, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "select 1"); err != nil {
				t.Fatal(err)
			}
			txs = append(txs, tx)
		}
		release = func() {
			for _, tx := range txs {
				_ = tx.Rollback(ctx)
			}
		}
		t.Cleanup(release)
		return release
	}
	rest := func() int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/rest/v1/items", nil)
		req.Header.Set("apikey", "inz_secret_starve")
		cl := &http.Client{Timeout: time.Second}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatalf("rest: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	join := func() {
		ws, _, err := dialWS(t, ts, "app.test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ws.CloseNow() }()
		jctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := ws.Write(jctx, websocket.MessageText, []byte(`{"topic":"realtime:room","event":"phx_join","payload":{"config":{}},"ref":"1","join_ref":"1"}`)); err != nil {
			t.Fatal(err)
		}
		if _, msg, err := ws.Read(jctx); err != nil || !strings.Contains(string(msg), `"status":"ok"`) {
			t.Fatalf("join: %s err %v", msg, err)
		}
	}

	if c := rest(); c != 200 {
		t.Fatalf("baseline rest = %d", c)
	}
	release := hold(rtDB)
	if c := rest(); c != 200 {
		t.Fatalf("rest with realtime pool exhausted = %d", c)
	}
	release()
	hold(restDB)
	join()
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
