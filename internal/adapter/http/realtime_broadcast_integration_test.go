//go:build integration

package http

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type bcLive struct {
	ts    *httptest.Server
	owner domain.OwnerDB
	km    *app.JWTKeyManager
}

func startBcLive(t *testing.T, public bool) *bcLive {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", bcPK)
	t.Setenv("INSTANCEZ_SECRET_KEY", bcSK)
	owner, req := dbboot.StartContainer(t)
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{PublicChannels: &public, Policies: []domain.RealtimePolicy{
		{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "realtime.topic() like 'room%'"},
		{Operations: []string{"insert"}, Extensions: []string{"broadcast"}, WithCheck: "realtime.topic() = 'room'"},
		{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "realtime.topic() = 'room'"},
	}}}
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	km := stubKeys(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewUnstartedServer(nil)
	env := map[string]string{"INSTANCEZ_REALTIME_ADVERTISE_URL": "http://" + ts.Listener.Addr().String()}
	rd, err := NewRealtimeFromEnv(context.Background(), func(k string) string { return env[k] }, req, km, func() *domain.Config { return cfg }, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerDeps{Config: cfg, DB: req, OwnerDB: owner, Logger: logger, DashboardMode: DashboardDisabled, JWTKeys: km, Realtime: rd})
	ts.Config.Handler = srv.Handler()
	ts.Start()
	srv.beginLeases()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return &bcLive{ts: ts, owner: owner, km: km}
}

func (l *bcLive) token(t *testing.T) string {
	return signToken(t, l.km, jwt.MapClaims{"sub": "11111111-1111-1111-1111-111111111111", "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()})
}

func (l *bcLive) subscribe(t *testing.T, topic string, private bool) *websocket.Conn {
	t.Helper()
	ws, _, err := dialWS(t, l.ts, "app.test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	join := `{"topic":"realtime:` + topic + `","event":"phx_join","payload":{"config":{"private":` + map[bool]string{true: "true", false: "false"}[private] + `},"access_token":"` + l.token(t) + `"},"ref":"1","join_ref":"1"}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(join)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := ws.Read(ctx); err != nil || !strings.Contains(string(msg), `"status":"ok"`) {
		t.Fatalf("join %s: %s err %v", topic, msg, err)
	}
	return ws
}

func (l *bcLive) post(t *testing.T, path, ctype, body string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, l.ts.URL+path, strings.NewReader(body))
	req.Host = "app.test"
	req.Header.Set("Content-Type", ctype)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A timed-out read closes the conn, so negative checks need their own subscriber.
func next(t *testing.T, ws *websocket.Conn, wait time.Duration) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, msg, err := ws.Read(ctx)
	return string(msg), err == nil
}

func TestBroadcastRESTDeliversAndAuthorizes(t *testing.T) {
	l := startBcLive(t, true)
	user := map[string]string{"apikey": bcPK, "Authorization": "Bearer " + l.token(t)}
	room := l.subscribe(t, "room", true)
	other := l.subscribe(t, "roomx", true)
	deniedBatch := l.subscribe(t, "roomx", true)
	deniedAnon := l.subscribe(t, "roomx", true)
	pub := l.subscribe(t, "lobby", false)

	t.Run("batch delivers payload verbatim to the private subscriber", func(t *testing.T) {
		body := `{"messages":[{"topic":"room","event":"typing","payload":{ "u" : "a" },"private":true}]}`
		if code, b := l.post(t, bcAPI, "application/json", body, user); code != 202 {
			t.Fatalf("%d %s", code, b)
		}
		msg, ok := next(t, room, 3*time.Second)
		if !ok || !strings.Contains(msg, `"event":"typing"`) || !strings.Contains(msg, `{ "u" : "a" }`) {
			t.Fatalf("got %s ok=%v", msg, ok)
		}
	})
	t.Run("batch private write denied is 202 and delivers nothing", func(t *testing.T) {
		body := `{"messages":[{"topic":"roomx","event":"nope","payload":{},"private":true}]}`
		if code, _ := l.post(t, bcAPI, "application/json", body, user); code != 202 {
			t.Fatalf("code %d", code)
		}
		if msg, ok := next(t, deniedBatch, 500*time.Millisecond); ok {
			t.Fatalf("denied message delivered: %s", msg)
		}
	})
	t.Run("anon cannot write a private channel", func(t *testing.T) {
		code, body := l.post(t, bcAPI+"/roomx/events/x?private=true", "application/json", `{}`, map[string]string{"apikey": bcPK})
		if code != 403 || body != `{"message":"Unauthorized"}` {
			t.Fatalf("%d %s", code, body)
		}
		if msg, ok := next(t, deniedAnon, 500*time.Millisecond); ok {
			t.Fatalf("anon write delivered: %s", msg)
		}
	})
	t.Run("single public delivers to a public subscriber", func(t *testing.T) {
		if code, b := l.post(t, bcAPI+"/lobby/events/hi", "application/json", `{"n":1}`, map[string]string{"apikey": bcPK}); code != 202 {
			t.Fatalf("%d %s", code, b)
		}
		if msg, ok := next(t, pub, 3*time.Second); !ok || !strings.Contains(msg, `"event":"hi"`) {
			t.Fatalf("got %s ok=%v", msg, ok)
		}
	})
	t.Run("single binary is accepted", func(t *testing.T) {
		if code, b := l.post(t, bcAPI+"/lobby/events/bin", "application/octet-stream", "\x00\x01", map[string]string{"apikey": bcPK}); code != 202 {
			t.Fatalf("%d %s", code, b)
		}
	})
	t.Run("persist stores with ttl and delivers with meta id", func(t *testing.T) {
		if code, b := l.post(t, bcAPI+"/room/events/saved?private=true&persist%5Bttl%5D=120", "application/json", `{"k":"v"}`, user); code != 202 {
			t.Fatalf("%d %s", code, b)
		}
		msg, ok := next(t, room, 3*time.Second)
		if !ok || !strings.Contains(msg, `"event":"saved"`) {
			t.Fatalf("got %s ok=%v", msg, ok)
		}
		rows, err := l.owner.Query(context.Background(), `SELECT extract(epoch FROM expires_at - inserted_at)::int AS ttl, private, event FROM realtime.messages WHERE event = 'saved'`)
		if err != nil || len(rows) != 1 || rows[0]["ttl"] != int32(120) && rows[0]["ttl"] != int64(120) {
			t.Fatalf("rows %v err %v", rows, err)
		}
	})
	t.Run("persist without permission delivers but stores nothing", func(t *testing.T) {
		if code, _ := l.post(t, bcAPI+"/lobby/events/nostore?persist=true", "application/json", `{}`, user); code != 202 {
			t.Fatalf("code %d", code)
		}
		rows, _ := l.owner.Query(context.Background(), `SELECT 1 FROM realtime.messages WHERE event = 'nostore'`)
		if len(rows) != 0 {
			t.Fatalf("stored %v", rows)
		}
	})
	t.Run("secret key bypasses policies", func(t *testing.T) {
		body := `{"messages":[{"topic":"roomx","event":"admin","payload":{},"private":true}]}`
		if code, _ := l.post(t, bcAPI, "application/json", body, map[string]string{"apikey": bcSK}); code != 202 {
			t.Fatalf("code %d", code)
		}
		if msg, ok := next(t, other, 3*time.Second); !ok || !strings.Contains(msg, `"event":"admin"`) {
			t.Fatalf("got %s ok=%v", msg, ok)
		}
	})
}

func TestBroadcastRESTPublicChannelsOff(t *testing.T) {
	l := startBcLive(t, false)
	code, body := l.post(t, bcAPI, "application/json", `{"messages":[{"topic":"lobby","event":"e","payload":{}}]}`, map[string]string{"apikey": bcPK})
	if code != 403 || !strings.Contains(body, "only allows private channels") {
		t.Fatalf("%d %s", code, body)
	}
}
