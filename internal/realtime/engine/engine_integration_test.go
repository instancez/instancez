//go:build integration

package engine

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type itEnv struct {
	t      testing.TB
	owner  domain.OwnerDB
	req    domain.RequestDB
	km     *app.JWTKeyManager
	sender *fakeSender
}

func itSetup(t *testing.T, policies ...domain.RealtimePolicy) *itEnv {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	return itSetupWith(t, owner, req, policies...)
}

func itSetupPool(t *testing.T, poolMax int, policies ...domain.RealtimePolicy) *itEnv {
	t.Helper()
	owner, req, err := dbboot.Bootstrap(context.Background(), dbboot.StartRawContainer(t), domain.PoolConfig{Max: poolMax, Min: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close(); _ = req.Close() })
	return itSetupSized(t, owner, req, poolMax, policies...)
}

// realtimePool wraps base in the production realtime pool so tests run in Exec mode.
func realtimePool(t testing.TB, base domain.RequestDB, n int) domain.RequestDB {
	t.Helper()
	rt, err := postgres.NewRealtime(context.Background(), base, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

func itSetupWith(t testing.TB, owner domain.OwnerDB, req domain.RequestDB, policies ...domain.RealtimePolicy) *itEnv {
	return itSetupSized(t, owner, req, 4, policies...)
}

func itSetupSized(t testing.TB, owner domain.OwnerDB, req domain.RequestDB, poolMax int, policies ...domain.RealtimePolicy) *itEnv {
	t.Helper()
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", testPK)
	t.Setenv("INSTANCEZ_SECRET_KEY", testSK)
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Policies: policies}}
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	km, err := app.NewInMemoryJWTKeyManager("k1", testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return &itEnv{t: t, owner: owner, req: realtimePool(t, req, poolMax), km: km, sender: &fakeSender{}}
}

func (e *itEnv) engine(gw string, cfg *domain.Config) *Engine { return e.engineOn(gw, cfg, e.req) }

func (e *itEnv) engineOn(gw string, cfg *domain.Config, db domain.RequestDB) *Engine {
	if cfg == nil {
		cfg = &domain.Config{Version: 1}
	}
	return New(Deps{
		DB: db, Keys: e.km, Config: func() *domain.Config { return cfg },
		Local: realtime.GatewayRef{ID: gw}, LocalSender: e.sender, Remote: e.sender,
	})
}

func (e *itEnv) token(claims jwt.MapClaims) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(testKey(e.t))
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *itEnv) user(sub string, extra jwt.MapClaims) string {
	c := jwt.MapClaims{"sub": sub, "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return e.token(c)
}

func (e *itEnv) rows(sql string, args ...any) []map[string]any {
	e.t.Helper()
	rows, err := e.owner.Query(context.Background(), sql, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func (e *itEnv) count(sql string, args ...any) int {
	e.t.Helper()
	return int(e.rows(sql, args...)[0]["n"].(int64))
}

func itEvent(eng *Engine, gw, conn, event, topic, joinRef, ref string, payload any, apikey string) (realtime.Result, error) {
	ev := frameEv("frame", apikey, event, topic, joinRef, ref, payload)
	ev.Conn = conn
	ev.Gateway = realtime.GatewayRef{ID: gw, Boot: "b1", URL: "http://" + gw}
	return eng.Event(context.Background(), ev)
}

func mustEvent(t testing.TB, eng *Engine, gw, conn, event, topic, joinRef string, payload any, apikey string) realtime.Result {
	t.Helper()
	res, err := itEvent(eng, gw, conn, event, topic, joinRef, "r"+joinRef, payload, apikey)
	if err != nil {
		t.Fatalf("%s: %v", event, err)
	}
	return res
}

func privCfg(extra map[string]any) map[string]any {
	cfg := map[string]any{"private": true}
	for k, v := range extra {
		cfg[k] = v
	}
	return map[string]any{"config": cfg}
}

func TestJoinLeaveRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", map[string]any{
		"access_token": env.user(testUA, jwt.MapClaims{"email": "a@b.c"}),
		"config":       map[string]any{"broadcast": map[string]any{"self": true, "ack": true}, "presence": map[string]any{"key": "k1", "enabled": true}},
	}, testPK)
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("join failed: %s", res.Messages[0].Data)
	}
	row := env.rows(`SELECT * FROM realtime.subscriptions WHERE conn_id = 'c1'`)
	if len(row) != 1 {
		t.Fatalf("rows = %d", len(row))
	}
	r := row[0]
	if r["topic"] != "realtime:room" || r["role"] != "authenticated" || r["user_id"] != testUA || r["email"] != "a@b.c" ||
		r["join_ref"] != "1" || r["gateway_id"] != "gw1" || r["boot"] != "b1" || r["self"] != true || r["ack"] != true ||
		r["presence_enabled"] != true || r["presence_key"] != "k1" || r["private"] != false || r["token_exp"] == nil {
		t.Fatalf("row = %v", r)
	}
	claims, _ := r["claims"].(map[string]any)
	if claims["sub"] != testUA {
		t.Fatalf("claims = %v", r["claims"])
	}
	if env.count(`SELECT count(*) AS n FROM realtime.gateways WHERE id = 'gw1' AND url = 'http://gw1' AND lease_expires > now()`) != 1 {
		t.Fatal("gateway lease row missing")
	}
	if env.count(`SELECT count(*) AS n FROM realtime.messages`) != 0 {
		t.Fatal("public join must leave no probe rows")
	}

	res = mustEvent(t, eng, "gw1", "c1", "phx_leave", "realtime:room", "1", map[string]any{}, testPK)
	if got := events(res); len(got) != 2 || got[1] != "phx_close" {
		t.Fatalf("leave = %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 0 {
		t.Fatal("leave left rows")
	}
	mustEvent(t, eng, "gw1", "c1", "phx_leave", "realtime:room", "1", map[string]any{}, testPK)
}

func TestDuplicateJoinReplaces(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", map[string]any{}, testPK)
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "2", map[string]any{}, testPK)
	if got := events(res); got[0] != "phx_close" || res.Messages[0].To[0].JoinRef != "1" || got[1] != "phx_reply" {
		t.Fatalf("got %v", got)
	}
	rows := env.rows(`SELECT join_ref FROM realtime.subscriptions WHERE conn_id = 'c1'`)
	if len(rows) != 1 || rows[0]["join_ref"] != "2" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestPrivateJoinNeedsBroadcastOrPresenceRead(t *testing.T) {
	env := itSetup(t,
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "realtime.topic() = 'bcast'"},
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"presence"}, Using: "realtime.topic() = 'pres'"},
		domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"broadcast"}, WithCheck: "realtime.topic() = 'bcast'"},
	)
	eng := env.engine("gw1", nil)
	tok := env.user(testUA, nil)
	pres := map[string]any{"presence": map[string]any{"enabled": true}}
	for _, tc := range []struct {
		name, topic string
		cfg         map[string]any
		ok          bool
	}{
		{"broadcast read", "bcast", nil, true},
		{"presence read with presence enabled", "pres", pres, true},
		{"presence read but presence disabled", "pres", nil, false},
		{"no policy", "none", pres, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := mustEvent(t, eng, "gw1", "c-"+tc.name, "phx_join", "realtime:"+tc.topic, "1",
				map[string]any{"access_token": tok, "config": merge(map[string]any{"private": true}, tc.cfg)}, testPK)
			status, resp := replyOf(t, res)
			if tc.ok {
				g := opsOf(res, "set")[0].Grant
				if status != "ok" || !g.Private || g.Exp == 0 {
					t.Fatalf("got %s %v grant %+v", status, resp, g)
				}
				if tc.topic == "bcast" && (!g.Read || !g.Write) || tc.topic == "pres" && g.Read {
					t.Fatalf("grant %+v", g)
				}
				return
			}
			if status != "error" || resp["reason"] != "Unauthorized: You do not have permissions to read from this Channel topic: "+tc.topic || events(res)[1] != "phx_close" {
				t.Fatalf("got %s %v %v", status, resp, events(res))
			}
		})
	}
	if env.count(`SELECT count(*) AS n FROM realtime.messages`) != 0 {
		t.Fatal("authorize probes leaked into realtime.messages")
	}
}

func merge(a, b map[string]any) map[string]any {
	maps.Copy(a, b)
	return a
}

func TestPrivateJoinSeesClaimsViaAuthJWT(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select"}, Using: "auth.jwt() ->> 'tier' = 'pro'"})
	eng := env.engine("gw1", nil)
	join := func(conn string, extra jwt.MapClaims) string {
		res := mustEvent(t, eng, "gw1", conn, "phx_join", "realtime:r", "1", map[string]any{"access_token": env.user(testUA, extra), "config": map[string]any{"private": true}}, testPK)
		status, _ := replyOf(t, res)
		return status
	}
	if got := join("c-pro", jwt.MapClaims{"tier": "pro"}); got != "ok" {
		t.Fatal("pro claim must pass through the rebuilt app.jwt")
	}
	if got := join("c-free", jwt.MapClaims{"tier": "free"}); got != "error" {
		t.Fatal("free tier must be denied")
	}

	// Refresh from pro to free loses read access and closes the channel.
	res := mustEvent(t, eng, "gw1", "c-pro", "access_token", "realtime:r", "1", map[string]any{"access_token": env.user(testUA, jwt.MapClaims{"tier": "free"})}, testPK)
	if got := events(res); got[0] != "system" || got[1] != "phx_close" {
		t.Fatalf("got %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = 'c-pro'`) != 0 {
		t.Fatal("closed channel must be deleted")
	}

	// Refresh from free-by-key to pro keeps the channel and rewrites claims.
	env2 := env
	mustEvent(t, eng, "gw1", "c2", "phx_join", "realtime:r", "1", map[string]any{"access_token": env2.user(testUA, jwt.MapClaims{"tier": "pro"}), "config": map[string]any{"private": true}}, testPK)
	res = mustEvent(t, eng, "gw1", "c2", "access_token", "realtime:r", "1", map[string]any{"access_token": env2.user(testUB, jwt.MapClaims{"tier": "pro"})}, testPK)
	if status, _ := replyOf(t, res); status != "ok" || len(opsOf(res, "set")) != 1 {
		t.Fatalf("refresh = %v", events(res))
	}
	rows := env.rows(`SELECT user_id::text AS u FROM realtime.subscriptions WHERE conn_id = 'c2'`)
	if len(rows) != 1 || rows[0]["u"] != testUB {
		t.Fatalf("rows = %v", rows)
	}
}

func TestRegressionPublicPrivateSameNameIsolated(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"})
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "pub", "phx_join", "realtime:x", "1", map[string]any{}, testPK)
	mustEvent(t, eng, "gw1", "priv", "phx_join", "realtime:x", "1", privCfg(nil), testPK)
	rows := env.rows(`SELECT conn_id, private FROM realtime.subscriptions WHERE topic = 'realtime:x' ORDER BY private`)
	if len(rows) != 2 || rows[0]["private"] != false || rows[1]["private"] != true {
		t.Fatalf("rows = %v", rows)
	}
	mustEvent(t, eng, "gw1", "priv", "phx_leave", "realtime:x", "1", map[string]any{}, testPK)
	rows = env.rows(`SELECT conn_id FROM realtime.subscriptions WHERE topic = 'realtime:x'`)
	if len(rows) != 1 || rows[0]["conn_id"] != "pub" {
		t.Fatalf("private leave touched the public channel: %v", rows)
	}
}

func fanoutSeen(s *fakeSender, url, mode string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.batches[url] {
		for _, c := range b.Channels {
			if c.Op == "fanout" && c.Fanout == mode {
				return true
			}
		}
	}
	return false
}

func TestRegressionFanoutSwitchesToServeOnSecondGateway(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if g := opsOf(res, "set")[0].Grant; g.Fanout != "local" || len(opsOf(res, "fanout")) != 0 {
		t.Fatalf("first join: %+v %v", g, res.Channels)
	}
	res = mustEvent(t, eng, "gw2", "c2", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if g := opsOf(res, "set")[0].Grant; g.Fanout != "serve" {
		t.Fatalf("second gateway grant must be serve: %+v", g)
	}
	if ops := opsOf(res, "fanout"); len(ops) != 1 || ops[0].Fanout != "serve" {
		t.Fatalf("caller ops %v", res.Channels)
	}
	if !fanoutSeen(env.sender, "http://gw1", "serve") {
		t.Fatalf("gw1 was not told to switch: %v", env.sender.batches)
	}
}

func TestRegressionFanoutSwitchesBackToLocal(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	mustEvent(t, eng, "gw2", "c2", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	res := mustEvent(t, eng, "gw2", "c2", "phx_leave", "realtime:r", "1", map[string]any{}, testPK)
	if len(opsOf(res, "fanout")) != 0 {
		t.Fatalf("leaving gateway has nothing left to flip: %v", res.Channels)
	}
	if !fanoutSeen(env.sender, "http://gw1", "local") {
		t.Fatalf("gw1 was not told to go local: %v", env.sender.batches)
	}

	// Disconnect takes the same path.
	mustEvent(t, eng, "gw2", "c3", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	env.sender.batches = nil
	if _, err := eng.Event(context.Background(), realtime.Event{V: 1, Kind: "disconnect", Conn: "c3", Gateway: realtime.GatewayRef{ID: "gw2"}, Host: "h"}); err != nil {
		t.Fatal(err)
	}
	if !fanoutSeen(env.sender, "http://gw1", "local") {
		t.Fatalf("disconnect did not flip back: %v", env.sender.batches)
	}
}

func TestRegressionConcurrentJoinsTwoGatewaysBothServe(t *testing.T) {
	env := itSetup(t)
	e1, e2 := env.engine("gw1", nil), env.engine("gw2", nil)
	for i := 0; i < 100; i++ {
		topic := fmt.Sprintf("realtime:t%d", i)
		env.sender.mu.Lock()
		env.sender.batches = nil
		env.sender.mu.Unlock()
		var wg sync.WaitGroup
		grants := make([]*realtime.Grant, 2)
		for n, eng := range []*Engine{e1, e2} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				gw := fmt.Sprint("gw", n+1)
				res, err := itEvent(eng, gw, "c"+gw, "phx_join", topic, "1", "2", map[string]any{}, testPK)
				if err != nil {
					t.Errorf("iter %d: %v", i, err)
					return
				}
				grants[n] = opsOf(res, "set")[0].Grant
				if ops := opsOf(res, "fanout"); len(ops) > 0 {
					grants[n].Fanout = ops[0].Fanout
				}
			}()
		}
		wg.Wait()
		if t.Failed() {
			return
		}
		for n, url := range []string{"http://gw1", "http://gw2"} {
			if grants[n].Fanout != "serve" && !fanoutSeen(env.sender, url, "serve") {
				t.Fatalf("iter %d: gateway %d never learned about serve fanout", i, n+1)
			}
		}
	}
}

func TestRegressionExpiredGatewaySkippedInDispatch(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw2", "c2", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if _, err := env.owner.Exec(context.Background(), `UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = 'gw2'`); err != nil {
		t.Fatal(err)
	}
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if g := opsOf(res, "set")[0].Grant; g.Fanout != "local" {
		t.Fatalf("an expired gateway must not count: %+v", g)
	}
	if len(env.sender.batches) != 0 {
		t.Fatalf("nothing may be sent to an expired gateway: %v", env.sender.batches)
	}

	// A new boot of the same gateway id also invalidates its old rows.
	if _, err := env.owner.Exec(context.Background(), `UPDATE realtime.gateways SET lease_expires = now() + interval '1 minute', boot = 'b2' WHERE id = 'gw2'`); err != nil {
		t.Fatal(err)
	}
	res = mustEvent(t, eng, "gw3", "c3", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if g := opsOf(res, "set")[0].Grant; g.Fanout != "serve" {
		t.Fatalf("gw1 and gw3 are live: %+v", g)
	}
	for _, url := range []string{"http://gw2"} {
		if _, ok := env.sender.batches[url]; ok {
			t.Fatalf("stale boot rows must not be targeted: %v", env.sender.batches)
		}
	}
}

func TestRouteSendsOthersViaSender(t *testing.T) {
	env := itSetup(t)
	env.sender.unknown = []string{"ghost"}
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw2", "ghost", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	to := []Target{
		{Recipient: realtime.Recipient{Conn: "mine", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "gw1", URL: "http://gw1"},
		{Recipient: realtime.Recipient{Conn: "ghost", Topic: "realtime:r", JoinRef: "1"}, GatewayID: "gw2", URL: "http://gw2"},
	}
	mine := eng.s.r.route(withHost(context.Background(), "h"), "gw1", []routedMsg{{Event: "broadcast", Data: []byte(`{"event":"e"}`), To: to}})
	if len(mine) != 1 || mine[0].To[0].Conn != "mine" {
		t.Fatalf("mine=%v", mine)
	}
	if len(env.sender.batches["http://gw2"]) != 1 {
		t.Fatalf("batches %v", env.sender.batches)
	}
	deadline := time.Now().Add(5 * time.Second)
	for env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = 'ghost'`) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = 'ghost'`) != 0 {
		t.Fatal("unknown conn rows must be removed")
	}
}

func TestDisconnectDeletesEverythingWithoutDeadlock(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"})
	eng := env.engine("gw1", nil)
	topics := []string{"a", "b", "c", "d", "e"}
	for _, conn := range []string{"c1", "c2"} {
		for i := range topics {
			topic := topics[i]
			if conn == "c2" {
				topic = topics[len(topics)-1-i]
			}
			payload := map[string]any{}
			if i%2 == 0 {
				payload = privCfg(nil)
			}
			mustEvent(t, eng, "gw1", conn, "phx_join", "realtime:"+topic, "1", payload, testPK)
		}
	}
	var wg sync.WaitGroup
	for _, conn := range []string{"c1", "c2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := eng.Event(context.Background(), realtime.Event{V: 1, Kind: "disconnect", Conn: conn, Gateway: realtime.GatewayRef{ID: "gw1"}}); err != nil {
				t.Errorf("disconnect %s: %v", conn, err)
			}
		}()
	}
	wg.Wait()
	if n := env.count(`SELECT count(*) AS n FROM realtime.subscriptions`); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func TestAuthorizeTopicRunsAsUserAndRollsBack(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "auth.uid() is not null", WithCheck: "auth.uid() is not null"})
	eng := env.engine("gw1", nil)
	anon := Sub{SubTopic: "r", Session: domain.Session{Role: "anon"}}
	user := Sub{SubTopic: "r", Session: domain.Session{Role: "authenticated", UserID: testUA, IsAuthenticated: true}}
	r, w, err := eng.s.authorizeTopic(context.Background(), anon, []string{"broadcast"}, []string{"broadcast"})
	if err != nil || r[0] || w[0] {
		t.Fatalf("anon: %v %v %v", r, w, err)
	}
	r, w, err = eng.s.authorizeTopic(context.Background(), user, []string{"broadcast", "presence"}, []string{"broadcast", "presence", "persistence"})
	if err != nil || !r[0] || !r[1] || !w[0] || !w[1] || w[2] {
		t.Fatalf("user: %v %v %v", r, w, err)
	}
	if n := env.count(`SELECT count(*) AS n FROM realtime.messages`); n != 0 {
		t.Fatalf("%d probe rows leaked", n)
	}
	if r, w, err := eng.s.authorizeTopic(context.Background(), user, nil, nil); err != nil || len(r) != 0 || len(w) != 0 {
		t.Fatalf("empty lists: %v %v %v", r, w, err)
	}
}

func TestLoadSubRoundTrip(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "5", map[string]any{"access_token": env.user(testUA, jwt.MapClaims{"email": "e@x.io"})}, testPK)
	row, err := eng.s.loadSub(context.Background(), "c1", "realtime:r")
	if err != nil || row == nil {
		t.Fatalf("loadSub: %v %v", row, err)
	}
	s := row.Sub
	if s.JoinRef != "5" || s.Session.UserID != testUA || s.Session.Role != "authenticated" || s.Session.Email != "e@x.io" || s.TokenExp == nil || s.Claims["email"] != "e@x.io" {
		t.Fatalf("sub %+v err %v", s, err)
	}
	if row, err := eng.s.loadSub(context.Background(), "nope", "realtime:r"); row != nil || err != nil {
		t.Fatalf("missing: %v %v", row, err)
	}
}

func TestRegressionPrivateJoinDoesNotNeedSecondPoolConn(t *testing.T) {
	env := itSetupPool(t, 1, domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"})
	eng := env.engine("gw1", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ev := frameEv("frame", testPK, "phx_join", fmt.Sprintf("realtime:p%d", i), "1", "2", privCfg(nil))
			ev.Conn = fmt.Sprint("c", i)
			ev.Gateway = realtime.GatewayRef{ID: "gw1", Boot: "b1", URL: "http://gw1"}
			res, err := eng.Event(ctx, ev)
			if err != nil {
				t.Errorf("join %d: %v", i, err)
				return
			}
			if status, _ := replyOf(t, res); status != "ok" {
				t.Errorf("join %d status %s", i, status)
			}
		}()
	}
	wg.Wait()
	if n := env.count(`SELECT count(*) AS n FROM realtime.subscriptions`); n != 8 {
		t.Fatalf("rows = %d", n)
	}
	tok := env.user(testUA, nil)
	if res := mustEvent(t, eng, "gw1", "c0", "access_token", "realtime:p0", "1", map[string]any{"access_token": tok}, testPK); events(res)[0] != "phx_reply" {
		t.Fatalf("refresh on a 1-conn pool: %v", events(res))
	}
}
