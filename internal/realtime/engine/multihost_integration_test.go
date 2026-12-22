//go:build integration

package engine

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/instancez/instancez/internal/realtime"
)

func hostEvent(t testing.TB, eng *Engine, host, conn, event, topic string, payload any) realtime.Result {
	t.Helper()
	ev := frameEv("frame", testPK, event, topic, "1", "r1", payload)
	ev.Conn, ev.Host = conn, host
	res, err := eng.Event(context.Background(), ev)
	if err != nil {
		t.Fatalf("%s %s: %v", event, conn, err)
	}
	return res
}

// hostsByConn maps each recipient conn to the Host of the batch that carried it.
func hostsByConn(d *dEnv) map[string][]string {
	d.sender.mu.Lock()
	defer d.sender.mu.Unlock()
	out := map[string][]string{}
	for _, bs := range d.sender.batches {
		for _, b := range bs {
			for _, m := range b.Messages {
				for _, r := range m.To {
					out[r.Conn] = append(out[r.Conn], b.Host)
				}
			}
		}
	}
	return out
}

func rowCount(d *dEnv, conn string) int {
	return d.count(`SELECT count(*) AS n FROM realtime.subscriptions WHERE conn_id = $1`, conn)
}

func TestMultiHostChangesReachSubscribersOnTheirOwnHost(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	for conn, host := range map[string]string{"ca": "a.example.com", "cb": "b.example.com"} {
		payload := map[string]any{"config": map[string]any{"postgres_changes": []bnd{tbl("plain", nil)}}}
		hostEvent(t, eng, host, conn, "phx_join", "realtime:"+conn, payload)
	}
	d.dispatch(eng, ins1("plain", 1, userA))
	got := hostsByConn(d)
	if !slices.Equal(got["ca"], []string{"a.example.com"}) || !slices.Equal(got["cb"], []string{"b.example.com"}) {
		t.Fatalf("each conn must be sent under its own host: %v", got)
	}
	if rowCount(d, "ca") != 1 || rowCount(d, "cb") != 1 {
		t.Fatal("subscribers on another host than the writer must keep their rows")
	}
}

func TestMultiHostBroadcastBothDirections(t *testing.T) {
	d := bcEnv(t)
	eng := d.eng("gw1", d.req)
	for conn, host := range map[string]string{"ca": "a.example.com", "cb": "b.example.com"} {
		payload := map[string]any{"config": map[string]any{"broadcast": map[string]any{"self": true}}}
		hostEvent(t, eng, host, conn, "phx_join", "realtime:room", payload)
	}
	for _, from := range []struct{ conn, host, other string }{{"ca", "a.example.com", "cb"}, {"cb", "b.example.com", "ca"}} {
		d.reset()
		res := hostEvent(t, eng, from.host, from.conn, "broadcast", "realtime:room", bcast("e", map[string]any{"n": 1}, nil))
		var mine []string
		for _, m := range res.Messages {
			for _, r := range m.To {
				mine = append(mine, r.Conn)
			}
		}
		if slices.Contains(mine, from.other) {
			t.Fatalf("%s: caller response must carry only its own host: %v", from.conn, mine)
		}
		got := hostsByConn(d)
		if len(got[from.other]) != 1 || got[from.other][0] == from.host {
			t.Fatalf("%s -> %s: want delivery under %s's host, got %v", from.conn, from.other, from.other, got)
		}
		if rowCount(d, from.other) != 1 {
			t.Fatalf("%s lost its row", from.other)
		}
	}
}

func TestMultiHostPresenceDiffReachesOtherHost(t *testing.T) {
	d := bcEnv(t)
	eng := d.eng("gw1", d.req)
	for conn, host := range map[string]string{"ca": "a.example.com", "cb": "b.example.com"} {
		payload := map[string]any{"config": map[string]any{"presence": map[string]any{"key": conn, "enabled": true}}}
		hostEvent(t, eng, host, conn, "phx_join", "realtime:room", payload)
	}
	d.reset()
	hostEvent(t, eng, "a.example.com", "ca", "presence", "realtime:room", map[string]any{"type": "presence", "event": "track", "payload": map[string]any{"n": 1}})
	got := hostsByConn(d)
	if !slices.Equal(got["cb"], []string{"b.example.com"}) {
		t.Fatalf("presence diff must reach cb under host b: %v", got)
	}
	if rowCount(d, "cb") != 1 {
		t.Fatal("cb lost its row")
	}
}

func TestTokenRefreshAppliesNewIdentityImmediately(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", d.tokenFor(userA), testPK, tbl("msgs", nil))
	d.dispatch(eng, ins1("msgs", 1, userA))
	if d.conns() != "c1" {
		t.Fatalf("user A must see own row: %q", d.conns())
	}
	mustEvent(t, eng, "gw1", "c1", "access_token", "realtime:c1", "1", map[string]any{"access_token": d.tokenFor(userB)}, testPK)
	d.reset()
	d.dispatch(eng, ins1("msgs", 2, userA), ins1("msgs", 3, userB))
	events := d.events()
	if len(events) != 1 || events[0].data["record"] == nil {
		t.Fatalf("after refresh to B only B's row may arrive: %+v", events)
	}
	if rec, _ := events[0].data["record"].(map[string]any); rec["id"] != float64(3) {
		t.Fatalf("got %v", rec)
	}
}

func TestConcurrentRejoinsDoNotDeadlockOnBindingGen(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	join := func(conn string, table string, ref int) error {
		payload := map[string]any{"config": map[string]any{"postgres_changes": []bnd{tbl(table, nil)}}}
		ev := frameEv("frame", testPK, "phx_join", "realtime:"+conn, fmt.Sprint(ref), "r", payload)
		ev.Conn = conn
		res, err := eng.Event(context.Background(), ev)
		if err != nil {
			return err
		}
		if status, resp := replyOf(t, res); status != "ok" {
			return fmt.Errorf("join %s: %s %v", conn, status, resp)
		}
		return nil
	}
	tables := [2][2]string{{"plain", "parents"}, {"parents", "plain"}}
	errs := make(chan error, 2)
	for i, conn := range []string{"ca", "cb"} {
		go func() {
			for n := 0; n < 40; n++ {
				if err := join(conn, tables[i][n%2], n+1); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
