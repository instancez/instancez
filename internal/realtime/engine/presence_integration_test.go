//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type countDB struct {
	domain.Database
	mu      sync.Mutex
	sqls    []string
	begins  int
	batches int
	before  func(sql string)
	after   func(sql string)
}

type countTx struct {
	domain.Tx
	c *countDB
}

func (c *countDB) Begin(ctx context.Context) (domain.Tx, error) {
	c.mu.Lock()
	c.begins++
	c.mu.Unlock()
	tx, err := c.Database.Begin(ctx)
	return &countTx{Tx: tx, c: c}, err
}

func (c *countDB) note(sql string) {
	c.mu.Lock()
	c.sqls = append(c.sqls, sql)
	c.mu.Unlock()
}

func (c *countDB) reset() {
	c.mu.Lock()
	c.sqls, c.begins, c.batches = nil, 0, 0
	c.mu.Unlock()
}

func (c *countDB) stmts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sqls) + c.batches
}

func (c *countDB) count(sql string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.sqls {
		if s == sql {
			n++
		}
	}
	return n
}

func (t *countTx) Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	t.c.note(sql)
	if t.c.before != nil {
		t.c.before(sql)
	}
	rows, err := t.Tx.Query(ctx, sql, args...)
	if t.c.after != nil {
		t.c.after(sql)
	}
	return rows, err
}

func (t *countTx) QuerySessions(ctx context.Context, s []domain.SessionStmt, to time.Duration) ([][]map[string]any, error) {
	t.c.mu.Lock()
	t.c.batches++
	t.c.mu.Unlock()
	return t.Tx.QuerySessions(ctx, s, to)
}

func (t *countTx) QueryRow(ctx context.Context, sql string, args ...any) (map[string]any, error) {
	t.c.note(sql)
	return t.Tx.QueryRow(ctx, sql, args...)
}

func (t *countTx) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	t.c.note(sql)
	return t.Tx.Exec(ctx, sql, args...)
}

const roomTopic = "realtime:room"

func presJoin(extra map[string]any) map[string]any {
	return map[string]any{"config": merge(map[string]any{"presence": map[string]any{"enabled": true}}, extra)}
}

func joinPresent(t testing.TB, eng *Engine, gw, conn, topic, key string) realtime.Result {
	t.Helper()
	cfg := map[string]any{"enabled": true}
	if key != "" {
		cfg["key"] = key
	}
	res := mustEvent(t, eng, gw, conn, "phx_join", topic, "1", map[string]any{"config": map[string]any{"presence": cfg}}, testPK)
	if status, resp := replyOf(t, res); status != "ok" {
		t.Fatalf("join %s: %s %v", conn, status, resp)
	}
	return res
}

func presFrame(t testing.TB, eng *Engine, gw, conn, topic, event string, meta any) realtime.Result {
	t.Helper()
	p := map[string]any{"type": "presence", "event": event}
	if meta != nil {
		p["payload"] = meta
	}
	res, err := itEvent(eng, gw, conn, "presence", topic, "1", "p1", p, testPK)
	if err != nil {
		t.Fatalf("presence %s: %v", event, err)
	}
	return res
}

func msgsNamed(res realtime.Result, event string) []realtime.Outbound {
	var out []realtime.Outbound
	for _, m := range res.Messages {
		if m.Event == event {
			out = append(out, m)
		}
	}
	return out
}

func metasOf(t testing.TB, raw json.RawMessage, section, key string) []map[string]any {
	t.Helper()
	var d map[string]map[string]struct {
		Metas []map[string]any `json:"metas"`
	}
	if section == "" {
		var s map[string]struct {
			Metas []map[string]any `json:"metas"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return s[key].Metas
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return d[section][key].Metas
}

// sentDiffs returns presence_diff payloads the fake sender delivered to conn via url.
func sentDiffs(env *itEnv, url, conn string) []json.RawMessage {
	var out []json.RawMessage
	for _, b := range batchesOf(env, url) {
		for _, m := range b.Messages {
			if m.Event != "presence_diff" {
				continue
			}
			for _, r := range m.To {
				if r.Conn == conn {
					out = append(out, m.Data)
				}
			}
		}
	}
	return out
}

func diffTo(res realtime.Result, conn string) []json.RawMessage {
	var out []json.RawMessage
	for _, m := range msgsNamed(res, "presence_diff") {
		for _, r := range m.To {
			if r.Conn == conn {
				out = append(out, m.Data)
			}
		}
	}
	return out
}

func TestTrackUntrackRoundTrip(t *testing.T) {
	env := itSetup(t)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")

	cdb.reset()
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"name": "Ada"})
	if status, _ := replyOf(t, res); status != "ok" || cdb.count(sqlPresence) != 1 || len(cdb.sqls) != 1 || cdb.begins != 1 {
		t.Fatalf("track: status=%s begins=%d statements=%v", status, cdb.begins, cdb.sqls)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE conn_id = 'c1' AND key = 'ada' AND meta = '{"name":"Ada"}'`) != 1 {
		t.Fatal("presence row missing")
	}
	cdb.reset()
	res = presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	if status, _ := replyOf(t, res); status != "ok" || cdb.count(sqlPresence) != 1 || len(cdb.sqls) != 1 || cdb.begins != 1 {
		t.Fatalf("untrack: status=%s begins=%d statements=%v", status, cdb.begins, cdb.sqls)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("untrack left the row")
	}
}

func TestTrackRateLimitExactAcrossReplicas(t *testing.T) {
	env := itSetup(t)
	a, b := env.engine("gw1", nil), env.engine("gw1", nil)
	joinPresent(t, a, "gw1", "c1", roomTopic, "")
	for i := range 5 {
		eng := []*Engine{a, b}[i%2]
		if status, _ := replyOf(t, presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"i": i})); status != "ok" {
			t.Fatalf("call %d rejected", i+1)
		}
	}
	res := presFrame(t, b, "gw1", "c1", roomTopic, "track", map[string]any{"i": 5})
	got := events(res)
	if len(got) < 2 || got[0] != "system" || got[1] != "phx_close" || data(t, res.Messages[0])["message"] != "Client presence rate limit exceeded" {
		t.Fatalf("sixth call: %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 || env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 0 {
		t.Fatal("rate limited channel must be dropped with its presence")
	}
}

func TestRateLimitCountsUntrackAndWindowResets(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "")
	for i := range 3 {
		presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"i": i})
	}
	presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	env.exec(`UPDATE realtime.subscriptions SET presence_window = now() - interval '31 seconds'`)
	for i := range 5 {
		if status, _ := replyOf(t, presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"i": i})); status != "ok" {
			t.Fatalf("call %d after window reset rejected", i+1)
		}
	}
	if got := events(presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)); got[0] != "system" {
		t.Fatalf("the sixth call in the new window must close: %v", got)
	}
}

func TestRateLimitWindowBoundary(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	spend := func() {
		for i := range 5 {
			if status, _ := replyOf(t, presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"i": i})); status != "ok" {
				t.Fatalf("call %d rejected while spending the window", i+1)
			}
		}
	}
	joinPresent(t, eng, "gw1", "c1", roomTopic, "")
	spend()
	env.exec(`UPDATE realtime.subscriptions SET presence_window = now() - interval '20 seconds'`)
	if got := events(presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})); got[0] != "system" {
		t.Fatalf("20s into the window must still close: %v", got)
	}
	joinPresent(t, eng, "gw1", "c1", roomTopic, "")
	spend()
	env.exec(`UPDATE realtime.subscriptions SET presence_window = now() - interval '31 seconds'`)
	if status, _ := replyOf(t, presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})); status != "ok" {
		t.Fatal("31s into the window must reset")
	}
}

func TestTrackerReceivesOwnDiff(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "1", map[string]any{"config": map[string]any{"presence": map[string]any{"enabled": false, "key": "ada"}}}, testPK)
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"name": "Ada"})
	d := diffTo(res, "c1")
	if len(d) != 1 {
		t.Fatalf("tracker must get its own diff: %v", events(res))
	}
	if m := metasOf(t, d[0], "joins", "ada"); len(m) != 1 || m[0]["name"] != "Ada" || m[0]["phx_ref"] == "" {
		t.Fatalf("diff %s", d[0])
	}
}

func TestTrackEnablesPresenceSendsState(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c2", roomTopic, "bob")
	presFrame(t, eng, "gw1", "c2", roomTopic, "track", map[string]any{"n": "bob"})
	mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "1", map[string]any{}, testPK)
	if len(msgsNamed(mustEvent(t, eng, "gw1", "c3", "phx_join", roomTopic, "1", map[string]any{}, testPK), "presence_state")) != 0 {
		t.Fatal("disabled presence must not send state on join")
	}
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"n": "ada"})
	st := msgsNamed(res, "presence_state")
	if len(st) != 1 || len(metasOf(t, st[0].Data, "", "bob")) != 1 || len(diffTo(res, "c1")) != 1 {
		t.Fatalf("events %v", events(res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = 'c1' AND presence_enabled`) != 1 {
		t.Fatal("track must enable presence")
	}
	res = presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"n": "ada2"})
	if len(msgsNamed(res, "presence_state")) != 0 {
		t.Fatal("state is sent once, when presence turns on")
	}
	if len(diffTo(res, "c3")) != 0 {
		t.Fatal("a conn with presence disabled must not receive diffs")
	}
}

func TestRetrackUpdatesMetaWithPrevRef(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw1", "c2", roomTopic, "bob")
	first := diffTo(presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"s": "on"}), "c2")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"s": "away"})
	d := diffTo(res, "c2")
	if len(first) != 1 || len(d) != 1 {
		t.Fatal("observer must see both diffs")
	}
	oldRef := metasOf(t, first[0], "joins", "ada")[0]["phx_ref"]
	j, l := metasOf(t, d[0], "joins", "ada"), metasOf(t, d[0], "leaves", "ada")
	if len(j) != 1 || j[0]["phx_ref_prev"] != oldRef || j[0]["s"] != "away" || len(l) != 1 || l[0]["phx_ref"] != oldRef || l[0]["s"] != "on" {
		t.Fatalf("update diff %s", d[0])
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 1 {
		t.Fatal("re-track must replace, not add")
	}
}

func TestSameKeyFromTwoSocketsGivesTwoMetas(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw1", "c2", roomTopic, "ada")
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"d": "phone"})
	presFrame(t, eng, "gw1", "c2", roomTopic, "track", map[string]any{"d": "laptop"})
	res := joinPresent(t, eng, "gw1", "c3", roomTopic, "")
	st := msgsNamed(res, "presence_state")
	if len(st) != 1 || len(metasOf(t, st[0].Data, "", "ada")) != 2 {
		t.Fatalf("state %v", st)
	}
	leave := mustEvent(t, eng, "gw1", "c1", "phx_leave", roomTopic, "1", map[string]any{}, testPK)
	d := diffTo(leave, "c3")
	if len(d) != 1 || len(metasOf(t, d[0], "leaves", "ada")) != 1 {
		t.Fatalf("leave of one device: %v", d)
	}
	st = msgsNamed(joinPresent(t, eng, "gw1", "c4", roomTopic, ""), "presence_state")
	if m := metasOf(t, st[0].Data, "", "ada"); len(m) != 1 || m[0]["d"] != "laptop" {
		t.Fatalf("remaining meta %v", m)
	}
}

func TestUntrackSendsLeaveAndNoOpIsSilent(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw1", "c2", roomTopic, "bob")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	if status, _ := replyOf(t, res); status != "ok" || len(msgsNamed(res, "presence_diff")) != 0 {
		t.Fatalf("untrack without track: %v", events(res))
	}
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"a": 1})
	res = presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	if d := diffTo(res, "c2"); len(d) != 1 || len(metasOf(t, d[0], "leaves", "ada")) != 1 {
		t.Fatalf("untrack diff %v", events(res))
	}
}

func TestTrackBeforeJoinIsUnmatched(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	status, resp := replyOf(t, presFrame(t, eng, "gw1", "ghost", roomTopic, "track", map[string]any{}))
	if status != "error" || resp["reason"] != "unmatched topic" {
		t.Fatalf("%s %v", status, resp)
	}
}

func TestCrossGatewayDiffAndLeave(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw2", "c2", roomTopic, "bob")
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"a": 1})
	if len(sentDiffs(env, "http://gw2", "c2")) != 1 {
		t.Fatal("remote observer must get the track diff over /send")
	}
	mustEvent(t, eng, "gw1", "c1", "phx_leave", roomTopic, "1", map[string]any{}, testPK)
	d := sentDiffs(env, "http://gw2", "c2")
	if len(d) != 2 || len(metasOf(t, d[1], "leaves", "ada")) != 1 {
		t.Fatalf("remote observer must get the leave over /send: %v", d)
	}
	presFrame(t, eng, "gw2", "c2", roomTopic, "track", map[string]any{"b": 1})
	if _, err := eng.Event(context.Background(), realtime.Event{V: realtime.ContractVersion, Kind: "disconnect", Conn: "c2", Host: "h", Gateway: realtime.GatewayRef{ID: "gw2", Boot: "b1", URL: "http://gw2"}}); err != nil {
		t.Fatal(err)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("disconnect must delete presence")
	}
}

func TestConcurrentJoinAndTrackTwoReplicas(t *testing.T) {
	env := itSetup(t)
	a, b := env.engine("gw1", nil), env.engine("gw2", nil)
	for round := range 200 {
		topic := fmt.Sprintf("realtime:race%d", round)
		tc, jc := fmt.Sprintf("t%d", round), fmt.Sprintf("j%d", round)
		joinPresent(t, a, "gw1", tc, topic, "tracker")
		var joinRes realtime.Result
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			joinRes = mustEvent(t, b, "gw2", jc, "phx_join", topic, "1", presJoin(nil), testPK)
		}()
		go func() {
			defer wg.Done()
			presFrame(t, a, "gw1", tc, topic, "track", map[string]any{"r": round})
		}()
		wg.Wait()
		inState := false
		for _, m := range msgsNamed(joinRes, "presence_state") {
			inState = inState || len(metasOf(t, m.Data, "", "tracker")) == 1
		}
		inDiff := false
		for _, d := range sentDiffs(env, "http://gw2", jc) {
			inDiff = inDiff || len(metasOf(t, d, "joins", "tracker")) == 1
		}
		if !inState && !inDiff {
			t.Fatalf("round %d: joiner never saw the tracked member", round)
		}
	}
}

func TestRegressionJoinTrackRaceNoGap(t *testing.T) {
	env := itSetup(t)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng := env.engine("gw1", nil)
	var paused, tracking chan struct{}
	var armed atomic.Bool
	cdb.before = func(sql string) {
		if sql == sqlPresence && armed.Load() {
			close(tracking)
		}
	}
	cdb.after = func(sql string) {
		if sql != sqlJoin || !armed.Load() {
			return
		}
		close(paused)
		select {
		case <-tracking:
			time.Sleep(50 * time.Millisecond)
		case <-time.After(200 * time.Millisecond):
		}
	}
	for round := range 8 {
		topic := fmt.Sprintf("realtime:gap%d", round)
		tc, jc := fmt.Sprintf("t%d", round), fmt.Sprintf("j%d", round)
		joinPresent(t, eng, "gw1", tc, topic, "tracker")
		paused, tracking = make(chan struct{}), make(chan struct{})
		armed.Store(true)
		var joinRes realtime.Result
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			joinRes = mustEvent(t, eng, "gw2", jc, "phx_join", topic, "1", presJoin(nil), testPK)
		}()
		<-paused
		presFrame(t, eng, "gw1", tc, topic, "track", map[string]any{})
		wg.Wait()
		armed.Store(false)
		inState := false
		for _, m := range msgsNamed(joinRes, "presence_state") {
			inState = inState || len(metasOf(t, m.Data, "", "tracker")) == 1
		}
		if !inState && len(sentDiffs(env, "http://gw2", jc)) == 0 {
			t.Fatalf("round %d: joiner saw the tracked member in neither state nor diff", round)
		}
	}
}

func TestRegressionPresenceDiffIncludesTracker(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "t", "phx_join", roomTopic, "1", map[string]any{}, testPK)
	joinPresent(t, eng, "gw1", "o", roomTopic, "")
	res := presFrame(t, eng, "gw1", "t", roomTopic, "track", map[string]any{"x": 1})
	if len(diffTo(res, "t")) != 1 || len(diffTo(res, "o")) != 1 {
		t.Fatalf("both the tracker and the observer must be recipients: %+v", msgsNamed(res, "presence_diff"))
	}
	if n := len(msgsNamed(res, "presence_diff")); n != 1 {
		t.Fatalf("one shared diff message, got %d", n)
	}
}

func TestRegressionPresenceLeaveOnDuplicateJoin(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw1", "c2", roomTopic, "bob")
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"a": 1})
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "2", presJoin(map[string]any{"presence": map[string]any{"enabled": true, "key": "ada"}}), testPK)
	if d := diffTo(res, "c2"); len(d) != 1 || len(metasOf(t, d[0], "leaves", "ada")) != 1 {
		t.Fatalf("observer must see the old entry leave: %v", events(res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("old presence row must be gone")
	}
	st := msgsNamed(res, "presence_state")
	if len(st) != 1 || string(st[0].Data) != `{}` {
		t.Fatalf("rejoiner state must not include its own stale entry: %v", st)
	}
}

func TestJoinSetsPresenceKeyOnRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	for conn, key := range map[string]any{"s": "ada", "n": 42, "g": nil, "e": ""} {
		mustEvent(t, eng, "gw1", conn, "phx_join", roomTopic, "1", map[string]any{"config": map[string]any{"presence": map[string]any{"enabled": true, "key": key}}}, testPK)
		presFrame(t, eng, "gw1", conn, roomTopic, "track", map[string]any{})
	}
	want := map[string]string{"s": "ada", "n": "42"}
	for _, r := range env.rows(`SELECT conn_id, key FROM realtime.presence`) {
		c, k := str(r["conn_id"]), str(r["key"])
		if w, ok := want[c]; ok {
			if k != w {
				t.Errorf("%s: key %q, want %q", c, k, w)
			}
			continue
		}
		if u, err := uuid.Parse(k); err != nil || u.Version() != 7 {
			t.Errorf("%s: generated key %q is not uuid v7", c, k)
		}
	}
	if env.count(`SELECT count(DISTINCT key) AS n FROM realtime.presence`) != 4 {
		t.Fatal("every conn needs its own key")
	}
}

func TestInvalidPresenceKeyLeavesNoRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	for _, key := range []any{map[string]any{"a": 1}, []any{1}, strings.Repeat("k", 1025)} {
		res := mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "1", map[string]any{"config": map[string]any{"presence": map[string]any{"enabled": true, "key": key}}}, testPK)
		status, resp := replyOf(t, res)
		got := events(res)
		reason, _ := resp["reason"].(string)
		if status != "error" || !strings.HasPrefix(reason, "PresenceKey") || got[len(got)-1] != "phx_close" {
			t.Fatalf("%v: %s %v %v", key, status, resp, got)
		}
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 0 || env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("a rejected join must leave no rows")
	}
}

func TestInvalidKeyRejoinKeepsPriorStateAtomic(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})
	mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "2", map[string]any{"config": map[string]any{"presence": map[string]any{"enabled": true, "key": []any{}}}}, testPK)
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE key = 'ada'`) != 1 {
		t.Fatal("a failed rejoin must not erase the live entry")
	}
}

func TestPrivatePresenceReadWriteMatrix(t *testing.T) {
	env := itSetup(t,
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"presence"}, Using: "realtime.topic() IN ('rw', 'r', 'wb')"},
		domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"presence"}, WithCheck: "realtime.topic() IN ('rw', 'w', 'wb')"},
		domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "realtime.topic() IN ('w', 'wb2')"},
	)
	eng := env.engine("gw1", nil)
	tok := env.user(testUA, nil)
	join := func(conn, topic string) realtime.Result {
		return mustEvent(t, eng, "gw1", conn, "phx_join", "realtime:"+topic, "1", map[string]any{
			"access_token": tok, "config": map[string]any{"private": true, "presence": map[string]any{"enabled": true}},
		}, testPK)
	}
	track := func(conn, topic string) realtime.Result {
		res, err := itEvent(eng, "gw1", conn, "presence", "realtime:"+topic, "1", "p", map[string]any{"type": "presence", "event": "track", "payload": map[string]any{"a": 1}}, testPK)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	t.Run("read and write", func(t *testing.T) {
		if len(msgsNamed(join("a", "rw"), "presence_state")) != 1 {
			t.Fatal("presence read must get state")
		}
		res := track("a", "rw")
		if s, _ := replyOf(t, res); s != "ok" || len(diffTo(res, "a")) != 1 {
			t.Fatalf("events %v", events(res))
		}
	})
	t.Run("read only cannot track", func(t *testing.T) {
		join("b", "r")
		res := track("b", "r")
		if s, resp := replyOf(t, res); s != "error" || len(resp) != 0 || len(msgsNamed(res, "presence_diff")) != 0 {
			t.Fatalf("events %v", events(res))
		}
		if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE conn_id = 'b'`) != 0 {
			t.Fatal("denied track must store nothing")
		}
	})
	t.Run("write and broadcast read, no presence read", func(t *testing.T) {
		res := join("c", "w")
		if s, _ := replyOf(t, res); s != "ok" || len(msgsNamed(res, "presence_state")) != 0 {
			t.Fatalf("join: %v", events(res))
		}
		res = track("c", "w")
		if s, _ := replyOf(t, res); s != "ok" || len(msgsNamed(res, "presence_diff")) != 0 {
			t.Fatalf("track: %v", events(res))
		}
		if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE conn_id = 'c'`) != 1 {
			t.Fatal("write permission must store the entry")
		}
	})
	t.Run("write without any read cannot join", func(t *testing.T) {
		if s, _ := replyOf(t, join("d", "wb")); s != "ok" {
			t.Fatal("presence read plus write joins")
		}
		if s, _ := replyOf(t, join("e", "nothing")); s != "error" {
			t.Fatal("no policy must not join")
		}
	})
}

func TestPublicPrivateSameNameIsolated(t *testing.T) {
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select", "insert"}, Extensions: []string{"presence", "broadcast"}, Using: "true", WithCheck: "true"})
	eng := env.engine("gw1", nil)
	tok := env.user(testUA, nil)
	joinPresent(t, eng, "gw1", "pub", "realtime:x", "pk")
	mustEvent(t, eng, "gw1", "priv", "phx_join", "realtime:x", "1", map[string]any{"access_token": tok, "config": map[string]any{"private": true, "presence": map[string]any{"enabled": true, "key": "vk"}}}, testPK)
	res := presFrame(t, eng, "gw1", "pub", "realtime:x", "track", map[string]any{"p": 1})
	if len(diffTo(res, "priv")) != 0 || len(diffTo(res, "pub")) != 1 {
		t.Fatalf("public track leaked to the private channel")
	}
	st := msgsNamed(mustEvent(t, eng, "gw1", "priv2", "phx_join", "realtime:x", "1", map[string]any{"access_token": tok, "config": map[string]any{"private": true, "presence": map[string]any{"enabled": true}}}, testPK), "presence_state")
	if len(st) != 1 || string(st[0].Data) != `{}` {
		t.Fatalf("private state must not include public members: %v", st)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE private = false AND key = 'pk'`) != 1 {
		t.Fatal("public row must be marked public")
	}
}

func TestRegressionExpiredGatewayMembersNotInState(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw2", "c2", roomTopic, "ghost")
	presFrame(t, eng, "gw2", "c2", roomTopic, "track", map[string]any{})
	env.exec(`UPDATE realtime.gateways SET lease_expires = now() - interval '1 minute' WHERE id = 'gw2'`)
	st := msgsNamed(joinPresent(t, eng, "gw1", "c1", roomTopic, ""), "presence_state")
	if len(st) != 1 || string(st[0].Data) != `{}` {
		t.Fatalf("state from a dead gateway: %v", st)
	}
}

func TestLeaveDiffUsesOneRecipientQuery(t *testing.T) {
	env := itSetup(t)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng := env.engine("gw1", nil)
	topics := []string{"realtime:a", "realtime:b", "realtime:c"}
	for _, tp := range topics {
		joinPresent(t, eng, "gw1", "obs", tp, "")
		joinPresent(t, eng, "gw1", "me", tp, "me")
		presFrame(t, eng, "gw1", "me", tp, "track", map[string]any{})
	}
	cdb.reset()
	if _, err := eng.Event(context.Background(), realtime.Event{V: realtime.ContractVersion, Kind: "disconnect", Conn: "me", Host: "h", Gateway: realtime.GatewayRef{ID: "gw1", Boot: "b1", URL: "http://gw1"}}); err != nil {
		t.Fatal(err)
	}
	if n := cdb.count(sqlPresenceLeaveRecipients); n != 1 {
		t.Fatalf("recipient queries = %d, want 1 for 3 topics", n)
	}
}

func benchEnv(b *testing.B) (*itEnv, *Engine) {
	owner, req := dbboot.StartContainer(b)
	env := itSetupWith(b, owner, req)
	return env, env.engine("gw1", nil)
}

func BenchmarkTrack100(b *testing.B) {
	env, eng := benchEnv(b)
	for i := range 100 {
		joinPresent(b, eng, "gw1", fmt.Sprintf("c%d", i), roomTopic, "")
	}
	var lat []time.Duration
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if i%500 == 499 {
			b.StopTimer()
			env.exec(`UPDATE realtime.subscriptions SET presence_calls = 0`)
			b.StartTimer()
		}
		start := time.Now()
		presFrame(b, eng, "gw1", fmt.Sprintf("c%d", i%100), roomTopic, "track", map[string]any{"i": i})
		lat = append(lat, time.Since(start))
	}
	slices.Sort(lat)
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds())/1000, "p50-ms")
}

func BenchmarkPresenceState1000(b *testing.B) {
	env, _ := benchEnv(b)
	env.exec(`INSERT INTO realtime.gateways (id, boot, url, lease_expires) VALUES ('gw1', 'b1', 'http://gw1', now() + interval '1 hour')`)
	env.exec(`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role)
SELECT 'c' || g, 'realtime:room', false, '1', 'gw1', 'b1', '2.0.0', 'anon' FROM generate_series(1, 1000) g`)
	env.exec(`INSERT INTO realtime.presence (conn_id, topic, private, key, phx_ref, meta)
SELECT 'c' || g, 'realtime:room', false, 'k' || g, 'r' || g, '{"name":"user","status":"online"}' FROM generate_series(1, 1000) g`)
	env.exec(`ANALYZE realtime.presence`)
	env.exec(`ANALYZE realtime.subscriptions`)
	args := `{"conn_id":"c1","topic":"realtime:room","join_ref":"1","op":"track","phx_ref":"x","meta":{},"want_state":true}`
	ctx, err := env.req.WithRLS(context.Background(), serviceSession)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		b.StopTimer()
		env.exec(`UPDATE realtime.subscriptions SET presence_enabled = false, presence_calls = 0 WHERE conn_id = 'c1'`)
		b.StartTimer()
		row, err := env.req.QueryRow(ctx, sqlPresence, args)
		if err != nil {
			b.Fatal(err)
		}
		var r struct{ State []PresenceRow }
		if err := json.Unmarshal([]byte(str(row["r"])), &r); err != nil || len(r.State) != 1000 {
			b.Fatalf("state rows = %d err %v", len(r.State), err)
		}
	}
}

func expireToken(env *itEnv, conn string) {
	env.exec(`UPDATE realtime.subscriptions SET token_exp = now() - interval '1 minute' WHERE conn_id = $1`, conn)
}

func TestExpiredSubCannotTrackOrUntrack(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"a": 1})
	expireToken(env, "c1")
	for _, ev := range []string{"track", "untrack"} {
		res := presFrame(t, eng, "gw1", "c1", roomTopic, ev, map[string]any{"a": 2})
		if s, resp := replyOf(t, res); s != "error" || len(resp) != 0 || len(msgsNamed(res, "presence_diff")) != 0 {
			t.Fatalf("%s: %v", ev, events(res))
		}
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE conn_id = 'c1' AND meta = '{"a":1}'`) != 1 {
		t.Fatal("expired sub must not change presence")
	}
}

func TestExpiredSubscriberGetsNoDiffOrState(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	joinPresent(t, eng, "gw1", "old", roomTopic, "")
	expireToken(env, "old")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"a": 1})
	if len(diffTo(res, "old")) != 0 || len(diffTo(res, "c1")) != 1 {
		t.Fatalf("diff recipients wrong: %+v", msgsNamed(res, "presence_diff"))
	}
	joinPresent(t, eng, "gw1", "c2", roomTopic, "bob")
	presFrame(t, eng, "gw1", "c2", roomTopic, "track", map[string]any{})
	expireToken(env, "c2")
	st := msgsNamed(joinPresent(t, eng, "gw1", "c3", roomTopic, ""), "presence_state")
	if len(st) != 1 || len(metasOf(t, st[0].Data, "", "bob")) != 0 || len(metasOf(t, st[0].Data, "", "ada")) != 1 {
		t.Fatalf("state must hide expired members: %s", st[0].Data)
	}
}

func TestRegressionRateLimitedTrackDoesNotEnablePresence(t *testing.T) {
	env := itSetup(t)
	mustEvent(t, env.engine("gw1", nil), "gw1", "c1", "phx_join", roomTopic, "1", map[string]any{}, testPK)
	env.exec(`UPDATE realtime.subscriptions SET presence_calls = 5, presence_window = now() WHERE conn_id = 'c1'`)
	args, _ := json.Marshal(map[string]any{"conn_id": "c1", "topic": roomTopic, "join_ref": "1", "op": "track", "phx_ref": "ref", "meta": map[string]any{}})
	env.rows(`SELECT realtime._presence($1::jsonb)::text AS r`, string(args))
	r := env.rows(`SELECT presence_enabled, presence_calls FROM realtime.subscriptions WHERE conn_id = 'c1'`)[0]
	if r["presence_enabled"] != false || r["presence_calls"] != int32(6) {
		t.Fatalf("row %v", r)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("rate limited call must store nothing")
	}
}

func TestTrackStatementBudget(t *testing.T) {
	env := itSetup(t)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "warm", "phx_join", "realtime:warm", "1", map[string]any{}, testPK)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	for _, ev := range []string{"track", "untrack"} {
		cdb.reset()
		var meta any
		if ev == "track" {
			meta = map[string]any{}
		}
		if status, _ := replyOf(t, presFrame(t, eng, "gw1", "c1", roomTopic, ev, meta)); status != "ok" {
			t.Fatalf("%s failed", ev)
		}
		if cdb.begins != 1 || len(cdb.sqls) != 1 {
			t.Fatalf("%s: begins=%d statements=%v", ev, cdb.begins, cdb.sqls)
		}
	}
}

func TestTrackStaleJoinRefIsUnmatched(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	for _, ev := range []string{"track", "untrack"} {
		p := map[string]any{"type": "presence", "event": ev}
		res, err := itEvent(eng, "gw1", "c1", "presence", roomTopic, "stale", "p1", p, testPK)
		if err != nil {
			t.Fatal(err)
		}
		if status, resp := replyOf(t, res); status != "error" || resp["reason"] != "unmatched topic" {
			t.Fatalf("%s: %s %v", ev, status, resp)
		}
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("a stale join_ref must store nothing")
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE presence_calls > 0`) != 0 {
		t.Fatal("a stale join_ref must not count against the rate limit")
	}
}

func TestTrackFirstCallSendsState(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", roomTopic, "1", map[string]any{}, testPK)
	first := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})
	if st := msgsNamed(first, "presence_state"); len(st) != 1 || string(st[0].Data) == "" {
		t.Fatalf("first track: %v", events(first))
	}
	if len(msgsNamed(presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{}), "presence_state")) != 0 {
		t.Fatal("second track must not resend state")
	}
}

func TestUntrackWithoutTrackRepliesOkNoDiff(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "untrack", nil)
	if status, _ := replyOf(t, res); status != "ok" || len(msgsNamed(res, "presence_diff")) != 0 {
		t.Fatalf("events %v", events(res))
	}
}

func TestTrackEmptyMetaStoresEmptyObject(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("events %v", events(res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence WHERE key = 'ada' AND meta = '{}'`) != 1 {
		t.Fatal("empty meta must store {}")
	}
}

func TestTrackOversizedMetaClosesWithoutWriting(t *testing.T) {
	env := itSetup(t)
	cfg := &domain.Config{Version: 1, Realtime: &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr(strconv.Itoa(64))}}}
	eng := env.engine("gw1", cfg)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{"blob": strings.Repeat("x", 200)})
	if got := events(res); len(got) < 2 || data(t, res.Messages[0])["message"] != "Track message size exceeded" {
		t.Fatalf("events %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("oversized meta must store nothing")
	}
}

func TestTrackAfterSubscriptionSweptIsUnmatched(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "c1", roomTopic, "ada")
	env.exec(`DELETE FROM realtime.subscriptions WHERE conn_id = 'c1'`)
	res := presFrame(t, eng, "gw1", "c1", roomTopic, "track", map[string]any{})
	if status, resp := replyOf(t, res); status != "error" || resp["reason"] != "unmatched topic" {
		t.Fatalf("%s %v", status, resp)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.presence`) != 0 {
		t.Fatal("a swept subscription must not gain presence")
	}
}
