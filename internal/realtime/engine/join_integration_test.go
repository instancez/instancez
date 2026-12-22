//go:build integration

package engine

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func limitCfg(n int) *domain.Config {
	cfg := bindingsCfg()
	cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{ChannelsPerConnection: &n}}
	return cfg
}

func TestJoinStatementBudget(t *testing.T) {
	allowRead := domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "true"}
	env := itSetup(t, allowRead)
	cdb := &countDB{Database: env.req.Database}
	env.req = domain.RequestDB{Database: cdb}
	eng := env.engine("gw1", bindingsCfg())
	cases := []struct {
		name          string
		payload       map[string]any
		begins, stmts int
	}{
		{"public", map[string]any{}, 1, 1},
		{"postgres_changes", pgJoin(ins("*", "public", "todos")), 1, 1},
		{"presence", presJoin(nil), 1, 1},
		{"private", privCfg(nil), 2, 2},
		{"private with replay", privCfg(map[string]any{"broadcast": map[string]any{"replay": map[string]any{"since": 0}}}), 2, 3},
	}
	mustEvent(t, eng, "gw1", "warm", "phx_join", "realtime:warm", "1", map[string]any{}, testPK)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cdb.reset()
			res := mustEvent(t, eng, "gw1", fmt.Sprintf("c%d", i), "phx_join", fmt.Sprintf("realtime:b%d", i), "1", tc.payload, testPK)
			if status, resp := replyOf(t, res); status != "ok" {
				t.Fatalf("join: %s %v", status, resp)
			}
			cdb.mu.Lock()
			defer cdb.mu.Unlock()
			if cdb.begins != tc.begins || len(cdb.sqls) != tc.stmts {
				t.Fatalf("begins=%d stmts=%d, want %d and %d: %.40v", cdb.begins, len(cdb.sqls), tc.begins, tc.stmts, cdb.sqls)
			}
		})
	}
}

func TestJoinChannelLimitCountsOtherTopics(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", limitCfg(2))
	join := func(topic, ref string) realtime.Result {
		return mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:"+topic, ref, map[string]any{}, testPK)
	}
	for _, tp := range []string{"a", "b"} {
		if status, _ := replyOf(t, join(tp, "1")); status != "ok" {
			t.Fatalf("join %s: %s", tp, status)
		}
	}
	res := join("c", "1")
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "ChannelRateLimitReached: Too many channels" || len(res.Messages) != 1 || len(res.Channels) != 0 {
		t.Fatalf("got %s %v %v", status, resp, events(res))
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE topic = 'realtime:c'`) != 0 {
		t.Fatal("a refused join must write nothing")
	}
	if status, _ := replyOf(t, join("a", "2")); status != "ok" {
		t.Fatal("rejoining an existing topic must not count against the cap")
	}
	if status, _ := replyOf(t, mustEvent(t, eng, "gw1", "c2", "phx_join", "realtime:c", "1", map[string]any{}, testPK)); status != "ok" {
		t.Fatal("the cap is per connection")
	}
}

func TestJoinPrivateOverLimitUnauthorizedReportsUnauthorized(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", limitCfg(1))
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:a", "1", map[string]any{}, testPK)
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:b", "1", privCfg(nil), testPK)
	_, resp := replyOf(t, res)
	if got := events(res); got[len(got)-1] != "phx_close" || !strings.HasPrefix(fmt.Sprint(resp["reason"]), "Unauthorized") {
		t.Fatalf("authorize runs before the count: %v %v", resp, got)
	}
}

func TestJoinPublicOverLimitWithBadWaitBindingsReportsBindings(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", limitCfg(1))
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:a", "1", map[string]any{}, testPK)
	p := pgJoin(ins("*", "public", "plain"))
	p["config"].(map[string]any)["postgres_changes_options"] = map[string]any{"wait": true}
	_, resp := replyOf(t, mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:b", "1", p, testPK))
	if !strings.HasPrefix(fmt.Sprint(resp["reason"]), "RealtimeDisabledForConfiguration") {
		t.Fatalf("bindings are validated before the cap: %v", resp)
	}
}

func TestConcurrentSameConnTopicJoinsLeaveOneRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref := fmt.Sprint(i + 1)
			res, err := itEvent(eng, "gw1", "c1", "phx_join", "realtime:room", ref, "r"+ref, map[string]any{}, testPK)
			if err != nil {
				errs <- err
				return
			}
			if got := events(res); !slices.Contains(got, "phx_reply") {
				errs <- fmt.Errorf("join %s: no reply in %v", ref, got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := env.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = 'c1' AND topic = 'realtime:room'`); got != 1 {
		t.Fatalf("rows = %d, want 1", got)
	}
}

func TestJoinFunctionWaitsForTopicLock(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprintf("held private=%v", private), func(t *testing.T) {
			env := itSetup(t)
			eng := env.engine("gw1", nil)
			held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			var once sync.Once
			unlock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unlock)
			go func() {
				done <- eng.s.withTopicLock(t.Context(), []topicKey{{"realtime:room", private}}, func(domain.Tx) error {
					close(held)
					<-release
					return nil
				})
			}()
			<-held
			replied := make(chan realtime.Result, 1)
			go func() {
				replied <- mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", map[string]any{}, testPK)
			}()
			select {
			case <-replied:
				t.Fatal("join replied while the topic lock was held")
			case <-time.After(200 * time.Millisecond):
			}
			unlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-replied:
				if status, _ := replyOf(t, res); status != "ok" {
					t.Fatalf("status %s", status)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("join never finished after the lock was released")
			}
		})
	}
}

func TestJoinBindingsBumpStaleGens(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", bindingsCfg())
	mustEvent(t, eng, "gw1", "other", "phx_join", "realtime:room", "1", pgJoin(ins("*", "other", "items")), testPK)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", pgJoin(ins("*", "public", "todos")), testPK)
	todos, items := env.gen("public", "todos"), env.gen("other", "items")
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "2", pgJoin(ins("*", "other", "items")), testPK)
	if g := env.gen("public", "todos"); g != todos+1 {
		t.Fatalf("replaced table gen %d, want %d", g, todos+1)
	}
	if g := env.gen("other", "items"); g != items+1 {
		t.Fatalf("new table gen %d, want %d", g, items+1)
	}
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "3", map[string]any{}, testPK)
	if g := env.gen("other", "items"); g != items+2 {
		t.Fatalf("a rejoin that drops all bindings must still bump the stale gen: %d", g)
	}
}

func TestJoinSameJoinRefRejoinKeepsOneRow(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", map[string]any{}, testPK)
	res := mustEvent(t, eng, "gw1", "c1", "phx_join", "realtime:room", "1", map[string]any{}, testPK)
	if got := events(res); !slices.Equal(got, []string{"phx_reply"}) {
		t.Fatalf("same join_ref must not close itself: %v", got)
	}
	if env.count(`SELECT count(*) AS n FROM realtime.subscriptions`) != 1 {
		t.Fatal("rejoin must leave one row")
	}
}

func TestRejoinWithPresenceSendsLeaveThenState(t *testing.T) {
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	joinPresent(t, eng, "gw1", "p", roomTopic, "pete")
	presFrame(t, eng, "gw1", "p", roomTopic, "track", map[string]any{"who": "p"})
	joinPresent(t, eng, "gw1", "x", roomTopic, "xena")
	presFrame(t, eng, "gw1", "x", roomTopic, "track", map[string]any{"who": "x"})

	res := mustEvent(t, eng, "gw1", "x", "phx_join", roomTopic, "2", presJoin(map[string]any{"presence": map[string]any{"enabled": true, "key": "xena"}}), testPK)
	var xs []string
	for _, m := range res.Messages {
		for _, to := range m.To {
			if to.Conn == "x" {
				xs = append(xs, m.Event)
				break
			}
		}
	}
	if !slices.Equal(xs, []string{"phx_close", "phx_reply", "presence_state"}) {
		t.Fatalf("rejoiner got %v", xs)
	}
	if res.Messages[0].To[0].JoinRef != "1" {
		t.Fatalf("phx_close must carry the old join_ref: %+v", res.Messages[0].To)
	}
	if d := diffTo(res, "p"); len(d) != 1 || len(metasOf(t, d[0], "leaves", "xena")) != 1 {
		t.Fatalf("peer must see the old entry leave: %v", events(res))
	}
	if len(diffTo(res, "x")) != 0 {
		t.Fatal("the rejoiner must not receive its own leave diff")
	}
	st := msgsNamed(res, "presence_state")
	if len(st) != 1 || len(metasOf(t, st[0].Data, "", "pete")) != 1 || len(metasOf(t, st[0].Data, "", "xena")) != 0 {
		t.Fatalf("state must hold the peer and not the stale entry: %s", st[0].Data)
	}
}
