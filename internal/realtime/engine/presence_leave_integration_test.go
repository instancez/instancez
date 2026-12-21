//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

func resetSender(env *itEnv) {
	env.sender.mu.Lock()
	defer env.sender.mu.Unlock()
	env.sender.batches = nil
}

func expireGateway(env *itEnv, gw string) {
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = $1`, gw)
}

func disconnectEv(conn, gw, boot, reason string) realtime.Event {
	return realtime.Event{V: realtime.ContractVersion, Kind: "disconnect", Conn: conn, Host: "h", Reason: reason, Gateway: realtime.GatewayRef{ID: gw, Boot: boot, URL: "http://" + gw}}
}

func leavesSeen(t testing.TB, env *itEnv, conn, key string) int {
	t.Helper()
	n := 0
	for _, d := range sentDiffs(env, "http://gw1", conn) {
		n += len(metasOf(t, d, "leaves", key))
	}
	return n
}

// trackedPair joins an observer on gw1 and a tracker on gw2, both presence-enabled.
func trackedPair(t testing.TB, env *itEnv) *Engine {
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "obs", roomTopic, "obs")
	joinPresent(t, eng, "gw2", "trk", roomTopic, "ada")
	presFrame(t, eng, "gw2", "trk", roomTopic, "track", map[string]any{"n": 1})
	resetSender(env)
	return eng
}

func TestDisconnectSendsLeaves(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	res, err := eng.Event(context.Background(), disconnectEv("trk", "gw2", "b1", "closed"))
	if err != nil {
		t.Fatal(err)
	}
	if leavesSeen(t, env, "obs", "ada") != 1 || len(diffTo(res, "obs")) != 0 {
		t.Fatalf("observer on another gateway must get exactly one leave over /send: %v", sentDiffs(env, "http://gw1", "obs"))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("presence row left")
	}
	if _, err := eng.Event(context.Background(), disconnectEv("trk", "gw2", "b1", "closed")); err != nil || leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatalf("second disconnect must stay silent: %v", err)
	}
}

func TestDisconnectWithoutPresenceSendsNothing(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "obs", roomTopic, "")
	joinPresent(t, eng, "gw2", "idle", roomTopic, "")
	resetSender(env)
	if _, err := eng.Event(context.Background(), disconnectEv("idle", "gw2", "b1", "closed")); err != nil {
		t.Fatal(err)
	}
	if len(sentDiffs(env, "http://gw1", "obs")) != 0 {
		t.Fatal("untracked conn must not produce a diff")
	}
}

func TestDrainDisconnectSendsLeavesImmediately(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	if _, err := eng.Event(context.Background(), disconnectEv("trk", "gw2", "b1", "drain")); err != nil {
		t.Fatal(err)
	}
	if leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatal("drain must emit the leave without waiting for the lease")
	}
}

func TestSweepSendsGroupedLeaves(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "obs", roomTopic, "obs")
	for i := range 3 {
		conn := fmt.Sprintf("t%d", i)
		joinPresent(t, eng, "gw2", conn, roomTopic, fmt.Sprintf("k%d", i))
		presFrame(t, eng, "gw2", conn, roomTopic, "track", map[string]any{"i": i})
	}
	resetSender(env)
	expireGateway(env, "gw2")
	if n := eng.sweep(context.Background(), ""); n != 3 {
		t.Fatalf("reaped %d", n)
	}
	d := sentDiffs(env, "http://gw1", "obs")
	if len(d) != 1 {
		t.Fatalf("want one grouped diff, got %d", len(d))
	}
	for i := range 3 {
		if len(metasOf(t, d[0], "leaves", fmt.Sprintf("k%d", i))) != 1 {
			t.Fatalf("leave k%d missing: %s", i, d[0])
		}
	}
	eng.sweep(context.Background(), "")
	if len(sentDiffs(env, "http://gw1", "obs")) != 1 {
		t.Fatal("second sweep must not repeat leaves")
	}
}

func TestBootChangeSendsLeaves(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	ev := frameEv("frame", testPK, "phx_join", "realtime:other", "1", "r1", map[string]any{})
	ev.Conn = "fresh"
	ev.Gateway = realtime.GatewayRef{ID: "gw2", Boot: "b2", URL: "http://gw2"}
	if _, err := eng.Event(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatal("restarted gateway's old rows must leave")
	}
}

func TestLostDisconnectLeavesViaLease(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	env.exec(`UPDATE realtime.subscriptions SET joined_at = now() - interval '1 hour' WHERE conn_id = 'trk'`)
	if _, err := eng.Lease(context.Background(), leaseReq("gw2", "b1")); err != nil {
		t.Fatal(err)
	}
	if leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatal("unreported conn must leave via lease reconcile")
	}
	if _, err := eng.Event(context.Background(), disconnectEv("trk", "gw2", "b1", "closed")); err != nil || leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatalf("late disconnect after reconcile must not repeat the leave: %v", err)
	}
}

func TestTokenExpiryWhileTracked(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	expireToken(env, "trk")
	if len(sentDiffs(env, "http://gw1", "obs")) != 0 {
		t.Fatal("expiry alone sends nothing until the gateway leaves the channel")
	}
	mustEvent(t, eng, "gw2", "trk", "phx_leave", roomTopic, "1", map[string]any{}, testPK)
	if leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatal("peers must get the leave when the expired grant is dropped")
	}
}

func privPresenceEnv(t *testing.T) *itEnv {
	return itSetup(t,
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"presence"}, Using: "auth.jwt() ->> 'tier' IN ('pro', 'read')"},
		domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"presence"}, WithCheck: "auth.jwt() ->> 'tier' IN ('pro', 'write')"},
	)
}

func privJoin(t testing.TB, env *itEnv, eng *Engine, gw, conn, tier string) {
	t.Helper()
	res := mustEvent(t, eng, gw, conn, "phx_join", roomTopic, "1", map[string]any{
		"access_token": env.user(testUA, jwt.MapClaims{"tier": tier}),
		"config":       map[string]any{"private": true, "presence": map[string]any{"enabled": true, "key": conn}},
	}, testPK)
	if s, resp := replyOf(t, res); s != "ok" {
		t.Fatalf("join %s: %v", conn, resp)
	}
}

func refresh(t testing.TB, env *itEnv, eng *Engine, gw, conn, tier string) realtime.Result {
	return mustEvent(t, eng, gw, conn, "access_token", roomTopic, "1", map[string]any{"access_token": env.user(testUA, jwt.MapClaims{"tier": tier})}, testPK)
}

func TestRefreshRemovesPresenceWrite(t *testing.T) {
	env := privPresenceEnv(t)
	eng := env.engine("gw1", nil)
	privJoin(t, env, eng, "gw1", "obs", "read")
	privJoin(t, env, eng, "gw2", "trk", "pro")
	presFrame(t, eng, "gw2", "trk", roomTopic, "track", map[string]any{"a": 1})
	resetSender(env)

	res := refresh(t, env, eng, "gw2", "trk", "read")
	if s, _ := replyOf(t, res); s != "ok" || len(opsOf(res, "set")) != 1 {
		t.Fatalf("refresh %v", events(res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("presence must go when write is dropped")
	}
	if leavesSeen(t, env, "obs", "trk") != 1 {
		t.Fatalf("observer must get one leave: %v", sentDiffs(env, "http://gw1", "obs"))
	}
	if len(diffTo(res, "trk")) != 1 {
		t.Fatal("tracker still reads presence and must see its own leave")
	}
	refresh(t, env, eng, "gw2", "trk", "read")
	if leavesSeen(t, env, "obs", "trk") != 1 {
		t.Fatal("a second refresh must not repeat the leave")
	}
}

func TestRefreshKeepingPresenceWriteSendsNothing(t *testing.T) {
	env := privPresenceEnv(t)
	eng := env.engine("gw1", nil)
	privJoin(t, env, eng, "gw1", "obs", "read")
	privJoin(t, env, eng, "gw2", "trk", "pro")
	presFrame(t, eng, "gw2", "trk", roomTopic, "track", map[string]any{"a": 1})
	resetSender(env)
	mustEvent(t, eng, "gw2", "trk", "access_token", roomTopic, "1", map[string]any{"access_token": env.user(testUA, jwt.MapClaims{"tier": "pro", "v": 2})}, testPK)
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 1 || len(sentDiffs(env, "http://gw1", "obs")) != 0 {
		t.Fatal("write kept: presence stays, no diff")
	}
}

func TestRefreshRemovesPresenceRead(t *testing.T) {
	env := privPresenceEnv(t)
	eng := env.engine("gw1", nil)
	privJoin(t, env, eng, "gw1", "obs", "pro")
	privJoin(t, env, eng, "gw2", "trk", "pro")
	refresh(t, env, eng, "gw1", "obs", "write")
	resetSender(env)
	res := presFrame(t, eng, "gw2", "trk", roomTopic, "track", map[string]any{"a": 1})
	if len(sentDiffs(env, "http://gw1", "obs")) != 0 || len(diffTo(res, "obs")) != 0 {
		t.Fatal("no presence frames after presence read is dropped")
	}
	mustEvent(t, eng, "gw2", "trk", "phx_leave", roomTopic, "1", map[string]any{}, testPK)
	if len(sentDiffs(env, "http://gw1", "obs")) != 0 {
		t.Fatal("leaves must not reach a conn without presence read")
	}
}

func TestRegressionSweepDoesNotFanOutPerRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	for _, o := range []string{"o1", "o2"} {
		joinPresent(t, eng, "gw1", o, roomTopic, o)
	}
	const n = 5000
	env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, presence_enabled, presence_key)
SELECT 'd' || g, $1, false, '1', 'dead', 'b1', '2.0.0', 'anon', true, 'k' || g FROM generate_series(1, $2::int) g`, roomTopic, n)
	env.exec(`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
SELECT 'd' || g, $1, false, 'k' || g, 'r' || g, '{}' FROM generate_series(1, $2::int) g`, roomTopic, n)
	resetSender(env)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng = env.engine("gw1", nil)
	if got := eng.sweep(context.Background(), ""); got != n {
		t.Fatalf("reaped %d", got)
	}
	for _, o := range []string{"o1", "o2"} {
		d := sentDiffs(env, "http://gw1", o)
		if len(d) != 1 {
			t.Fatalf("%s got %d diffs, want 1", o, len(d))
		}
		var p struct{ Leaves map[string]json.RawMessage }
		if err := json.Unmarshal(d[0], &p); err != nil || len(p.Leaves) != n {
			t.Fatalf("leaves %d err %v", len(p.Leaves), err)
		}
	}
	if c := cdb.count(sqlPresenceLeaveRecipients); c != 1 {
		t.Fatalf("recipient queries %d, want 1", c)
	}
}

func TestRegressionDeletedPresenceViaCascadeLosesLeaves(t *testing.T) {
	env := itSetup(t)
	eng := trackedPair(t, env)
	expireGateway(env, "gw2")
	eng.sweep(context.Background(), "")
	d := sentDiffs(env, "http://gw1", "obs")
	if len(d) != 1 || metasOf(t, d[0], "leaves", "ada")[0]["n"] != float64(1) {
		t.Fatalf("leave must carry the meta captured before deletion: %v", d)
	}
}

func TestGroupLeavesOneDiffPerTopic(t *testing.T) {
	got := groupLeaves([]DeletedSub{
		{Topic: "a", Conn: "1", Presence: &PresenceRow{Key: "k", PhxRef: "r1", Meta: json.RawMessage(`{}`)}},
		{Topic: "a", Conn: "2", Presence: &PresenceRow{Key: "k", PhxRef: "r2", Meta: json.RawMessage(`{}`)}},
		{Topic: "a", Private: true, Conn: "3", Presence: &PresenceRow{Key: "k", PhxRef: "r3", Meta: json.RawMessage(`{}`)}},
		{Topic: "b", Conn: "4"},
	})
	if len(got) != 2 || len(got[TopicKey{"a", false}]) == 0 || len(got[TopicKey{"a", true}]) == 0 {
		t.Fatalf("groups %v", got)
	}
	if len(groupLeaves(nil)) != 0 {
		t.Fatal("nil input must give no diffs")
	}
}

func BenchmarkSweepLeaves5000(b *testing.B) {
	owner, req := dbboot.StartContainer(b)
	env := itSetupWith(b, owner, req)
	eng := env.engine("gw1", nil)
	joinPresent(b, eng, "gw1", "o1", roomTopic, "o1")
	for b.Loop() {
		b.StopTimer()
		env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, presence_enabled, presence_key)
SELECT 'd' || g, $1, false, '1', 'dead', 'b1', '2.0.0', 'anon', true, 'k' || g FROM generate_series(1, 5000) g`, roomTopic)
		env.exec(`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
SELECT 'd' || g, $1, false, 'k' || g, 'r' || g, '{}' FROM generate_series(1, 5000) g`, roomTopic)
		b.StartTimer()
		eng.sweep(context.Background(), "")
	}
}

func TestRegressionSweepCapsTopicLocksPerBatch(t *testing.T) {
	env := itSetup(t)
	lk := &lockSizes{Database: env.req.Database}
	eng := New(Deps{
		DB: domain.RequestDB{Database: lk}, Keys: env.km, Config: func() *domain.Config { return &domain.Config{Version: 1} },
		Local: realtime.GatewayRef{ID: "gw1"}, LocalSender: env.sender, Remote: env.sender,
	})
	const n = 3000
	env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role)
SELECT 'd' || g, 'realtime:t' || g, false, '1', 'dead', 'b1', '2.0.0', 'anon' FROM generate_series(1, $1::int) g`, n)
	total := 0
	for i := 0; i < 20 && env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) > 0; i++ {
		total += eng.sweep(context.Background(), "")
	}
	if total != n || len(lk.sizes) < n/reapMaxTopics {
		t.Fatalf("reaped %d in %d batches", total, len(lk.sizes))
	}
	for _, c := range lk.sizes {
		if c > reapMaxTopics {
			t.Fatalf("batch locked %d topics, cap %d", c, reapMaxTopics)
		}
	}
}

func TestRegressionUnknownConnLeaveReachesPeersOnItsGateway(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "obs", roomTopic, "obs")
	joinPresent(t, eng, "gw1", "trk", roomTopic, "ada")
	presFrame(t, eng, "gw1", "trk", roomTopic, "track", map[string]any{"n": 1})
	resetSender(env)
	eng.dropUnknown(context.Background(), "h", []string{"trk"})
	if leavesSeen(t, env, "obs", "ada") != 1 {
		t.Fatalf("peer on the same gateway must get the leave over /send: %v", sentDiffs(env, "http://gw1", "obs"))
	}
}

func TestRegressionUnknownConnLeaveDeliveryOutlivesDropBudget(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "obs", roomTopic, "obs")
	joinPresent(t, eng, "gw1", "trk", roomTopic, "ada")
	presFrame(t, eng, "gw1", "trk", roomTopic, "track", map[string]any{"n": 1})
	resetSender(env)
	env.sender.left = nil
	eng.dropUnknown(context.Background(), "h", []string{"trk"})
	if len(env.sender.left) == 0 {
		t.Fatal("no leave was sent")
	}
	for _, left := range env.sender.left {
		if left <= dropBudget {
			t.Fatalf("leave send had %v left, a slow drop tx must not shorten it to %v", left, dropBudget)
		}
	}
}

type lockSizes struct {
	domain.Database
	mu    sync.Mutex
	sizes []int
}

type lockTx struct {
	domain.Tx
	db *lockSizes
}

func (d *lockSizes) Begin(ctx context.Context) (domain.Tx, error) {
	tx, err := d.Database.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &lockTx{Tx: tx, db: d}, nil
}

func (t *lockTx) Exec(ctx context.Context, q string, a ...any) (int64, error) {
	if q == sqlLockTopics {
		t.db.mu.Lock()
		t.db.sizes = append(t.db.sizes, len(a[0].([]string)))
		t.db.mu.Unlock()
	}
	return t.Tx.Exec(ctx, q, a...)
}
