//go:build integration

package engine

import (
	"context"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func (e *itEnv) gen(schema, table string) int {
	e.t.Helper()
	rows := e.rows(`SELECT gen FROM realtime.binding_gen WHERE schema_name = $1 AND table_name = $2`, schema, table)
	if len(rows) == 0 {
		return 0
	}
	return int(rows[0]["gen"].(int64))
}

func pgJoin(bs ...bnd) map[string]any {
	return map[string]any{"config": map[string]any{"postgres_changes": bs}}
}

func TestBindingsStoredWithRealSQL(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", bindingsCfg())
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", pgJoin(
		bnd{"event": "INSERT", "schema": "public", "table": "todos", "filter": "room_id=eq.5"},
		bnd{"event": "*", "schema": "public", "table": "todos", "select": []string{"id", "body"}},
		bnd{"event": "*", "schema": "*"},
	), testPK)
	if status, resp := replyOf(t, res); status != "ok" || len(resp["postgres_changes"].([]any)) != 3 {
		t.Fatalf("got %s %v", status, resp)
	}
	rows := env.rows(`SELECT ord, id, event, schema_name, table_name, filter, columns FROM realtime.bindings WHERE conn_id = 'c1' ORDER BY ord`)
	if len(rows) != 3 || rows[0]["filter"] != "room_id=eq.5" || rows[1]["filter"] != nil || rows[2]["table_name"] != "*" ||
		rows[0]["columns"] != nil || len(rows[1]["columns"].([]any)) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	if int(rows[0]["id"].(int32)) != BindingID("INSERT", "public", "todos", "room_id=eq.5", nil) {
		t.Fatalf("stored id %v", rows[0]["id"])
	}
	if env.gen("public", "todos") != 1 || env.gen("*", "*") != 1 {
		t.Fatal("gen not bumped once per distinct table")
	}
}

func TestBindingsInvalidStoreNothingRealSQL(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", bindingsCfg())
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1",
		pgJoin(ins("*", "public", "todos"), ins("*", "public", "plain")), testPK)
	if pgSystem(t, res)["status"] != "error" {
		t.Fatalf("system = %v", pgSystem(t, res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.bindings`) != 0 || env.count(`SELECT count(*) AS n FROM realtime.binding_gen`) != 0 {
		t.Fatal("rows leaked")
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 1 {
		t.Fatal("channel must stay joined")
	}
}

func TestWaitInvalidLeavesNoRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", bindingsCfg())
	p := pgJoin(ins("*", "public", "plain"))
	p["config"].(map[string]any)["postgres_changes_options"] = map[string]any{"wait": true}
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", p, testPK)
	if status, _ := replyOf(t, res); status != "error" {
		t.Fatalf("status %s", status)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 0 {
		t.Fatal("failed join must roll back the subscription")
	}
}

func TestBindingGenBumpedOnJoinLeaveSweep(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", bindingsCfg())
	join := func(conn string) {
		mustEvent(t, eng, "gw1", conn, "phx_join", "realtime:room", "1", pgJoin(ins("*", "public", "todos"), ins("*", "public", "todos")), testPK)
	}
	join("c1")
	if g := env.gen("public", "todos"); g != 1 {
		t.Fatalf("after join gen=%d", g)
	}
	join("c2")
	if g := env.gen("public", "todos"); g != 2 {
		t.Fatalf("after second join gen=%d", g)
	}
	mustEvent(t, eng, "gw1", "c1", "phx_leave", "realtime:room", "1", map[string]any{}, testPK)
	if g := env.gen("public", "todos"); g != 3 {
		t.Fatalf("after leave gen=%d", g)
	}
	join("c2")
	if g, n := env.gen("public", "todos"), env.count(`SELECT count(*) AS n FROM realtime.bindings WHERE conn_id = 'c2'`); g != 4 || n != 2 {
		t.Fatalf("rejoin must replace bindings: gen=%d rows=%d", g, n)
	}
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute'`)
	eng.s.sw.sweep(context.Background(), "")
	if g, n := env.gen("public", "todos"), env.count(`SELECT count(*) AS n FROM realtime.bindings`); g != 5 || n != 0 {
		t.Fatalf("after sweep gen=%d rows=%d", g, n)
	}
}

func TestPrivatePostgresOnlyChannelNeedsRead(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "realtime.topic() = 'ok'"})
	eng := env.engine("gw1", bindingsCfg())
	tok := env.user(testUA, nil)
	join := func(topic string) (string, map[string]any) {
		cfg := pgJoin(ins("*", "public", "todos"))["config"].(map[string]any)
		cfg["private"] = true
		return replyOf(t, mustEvent(t, eng, "gw1", "c-"+topic, "phx_join", "realtime:"+topic, "1",
			map[string]any{"access_token": tok, "config": cfg}, testPK))
	}
	if status, resp := join("ok"); status != "ok" || len(resp["postgres_changes"].([]any)) != 1 {
		t.Fatalf("readable topic: %s %v", status, resp)
	}
	status, resp := join("denied")
	if status != "error" || resp["reason"] != "Unauthorized: You do not have permissions to read from this Channel topic: denied" {
		t.Fatalf("denied topic: %s %v", status, resp)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.bindings WHERE topic = 'realtime:denied'`) != 0 {
		t.Fatal("denied join stored bindings")
	}
}
