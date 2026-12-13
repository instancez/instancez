//go:build integration

package engine

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/realtime"
)

func (d *dEnv) seed(topic, event, payload string, private bool, ageSec int, expiresInSec *int) {
	d.t.Helper()
	exp := "NULL"
	if expiresInSec != nil {
		exp = fmt.Sprintf("timezone('utc', clock_timestamp()) + interval '%d seconds'", *expiresInSec)
	}
	d.exec(`SELECT realtime._ensure_partition()`)
	d.exec(fmt.Sprintf(`INSERT INTO realtime.messages (topic, extension, payload, event, private, skip_broadcast, inserted_at, expires_at)
VALUES ('%s', 'broadcast', '%s'::jsonb, '%s', %t, true, timezone('utc', clock_timestamp()) - interval '%d seconds', %s)`,
		topic, payload, event, private, ageSec, exp))
}

func replayedMsgs(res realtime.Result) []realtime.Outbound {
	var out []realtime.Outbound
	for _, m := range res.Messages {
		if m.Event == "broadcast" {
			out = append(out, m)
		}
	}
	return out
}

func replayJoinRes(d *dEnv, eng *Engine, conn, topic string, replay map[string]any) realtime.Result {
	d.t.Helper()
	return d.bcJoin(eng, "gw1", conn, topic, true, map[string]any{"replay": replay})
}

func TestPersistAndReplay(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	for i := 1; i <= 30; i++ {
		d.seed("room", "e", fmt.Sprintf(`{"n":%d}`, i), true, 1000-i, nil)
	}
	eng := d.eng("gw1", d.req)
	got := replayedMsgs(replayJoinRes(d, eng, "c1", "room", map[string]any{"limit": 25}))
	if len(got) != 25 {
		t.Fatalf("got %d messages", len(got))
	}
	for i, m := range got {
		want := fmt.Sprintf(`{"event":"e","payload":{"n": %d}}`, i+6)
		if string(m.Data) != want || !strings.Contains(string(m.Meta), `"replayed":true`) || !strings.Contains(string(m.Meta), `"id":"`) {
			t.Fatalf("msg %d = %s %s", i, m.Data, m.Meta)
		}
	}
	if def := replayedMsgs(replayJoinRes(d, eng, "c2", "room", map[string]any{})); len(def) != 25 {
		t.Fatalf("default limit gave %d", len(def))
	}
	if one := replayedMsgs(replayJoinRes(d, eng, "c3", "room", map[string]any{"limit": 0})); len(one) != 1 || !strings.Contains(string(one[0].Data), `"n": 30`) {
		t.Fatalf("limit 0 must clamp to 1, newest: %+v", one)
	}
	if all := replayedMsgs(replayJoinRes(d, eng, "c4", "room", map[string]any{"limit": 1000})); len(all) != 30 {
		t.Fatalf("limit 1000 gave %d", len(all))
	}
}

func TestReplayServePathRoundTrip(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "tx", "room", true, map[string]any{"ack": true})
	for i := 1; i <= 3; i++ {
		d.bcSend(eng, "gw1", "tx", "room", bp("e", map[string]any{"i": i}, map[string]any{"persist": true}))
	}
	d.bcSend(eng, "gw1", "tx", "room", bp("unpersisted", 1, nil))
	got := replayedMsgs(replayJoinRes(d, eng, "late", "room", map[string]any{}))
	if len(got) != 3 {
		t.Fatalf("got %d, want the 3 persisted", len(got))
	}
	for i, m := range got {
		if string(m.Data) != fmt.Sprintf(`{"event":"e","payload":{"i": %d}}`, i+1) {
			t.Fatalf("msg %d = %s", i, m.Data)
		}
	}
}

func TestReplayRespectsExpiresAt(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	past, future := -60, 3600
	d.seed("room", "expired", `1`, true, 100, &past)
	d.seed("room", "live", `2`, true, 90, &future)
	d.seed("room", "forever", `3`, true, 80, nil)
	d.exec(`INSERT INTO realtime.messages (topic, extension, payload, event, private, skip_broadcast, expires_at)
VALUES ('room', 'broadcast', '4', 'sealed', true, true, '-infinity')`)
	got := replayedMsgs(replayJoinRes(d, d.eng("gw1", d.req), "c1", "room", map[string]any{}))
	var events []string
	for _, m := range got {
		events = append(events, string(m.Data))
	}
	if len(got) != 2 || !strings.Contains(events[0], `"live"`) || !strings.Contains(events[1], `"forever"`) {
		t.Fatalf("got %v", events)
	}
}

func TestReplayNeverReturnsAuthorizeProbes(t *testing.T) {
	d := bcEnv(t, bcPolicies(true)...)
	eng := d.eng("gw1", d.req)
	d.bcJoin(eng, "gw1", "probe", "room", true, nil)
	if got := replayedMsgs(replayJoinRes(d, eng, "c1", "room", map[string]any{})); len(got) != 0 {
		t.Fatalf("probe rows replayed: %+v", got)
	}
}

func TestReplayFiltersTopicPrivacyAndSince(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	d.seed("room", "old", `1`, true, 3600, nil)
	d.seed("room", "new", `2`, true, 5, nil)
	d.seed("room", "public", `3`, false, 5, nil)
	d.seed("room2", "other", `4`, true, 5, nil)
	eng := d.eng("gw1", d.req)
	since := time.Now().Add(-time.Minute).UnixMilli()
	got := replayedMsgs(replayJoinRes(d, eng, "c1", "room", map[string]any{"since": since}))
	if len(got) != 1 || !strings.Contains(string(got[0].Data), `"new"`) {
		t.Fatalf("since: %+v", got)
	}
	if all := replayedMsgs(replayJoinRes(d, eng, "c2", "room", map[string]any{"since": 0})); len(all) != 2 {
		t.Fatalf("since 0 gave %d, want old+new only", len(all))
	}
}

func TestReplaySinceFuture(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	d.seed("room", "e", `1`, true, 5, nil)
	eng := d.eng("gw1", d.req)
	for _, since := range []int64{time.Now().Add(time.Hour).UnixMilli(), 9223372036854775807} {
		if got := replayedMsgs(replayJoinRes(d, eng, "c1", "room", map[string]any{"since": since})); len(got) != 0 {
			t.Fatalf("since %d returned %d", since, len(got))
		}
	}
}

func TestReplayBinaryRoundTrip(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	d.exec(`SELECT realtime._ensure_partition()`)
	d.exec(`INSERT INTO realtime.messages (topic, extension, binary_payload, event, private, skip_broadcast)
VALUES ('room', 'broadcast', '\x00ff10'::bytea, 'bin', true, true), ('room', 'broadcast', ''::bytea, 'empty', true, true)`)
	got := replayedMsgs(replayJoinRes(d, d.eng("gw1", d.req), "c1", "room", map[string]any{}))
	if len(got) != 2 {
		t.Fatalf("got %d", len(got))
	}
	byEvent := map[string]realtime.Outbound{}
	for _, m := range got {
		byEvent[string(m.Data)] = m
	}
	bin, empty := byEvent[`{"event":"bin"}`], byEvent[`{"event":"empty"}`]
	if !bin.Binary || bin.BinaryB64 != base64.StdEncoding.EncodeToString([]byte{0, 0xff, 0x10}) || !empty.Binary || empty.BinaryB64 != "" {
		t.Fatalf("binary: %+v %+v", bin, empty)
	}
}

func TestReplayWithoutReadRejectedRealSQL(t *testing.T) {
	d := bcEnv(t)
	d.seed("room", "e", `1`, true, 5, nil)
	cfg := map[string]any{"private": true, "broadcast": map[string]any{"replay": map[string]any{}}}
	res := mustEvent(t, d.eng("gw1", d.req), "gw1", "c1", "phx_join", "realtime:room", "1",
		map[string]any{"config": cfg, "access_token": d.tokenFor(userA)}, testPK)
	status, resp := replyOf(t, res)
	if status != "error" || len(replayedMsgs(res)) != 0 || !strings.HasPrefix(fmt.Sprint(resp["reason"]), "Unauthorized:") {
		t.Fatalf("got %s %v", status, resp)
	}
}

func TestReplayUsesIndexOneQuery(t *testing.T) {
	d := bcEnv(t, bcPolicies(false)[0])
	d.seed("room", "e", `1`, true, 5, nil)
	ctx := context.Background()
	tx, err := d.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN `+sqlReplay, "room", int64(0), 25)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for _, r := range rows {
		plan.WriteString(fmt.Sprint(r["QUERY PLAN"]) + "\n")
	}
	if !strings.Contains(plan.String(), "_topic_inserted_at_coalesce_idx") || strings.Contains(plan.String(), "Seq Scan") {
		t.Fatalf("replay index not used:\n%s", plan.String())
	}

	eng, cdb := d.countingEngine("gw1")
	d.bcJoin(eng, "gw1", "warm", "room0", true, nil)
	b0 := cdb.stmts.Load()
	d.bcJoin(eng, "gw1", "plain", "room1", true, nil)
	b1 := cdb.stmts.Load()
	d.bcJoin(eng, "gw1", "c1", "room2", true, map[string]any{"replay": map[string]any{}})
	if plain, withReplay := b1-b0, cdb.stmts.Load()-b1; withReplay != plain+1 {
		t.Fatalf("plain join %d statements, replay join %d, want one more", plain, withReplay)
	}
}

func BenchmarkReplay100(b *testing.B) {
	d := bcEnv(b, bcPolicies(false)[0])
	for i := 0; i < 100; i++ {
		d.seed("room", "e", `{"k":"v"}`, true, 1000-i, nil)
	}
	eng := d.eng("gw1", d.req)
	join := map[string]any{"config": map[string]any{"private": true, "broadcast": map[string]any{"replay": map[string]any{"limit": 100}}},
		"access_token": d.tokenFor(userA)}
	b.ResetTimer()
	for b.Loop() {
		res := mustEvent(b, eng, "gw1", "c1", "phx_join", "realtime:room", "1", join, testPK)
		if n := len(replayedMsgs(res)); n != 100 {
			b.Fatalf("replayed %d", n)
		}
	}
}
