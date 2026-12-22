//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (e *itEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.owner.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *itEnv) conns() []string {
	var out []string
	for _, r := range e.rows(`SELECT conn_id FROM realtime.subscriptions ORDER BY conn_id`) {
		out = append(out, str(r["conn_id"]))
	}
	return out
}

func (e *itEnv) insertRows(n int, gw, boot string) {
	e.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, joined_at, host)
SELECT $1 || g, 'realtime:t' || (g % 50), false, '1', $1, $2, '2.0.0', 'anon', now() - interval '1 hour', 'h.example.com'
FROM generate_series(1, $3::int) g`, gw, boot, n)
}

func joinTracked(t testing.TB, eng *Engine, gw, conn string) {
	t.Helper()
	joinPresent(t, eng, gw, conn, "realtime:r", conn)
	presFrame(t, eng, gw, conn, "realtime:r", "track", map[string]any{"a": 1})
}

func presenceLeaves(env *itEnv) (keys []string, to map[string]bool) {
	to = map[string]bool{}
	env.sender.mu.Lock()
	defer env.sender.mu.Unlock()
	for _, bs := range env.sender.batches {
		for _, b := range bs {
			for _, m := range b.Messages {
				if m.Event != "presence_diff" {
					continue
				}
				var d struct {
					Leaves map[string]json.RawMessage `json:"leaves"`
				}
				if err := json.Unmarshal(m.Data, &d); err != nil {
					panic(err)
				}
				keys = slices.AppendSeq(keys, maps.Keys(d.Leaves))
				for _, r := range m.To {
					to[r.Conn] = true
				}
			}
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys), to
}

func leaseReq(gw, boot string, chans ...[3]string) realtime.LeaseReq {
	if chans == nil {
		chans = [][3]string{}
	}
	return realtime.LeaseReq{V: 1, Gateway: realtime.GatewayRef{ID: gw, Boot: boot, URL: "http://" + gw}, Host: "h.example.com", Channels: chans}
}

func TestLeaseRenewsAndReturnsMissing(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() + interval '1 second'`)

	resp, err := eng.Lease(context.Background(), leaseReq("gw1", "b1", [3]string{"c1", "realtime:r", "1"}, [3]string{"ghost", "realtime:x", "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.V != 1 || resp.LeaseMS != 30000 {
		t.Fatalf("resp %+v", resp)
	}
	if len(resp.Missing) != 1 || resp.Missing[0] != [3]string{"ghost", "realtime:x", "1"} {
		t.Fatalf("missing %v", resp.Missing)
	}
	if n := env.count(`SELECT count(*) AS n FROM realtime.gateways WHERE lease_expires > now() + interval '25 seconds'`); n != 1 {
		t.Fatal("lease not renewed")
	}
	if got := env.conns(); !slices.Equal(got, []string{"c1"}) {
		t.Fatalf("rows %v", got)
	}
}

func TestLeaseTTLApplied(t *testing.T) {
	env := itSetup(t)
	eng := New(Deps{
		DB: env.req, Keys: env.km, Config: func() *domain.Config { return &domain.Config{Version: 1} },
		Local: realtime.GatewayRef{ID: "gw1"}, LocalSender: env.sender, Remote: env.sender, LeaseTTL: 20 * time.Second,
	})
	resp, err := eng.Lease(context.Background(), leaseReq("gw1", "b1"))
	if err != nil || resp.LeaseMS != 20000 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	within := func(what string) {
		t.Helper()
		if n := env.count(`SELECT count(*) AS n FROM realtime.gateways WHERE id = 'gw1' AND lease_expires BETWEEN now() + interval '19 seconds' AND now() + interval '21 seconds'`); n != 1 {
			t.Fatalf("%s: lease_expires not about 20s out", what)
		}
	}
	within("lease")
	env.exec(`DELETE FROM realtime.gateways`)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	within("join")
}

func TestJoinAndLeaseAgreeOnFractionalTTL(t *testing.T) {
	env := itSetup(t)
	eng := New(Deps{
		DB: env.req, Keys: env.km, Config: func() *domain.Config { return &domain.Config{Version: 1} },
		Local: realtime.GatewayRef{ID: "gw1"}, LocalSender: env.sender, Remote: env.sender, LeaseTTL: 16500 * time.Millisecond,
	})
	// 16.5s minus up to 200ms of test latency; a truncated 16s would fall below the window.
	check := func(what string) {
		t.Helper()
		if n := env.count(`SELECT count(*) AS n FROM realtime.gateways WHERE id = 'gw1' AND lease_expires BETWEEN now() + interval '16300 milliseconds' AND now() + interval '16500 milliseconds'`); n != 1 {
			t.Fatalf("%s: lease_expires is not 16.5s out", what)
		}
	}
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	check("join")
	env.exec(`DELETE FROM realtime.gateways`)
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1")); err != nil {
		t.Fatal(err)
	}
	check("lease")
}

func TestLeaseRejectsOtherContractVersion(t *testing.T) {
	env := itSetup(t)
	r := leaseReq("gw1", "b1")
	r.V = 2
	if _, err := env.engine("gw1", nil).Lease(context.Background(), r); err == nil {
		t.Fatal("v2 must fail")
	}
}

func TestRegressionLeaseDeletesUnreportedRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinTracked(t, eng, "gw1", "old")
	joinPresent(t, eng, "gw1", "fresh", "realtime:r", "fresh")
	joinPresent(t, eng, "gw1", "kept", "realtime:r", "kept")
	env.exec(`UPDATE realtime.subscriptions SET joined_at = now() - interval '40 seconds' WHERE conn_id IN ('old', 'kept')`)
	env.exec(`UPDATE realtime.subscriptions SET joined_at = now() - interval '1 second' WHERE conn_id = 'fresh'`)
	resetSender(env)

	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1", [3]string{"kept", "realtime:r", "1"})); err != nil {
		t.Fatal(err)
	}
	if got := env.conns(); !slices.Equal(got, []string{"fresh", "kept"}) {
		t.Fatalf("rows %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE conn_id = 'old'`) != 0 {
		t.Fatal("presence left behind")
	}
	if keys, to := presenceLeaves(env); !slices.Equal(keys, []string{"old"}) || !to["kept"] || to["old"] {
		t.Fatalf("leaves %v to %v", keys, to)
	}
}

func TestLeaseNeverTouchesOtherGatewaysRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw2", "other", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	env.exec(`UPDATE realtime.subscriptions SET joined_at = now() - interval '1 hour'`)
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1")); err != nil {
		t.Fatal(err)
	}
	if got := env.conns(); !slices.Equal(got, []string{"other"}) {
		t.Fatalf("rows %v", got)
	}
}

func TestRegressionBootChangeSweepsOldConns(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinTracked(t, eng, "gw1", "c1")
	joinPresent(t, eng, "gw2", "peer", "realtime:r", "peer")
	resetSender(env)

	ev := frameEv("frame", testPK, "phx_join", "realtime:r", "1", "r1", map[string]any{})
	ev.Conn = "c2"
	ev.Gateway = realtime.GatewayRef{ID: "gw1", Boot: "b2", URL: "http://gw1"}
	if _, err := eng.Event(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if got := env.conns(); !slices.Equal(got, []string{"c2", "peer"}) {
		t.Fatalf("rows %v", got)
	}
	if keys, to := presenceLeaves(env); !slices.Equal(keys, []string{"c1"}) || !to["peer"] {
		t.Fatalf("leaves %v to %v", keys, to)
	}
}

func TestRegressionLateOldBootDoesNotRevertNewer(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	join := func(conn, boot string) {
		ev := frameEv("frame", testPK, "phx_join", "realtime:r", "1", "r1", map[string]any{})
		ev.Conn = conn
		ev.Gateway = realtime.GatewayRef{ID: "gw1", Boot: boot, URL: "http://gw1"}
		if _, err := eng.Event(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	join("new", "b2")
	join("late", "b1")
	if b := str(env.rows(`SELECT boot FROM realtime.gateways WHERE id = 'gw1'`)[0]["boot"]); b != "b2" {
		t.Fatalf("boot reverted to %s", b)
	}
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1")); err != nil {
		t.Fatal(err)
	}
	if b := str(env.rows(`SELECT boot FROM realtime.gateways WHERE id = 'gw1'`)[0]["boot"]); b != "b2" {
		t.Fatalf("stale lease reverted boot to %s", b)
	}
	if got := env.conns(); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("late-boot row must be swept, rows %v", got)
	}
}

func TestStaleBootReplacedOnceItsLeaseExpired(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "z9")); err != nil {
		t.Fatal(err)
	}
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute'`)
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "a1")); err != nil {
		t.Fatal(err)
	}
	if b := str(env.rows(`SELECT boot FROM realtime.gateways WHERE id = 'gw1'`)[0]["boot"]); b != "a1" {
		t.Fatalf("boot %s", b)
	}
}

func TestRegressionDottedGatewayID(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw.a.b.c", nil)
	mustEvent(t, eng, "gw.a.b.c", "dotted", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	mustEvent(t, eng, "gw.a", "prefix", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	if _, err := eng.Lease(context.Background(), leaseReq("gw.a.b.c", "b2")); err != nil {
		t.Fatal(err)
	}
	if got := env.conns(); !slices.Equal(got, []string{"prefix"}) {
		t.Fatalf("rows %v", got)
	}
}

func TestRegressionSweepMoreThan5000(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	env.insertRows(12000, "dead", "b1")
	deadline := time.Now().Add(2 * time.Minute)
	for env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("rows left after 2 minutes of sweeps")
		}
		start := time.Now()
		eng.s.sw.sweep(context.Background(), "")
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("one sweep took %v, budget is 2s", d)
		}
	}
}

func TestRegressionSweepOrphanRowsWithoutGatewayRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, presence_enabled, presence_key, joined_at, host)
SELECT 'orph' || g, 'realtime:r', false, '1', 'never-registered', 'b1', '2.0.0', 'anon', true, 'k' || g, now() - interval '1 hour', 'h.example.com' FROM generate_series(1, 3) g`)
	env.exec(`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
SELECT 'orph' || g, 'realtime:r', false, 'k' || g, 'r' || g, '{}' FROM generate_series(1, 3) g`)
	joinPresent(t, eng, "gw1", "live", "realtime:r", "live")
	resetSender(env)
	eng.MaybeSweep(context.Background(), "")
	if got := env.conns(); !slices.Equal(got, []string{"live"}) {
		t.Fatalf("rows %v", got)
	}
	if keys, to := presenceLeaves(env); !slices.Equal(keys, []string{"k1", "k2", "k3"}) || !to["live"] {
		t.Fatalf("leaves %v to %v", keys, to)
	}
}

func TestSweepDeletesLongExpiredGatewayRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	env.exec(`INSERT INTO realtime.gateways VALUES ('old', 'b1', 'http://old', now() - interval '11 minutes'), ('recent', 'b1', 'http://r', now() - interval '2 minutes')`)
	eng.s.sw.boots["old"] = "b1"
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	eng.s.sw.sweep(context.Background(), "")
	ids := env.rows(`SELECT id FROM realtime.gateways ORDER BY id`)
	if len(ids) != 2 || str(ids[0]["id"]) != "gw1" || str(ids[1]["id"]) != "recent" {
		t.Fatalf("gateways %v", ids)
	}
	var sb strings.Builder
	eng.s.d.Metrics.WriteProm(&sb)
	if !strings.Contains(sb.String(), "instancez_realtime_gateway_leases_expired_total 1\n") {
		t.Fatalf("expired counter missing:\n%s", sb.String())
	}
	if _, ok := eng.s.sw.boots["old"]; ok {
		t.Fatal("expired gateway boot not pruned")
	}
}

func TestLeaseRecomputesFanout(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	mustEvent(t, eng, "gw2", "c2", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	req := leaseReq("gw1", "b1", [3]string{"c1", "realtime:r", "1"})

	resp, err := eng.Lease(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if ops := opsOf(realtime.Result{Channels: resp.Channels}, "fanout"); len(ops) != 1 || ops[0].Topic != "realtime:r" || ops[0].Fanout != "serve" {
		t.Fatalf("want serve, got %v", resp.Channels)
	}
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = 'gw2'`)
	resp, err = eng.Lease(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if ops := opsOf(realtime.Result{Channels: resp.Channels}, "fanout"); len(ops) != 1 || ops[0].Fanout != "local" {
		t.Fatalf("want local after gw2 died, got %v", resp.Channels)
	}
}

func TestLeaseWithNoChannelsAndNoRows(t *testing.T) {
	env := itSetup(t)
	resp, err := env.engine("gw1", nil).Lease(context.Background(), leaseReq("gw1", "b1"))
	if err != nil || len(resp.Missing) != 0 || len(resp.Channels) != 0 {
		t.Fatalf("%+v %v", resp, err)
	}
}

func presenceDiffTo(conns ...string) []realtime.Outbound {
	to := make([]realtime.Recipient, len(conns))
	for i, c := range conns {
		to[i] = realtime.Recipient{Conn: c, Topic: "realtime:r", JoinRef: "1"}
	}
	return []realtime.Outbound{{Event: "presence_diff", Data: []byte(`{}`), To: to}}
}

func batchesOf(env *itEnv, url string) []realtime.Batch {
	env.sender.mu.Lock()
	defer env.sender.mu.Unlock()
	return slices.Clone(env.sender.batches[url])
}

func TestReaperDeliversLeavesAndFanoutToLiveGatewaysOnly(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", "realtime:r", "k1")
	joinPresent(t, eng, "gw2", "c2", "realtime:r", "k2")
	env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, presence_enabled, presence_key)
VALUES ('dead1', 'realtime:r', false, '1', 'dead', 'b1', '2.0.0', 'anon', true, 'kd')`)
	env.exec(`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta) VALUES ('dead1', 'realtime:r', false, 'kd', 'rd', '{}')`)
	env.sender.mu.Lock()
	env.sender.batches = nil
	env.sender.mu.Unlock()

	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1", [3]string{"c1", "realtime:r", "1"})); err != nil {
		t.Fatal(err)
	}
	var msgs []realtime.Outbound
	var ops []realtime.ChannelOp
	for _, b := range batchesOf(env, "http://gw2") {
		if b.Host != "h.example.com" {
			t.Fatalf("host %q", b.Host)
		}
		msgs, ops = append(msgs, b.Messages...), append(ops, b.Channels...)
	}
	if len(msgs) != 1 || msgs[0].Event != "presence_diff" || len(msgs[0].To) != 1 || msgs[0].To[0].Conn != "c2" {
		t.Fatalf("gw2 messages %+v", msgs)
	}
	if len(ops) != 1 || ops[0].Op != "fanout" || ops[0].Topic != "realtime:r" || ops[0].Fanout != "serve" {
		t.Fatalf("gw2 channels %+v", ops)
	}
	for _, b := range batchesOf(env, "http://gw1") {
		if len(b.Channels) != 0 {
			t.Fatalf("caller must not get fanout over /send: %+v", b.Channels)
		}
		if len(b.Messages) != 1 || b.Messages[0].To[0].Conn != "c1" {
			t.Fatalf("gw1 messages %+v", b.Messages)
		}
	}
}

func TestDeliverDropsRecipientsOnExpiredGateways(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw2", "c2", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	mustEvent(t, eng, "gw3", "c3", "phx_join", "realtime:r", "1", map[string]any{}, testPK)
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = 'gw3'`)
	env.sender.mu.Lock()
	env.sender.batches = nil
	env.sender.mu.Unlock()

	eng.s.r.deliver(withHost(context.Background(), "h"), presenceDiffTo("c2", "c3", "nobody"))
	if len(batchesOf(env, "http://gw3")) != 0 {
		t.Fatal("expired gateway must get nothing")
	}
	gw2 := batchesOf(env, "http://gw2")
	if len(gw2) != 1 || len(gw2[0].Messages) != 1 || len(gw2[0].Messages[0].To) != 1 || gw2[0].Messages[0].To[0].Conn != "c2" {
		t.Fatalf("gw2 %+v", gw2)
	}
}

func TestDeliverWithNoRecipientsSendsNothing(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	eng.s.r.deliver(context.Background(), nil)
	eng.s.r.deliver(context.Background(), []realtime.Outbound{{Event: "x"}})
	if len(env.sender.batches) != 0 {
		t.Fatal("unexpected send")
	}
}

func TestLeaseDoesNotReapOtherHostsRows(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	env.insertRows(2, "gw1", "b1")
	env.exec(`UPDATE realtime.subscriptions SET host = 'other.example.com'`)
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1")); err != nil {
		t.Fatal(err)
	}
	if n := env.count(`SELECT count(*) AS n FROM realtime.subscriptions`); n != 2 {
		t.Fatalf("a lease for one host reaped another host's rows: %d left", n)
	}
}

func TestLeaseMissingIgnoresRejoinWithNewJoinRef(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:r", "2", map[string]any{}, testPK)
	resp, err := eng.Lease(context.Background(), leaseReq("gw1", "b1", [3]string{"c1", "realtime:r", "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Missing) != 1 || resp.Missing[0] != [3]string{"c1", "realtime:r", "1"} {
		t.Fatalf("the stale join_ref must be reported with its own ref: %v", resp.Missing)
	}
}
