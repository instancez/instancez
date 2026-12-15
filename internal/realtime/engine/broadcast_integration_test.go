//go:build integration

package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func bcPolicies(persist bool) []domain.RealtimePolicy {
	ps := []domain.RealtimePolicy{
		{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "realtime.topic() like 'room%'"},
		{Operations: []string{"insert"}, Extensions: []string{"broadcast"}, WithCheck: "realtime.topic() = 'room'"},
	}
	if persist {
		ps = append(ps, domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "realtime.topic() = 'room'"})
	}
	return ps
}

func bcEnv(t testing.TB, policies ...domain.RealtimePolicy) *dEnv {
	cfg := &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Policies: policies}}
	return dSetup(t, cfg)
}

func (d *dEnv) bcJoin(eng *Engine, gw, conn, topic string, private bool, bcfg map[string]any) realtime.Result {
	d.t.Helper()
	cfg := map[string]any{"private": private, "broadcast": bcfg}
	payload := map[string]any{"config": cfg}
	if private {
		payload["access_token"] = d.tokenFor(userA)
	}
	res := mustEvent(d.t, eng, gw, conn, "phx_join", "realtime:"+topic, "1", payload, testPK)
	if status, resp := replyOf(d.t, res); status != "ok" {
		d.t.Fatalf("join %s: %s %v", conn, status, resp)
	}
	return res
}

func (d *dEnv) bcSend(eng *Engine, gw, conn, topic string, payload any) realtime.Result {
	d.t.Helper()
	return mustEvent(d.t, eng, gw, conn, "broadcast", "realtime:"+topic, "1", payload, testPK)
}

func bp(event string, payload any, meta any) map[string]any { return bcast(event, payload, meta) }

func (d *dEnv) delivered(url string) []realtime.Outbound {
	d.sender.mu.Lock()
	defer d.sender.mu.Unlock()
	var out []realtime.Outbound
	for _, b := range d.sender.batches[url] {
		out = append(out, b.Messages...)
	}
	return out
}

func (d *dEnv) exec(sql string) {
	d.t.Helper()
	if _, err := d.owner.Exec(context.Background(), sql); err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
}

func (d *dEnv) storedRows() []map[string]any {
	return d.rows(`SELECT topic, extension, event, private, skip_broadcast, payload::text AS payload, id::text AS id,
  extract(epoch FROM expires_at - inserted_at)::int AS ttl FROM realtime.messages WHERE extension = 'broadcast' AND expires_at <> '-infinity' ORDER BY inserted_at`)
}

func TestServePathWriteDenied(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, nil))
	if got := ackErr(t, res); got != "unauthorized" {
		t.Fatalf("ack = %q", got)
	}
	if len(d.delivered("http://gw2")) != 0 {
		t.Fatal("denied sender delivered")
	}
}

func TestServePathDeliversAcrossGateways(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw1", "local", "room", true, nil)
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", map[string]any{"k": " v "}, nil))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("ack %s", status)
	}
	if local := broadcastsTo(res); len(local) != 1 || local[0].To[0].Conn != "local" {
		t.Fatalf("local share %+v", local)
	}
	if got := d.delivered("http://gw2"); len(got) != 1 || got[0].To[0].Conn != "rx" || string(got[0].Data) != `{"event":"e","payload":{"k":" v "}}` {
		t.Fatalf("remote %+v", got)
	}
}

func TestPersistedStoredWithMetaAndTTL(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", map[string]any{"a": 1}, map[string]any{"persist": map[string]any{"ttl": 90}}))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("ack %s", status)
	}
	rows := d.storedRows()
	if len(rows) != 1 || rows[0]["skip_broadcast"] != true || rows[0]["ttl"].(int32) != 90 || rows[0]["topic"] != "room" || rows[0]["private"] != true {
		t.Fatalf("rows = %v", rows)
	}
	got := d.delivered("http://gw2")
	if len(got) != 1 || string(got[0].Meta) != fmt.Sprintf(`{"id":"%s"}`, rows[0]["id"]) {
		t.Fatalf("delivery %+v", got)
	}
}

func TestPersistedBinaryAndNullPayload(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	ev := frameEv("frame", testPK, "broadcast", "realtime:room", "1", "r1", nil)
	ev.Conn, ev.Frame.Payload = "tx", json.RawMessage(`{"type":"broadcast","event":"b","meta":{"persist":true}}`)
	ev.Frame.Binary, ev.Frame.PayloadB64 = true, base64.StdEncoding.EncodeToString([]byte{0, 255, 7})
	if res, err := eng.Event(context.Background(), ev); err != nil {
		t.Fatal(err)
	} else if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("binary ack %s", status)
	}
	d.bcSend(eng, "gw1", "tx", "room", bp("n", nil, map[string]any{"persist": true}))
	bin := d.rows(`SELECT encode(binary_payload, 'hex') AS h FROM realtime.messages WHERE event = 'b'`)
	nul := d.rows(`SELECT payload::text AS p FROM realtime.messages WHERE event = 'n'`)
	if len(bin) != 1 || bin[0]["h"] != "00ff07" || len(nul) != 1 || nul[0]["p"] != "null" {
		t.Fatalf("bin=%v null=%v", bin, nul)
	}
}

func TestPersistPublicDeliveredNotStoredIT(t *testing.T) {
	d := bcEnv(t)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "pub", false, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "pub", false, nil)
	res := d.bcSend(eng, "gw1", "tx", "pub", bp("e", 1, map[string]any{"persist": true}))
	if got := ackErr(t, res); got != "persistence_unauthorized" {
		t.Fatalf("ack = %q", got)
	}
	if len(d.delivered("http://gw2")) != 1 || len(d.storedRows()) != 0 {
		t.Fatalf("delivered=%d stored=%d", len(d.delivered("http://gw2")), len(d.storedRows()))
	}
}

func TestPersistWithoutPersistencePolicyIT(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, map[string]any{"persist": true}))
	if got := ackErr(t, res); got != "persistence_unauthorized" {
		t.Fatalf("ack = %q", got)
	}
	if len(d.delivered("http://gw2")) != 1 || len(d.storedRows()) != 0 {
		t.Fatal("message must be delivered and not stored")
	}
}

func TestPersistedInsertCreatesMissingPartition(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	today := time.Now().UTC().Format("2006_01_02")
	for _, r := range d.rows(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = 'realtime.messages'::regclass`) {
		d.exec(fmt.Sprintf(`DROP TABLE realtime.%q`, r["relname"]))
	}
	if n := d.count(`SELECT count(*) AS n FROM pg_inherits WHERE inhparent = 'realtime.messages'::regclass`); n != 0 {
		t.Fatalf("partitions left: %d", n)
	}
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, map[string]any{"persist": true}))
	if status, _ := replyOf(t, res); status != "ok" || len(d.storedRows()) != 1 {
		t.Fatalf("status=%s rows=%d (partition messages_%s)", status, len(d.storedRows()), today)
	}
}

func TestSkipBroadcastNotRedelivered(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, map[string]any{"persist": true}))
	rows, _ := d.write(`INSERT INTO realtime.messages (topic, extension, payload, event, private, skip_broadcast) VALUES ('room', 'broadcast', '1', 'e', true, true)`)
	for _, r := range rows {
		if r.Kind == 'B' {
			t.Fatal("skip_broadcast row was captured")
		}
	}
	eng.Dispatch(WithHost(context.Background(), "h"), rows, nil)
	if n := len(d.delivered("http://gw2")); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}

func TestRegressionPersistedNotDoubleDelivered(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true, "self": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	res := d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, map[string]any{"persist": true}))
	if len(broadcastsTo(res)) != 1 || len(d.delivered("http://gw2")) != 1 {
		t.Fatalf("local=%d remote=%d, want 1 each", len(broadcastsTo(res)), len(d.delivered("http://gw2")))
	}
}

func TestSelfExcludedUnlessSelf(t *testing.T) {
	for _, self := range []bool{false, true} {
		d := bcEnv(t, bcPolicies(false)...)
		eng := d.eng("gw1", d.req)
		d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"self": self})
		d.bcJoin(eng, "gw2", "rx", "room", true, nil)
		res := d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, nil))
		if got := len(broadcastsTo(res)) == 1; got != self {
			t.Fatalf("self=%v delivered to sender=%v", self, got)
		}
	}
}

func TestRecipientQueryFilters(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, nil)
	d.bcJoin(eng, "gw2", "ok", "room", true, nil)
	d.bcJoin(eng, "gw2", "norx", "room", true, nil)
	d.bcJoin(eng, "gw2", "pub", "room", false, nil)
	d.bcJoin(eng, "gw3", "deadgw", "room", true, nil)
	d.exec(`UPDATE realtime.subscriptions SET can_read = false WHERE conn_id = 'norx'`)
	d.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = 'gw3'`)
	d.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role, token_exp)
  VALUES ('expired', 'realtime:room', true, '1', 'gw2', 'b1', '2.0.0', 'authenticated', now() - interval '1 second')`)
	d.bcSend(eng, "gw1", "tx", "room", bp("e", 1, nil))
	var conns []string
	for _, m := range d.delivered("http://gw2") {
		for _, r := range m.To {
			conns = append(conns, r.Conn)
		}
	}
	slices.Sort(conns)
	if fmt.Sprint(conns) != "[ok]" || len(d.delivered("http://gw3")) != 0 {
		t.Fatalf("recipients %v", conns)
	}
}

func (d *dEnv) sendSQL(eng *Engine, sqls ...string) {
	d.t.Helper()
	rows, gens := d.write(sqls...)
	eng.Dispatch(WithHost(context.Background(), "h"), rows, gens)
}

func TestRealtimeSendFromRPCDelivered(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	d.bcJoin(eng, "gw2", "pubrx", "room", false, nil)
	d.sendSQL(eng, `SELECT realtime.send('{"a":1}'::jsonb, 'ev', 'room', true)`, `SELECT realtime.send_binary('\x00ff'::bytea, 'bin', 'room', true)`)
	got := d.delivered("http://gw2")
	if len(got) != 2 {
		t.Fatalf("delivered %d, want 2", len(got))
	}
	for _, m := range got {
		if len(m.To) != 1 || m.To[0].Conn != "rx" {
			t.Fatalf("private message reached %+v", m.To)
		}
		var meta struct{ ID string }
		if err := json.Unmarshal(m.Meta, &meta); err != nil || meta.ID == "" {
			t.Fatalf("meta = %s", m.Meta)
		}
	}
	var bin *realtime.Outbound
	for i, m := range got {
		if m.BinaryB64 != "" {
			bin = &got[i]
		}
	}
	if bin == nil || bin.BinaryB64 != "AP8=" {
		t.Fatalf("binary delivery %+v", got)
	}
}

func TestRealtimeSendPolicyDeniedNotDelivered(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw2", "rx", "roomx", true, nil)
	ctx := context.Background()
	rctx, err := d.req.WithRLS(ctx, sessionFor("authenticated", userA, "", nil))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := d.req.Begin(rctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SET LOCAL realtime.capture = 'on'`, `SELECT realtime.send('1'::jsonb, 'ev', 'roomx', true)`, `SELECT realtime.send('2'::jsonb, 'ok', 'room', true)`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rows, gens, err := tx.(domain.CaptureDrainer).DrainCapture(ctx)
	if err != nil || tx.Commit(ctx) != nil {
		t.Fatalf("drain/commit: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("captured %d rows, want only the permitted insert", len(rows))
	}
	eng.Dispatch(WithHost(ctx, "h"), rows, gens)
	if len(d.delivered("http://gw2")) != 0 {
		t.Fatal("denied insert was delivered")
	}
}

func TestRealtimeSendRollbackNotDelivered(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	d.sendSQL(eng, `SAVEPOINT s`, `SELECT realtime.send('1'::jsonb, 'gone', 'room', true)`, `ROLLBACK TO s`, `SELECT realtime.send('2'::jsonb, 'kept', 'room', true)`)
	got := d.delivered("http://gw2")
	if len(got) != 1 || string(got[0].Data) != `{"event":"kept","payload":2}` {
		t.Fatalf("delivered %+v", got)
	}
}

func TestRealtimeSendZeroByteBinary(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	d.sendSQL(eng, `SELECT realtime.send_binary(''::bytea, 'empty', 'room', true)`)
	got := d.delivered("http://gw2")
	if len(got) != 1 || !got[0].Binary || got[0].BinaryB64 != "" {
		t.Fatalf("delivered %+v", got)
	}
}

func TestRealtimeSendOversizeDropped(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)...)
	d.cfg.Store(&domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Policies: bcPolicies(false), Limits: domain.RealtimeLimits{MaxPayload: ptr("10")}}})
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	d.sendSQL(eng, `SELECT realtime.send('"0123456789abcdef"'::jsonb, 'big', 'room', true)`, `SELECT realtime.send('1'::jsonb, 'small', 'room', true)`)
	got := d.delivered("http://gw2")
	if len(got) != 1 || string(got[0].Data) != `{"event":"small","payload":1}` {
		t.Fatalf("delivered %+v", got)
	}
}

func TestGrantFromAuthorizeIT(t *testing.T) {
	for _, persist := range []bool{true, false} {
		d := bcEnv(t, bcPolicies(persist)...)
		eng := d.eng("gw1", d.req)
		res := d.bcJoin(eng, "gw1", "tx", "room", true, nil)
		g := opsOf(res, "set")[0].Grant
		rows := d.rows(`SELECT can_read, can_write, can_persist FROM realtime.subscriptions WHERE conn_id = 'tx'`)
		if !g.Read || !g.Write || rows[0]["can_read"] != true || rows[0]["can_write"] != true || rows[0]["can_persist"] != persist {
			t.Fatalf("persist=%v grant=%+v row=%v", persist, g, rows[0])
		}
		res = d.bcJoin(eng, "gw1", "other", "roomx", true, nil)
		g = opsOf(res, "set")[0].Grant
		rows = d.rows(`SELECT can_write, can_persist FROM realtime.subscriptions WHERE conn_id = 'other'`)
		if !g.Read || g.Write || rows[0]["can_write"] != false || rows[0]["can_persist"] != false {
			t.Fatalf("read-only topic: grant=%+v row=%v", g, rows[0])
		}
	}
}

func BenchmarkPersistedSend(b *testing.B) {
	d := bcEnv(b, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	d.bcJoin(eng, "gw2", "rx", "room", true, nil)
	frame := bp("e", map[string]any{"k": "v"}, map[string]any{"persist": true})
	var lat []time.Duration
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		d.bcSend(eng, "gw1", "tx", "room", frame)
		lat = append(lat, time.Since(start))
	}
	slices.Sort(lat)
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds())/1000, "p50-ms")
}
