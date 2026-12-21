package engine

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/realtime"
)

var errBoom = errors.New("boom")

// subLookupCommits is the one commit of the subscription lookup that precedes every frame handler.
const subLookupCommits = 1

func (f *fix) override(sql string, fn func(args []any) ([]map[string]any, error)) {
	prev := f.db.handler
	f.db.handler = func(q string, args []any) ([]map[string]any, error) {
		if q == sql && f.failExec[q] == nil {
			return fn(args)
		}
		return prev(q, args)
	}
}

func TestPrivateJoinDeniedWhenAuthorizeFails(t *testing.T) {
	priv := map[string]any{"config": map[string]any{"private": true}}
	cases := []struct {
		name  string
		setup func(f *fix)
	}{
		{"query error", func(f *fix) { f.failExec[sqlAuthorize] = errBoom }},
		{"nil row", func(f *fix) {
			f.override(sqlAuthorize, func([]any) ([]map[string]any, error) { return nil, nil })
		}},
		{"read_ok length mismatch", func(f *fix) { f.authRead = []any{true, true, true} }},
		{"read_ok not a list", func(f *fix) {
			f.override(sqlAuthorize, func([]any) ([]map[string]any, error) {
				return []map[string]any{{"read_ok": "t", "write_ok": []any{true, true, true}}}, nil
			})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			c.setup(f)
			res, err := f.e.Event(context.Background(), joinEv(testPK, "realtime:r", priv))
			if err == nil {
				t.Fatal("want error")
			}
			if n := f.db.ran(sqlJoin); n != 0 {
				t.Fatalf("join ran %d times after a failed authorize", n)
			}
			for _, m := range res.Messages {
				if m.Event == "phx_reply" {
					if data(t, m)["status"] == "ok" {
						t.Fatal("must not reply ok")
					}
				}
			}
			if len(opsOf(res, "set")) != 0 {
				t.Fatal("must not grant")
			}
		})
	}
}

func TestAuthorizeTopicRejectsMissingRow(t *testing.T) {
	f := newFix(t)
	f.override(sqlAuthorize, func([]any) ([]map[string]any, error) { return nil, nil })
	readOK, writeOK, err := f.e.s.authorizeTopic(context.Background(), Sub{SubTopic: "realtime:r"}, nil, nil)
	if err == nil || readOK != nil || writeOK != nil {
		t.Fatalf("got %v %v %v, want error and no grants", readOK, writeOK, err)
	}
}

func TestAccessTokenFailureKeepsGrant(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fix)
	}{
		{"authorize fails", func(f *fix) { f.failExec[sqlAuthorize] = errBoom }},
		{"update fails", func(f *fix) { f.failExec[sqlUpdateIdentity] = errBoom }},
		{"gen bump fails", func(f *fix) { f.failExec[sqlBumpChannelGens] = errBoom }},
		{"presence drop fails", func(f *fix) {
			f.authWrite = []any{true, false, true}
			f.failExec[sqlDeleteConnPresence] = errBoom
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			f.sub = subRowFor("realtime:r", "1", "authenticated", testUA, true, map[string]any{"sub": testUA})
			c.setup(f)
			ev := frameEv("frame", testPK, "access_token", "realtime:r", "1", "5", map[string]any{"access_token": f.userToken(testUB, time.Hour)})
			res, err := f.e.Event(context.Background(), ev)
			if !errors.Is(err, errBoom) {
				t.Fatalf("err = %v", err)
			}
			if len(opsOf(res, "set")) != 0 {
				t.Fatal("failed refresh must not set a grant")
			}
			if f.db.commits != subLookupCommits {
				t.Fatalf("commits = %d, want only the sub lookup", f.db.commits)
			}
		})
	}
}

func TestLeaseFailsOnEachQuery(t *testing.T) {
	for _, q := range []struct{ name, sql string }{
		{"upsert gateway", sqlUpsertGateway},
		{"unreported rows", sqlUnreportedRows},
		{"missing rows", sqlMissingRows},
		{"gateway topics", sqlGatewayTopics},
		{"live gateways", sqlLiveGateways},
	} {
		t.Run(q.name, func(t *testing.T) {
			f := newFix(t)
			f.override(sqlGatewayTopics, func([]any) ([]map[string]any, error) {
				return []map[string]any{{"topic": "realtime:r", "private": false}}, nil
			})
			f.failExec[q.sql] = errBoom
			_, err := f.e.Lease(context.Background(), realtime.LeaseReq{V: 1, Gateway: realtime.GatewayRef{ID: "gw2", Boot: "b9"}})
			if !errors.Is(err, errBoom) {
				t.Fatalf("err = %v", err)
			}
			if q.sql == sqlUpsertGateway {
				if _, seen := f.e.s.sw.boots["gw2"]; seen {
					t.Fatal("noteBoot must not run after a failed upsert")
				}
			}
		})
	}
}

func TestReapStopsAtSweepBudget(t *testing.T) {
	f := newFix(t)
	now := time.Unix(1_000_000, 0)
	f.e.s.d.Now = func() time.Time { t := now; now = now.Add(time.Second); return t }
	dead := 0
	f.override(sqlDeadRows, func([]any) ([]map[string]any, error) {
		if dead++; dead > 20 {
			return nil, nil
		}
		return []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false}}, nil
	})
	f.deleted = []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false, "join_ref": "1"}}
	if n := f.e.s.sw.sweep(context.Background(), ""); n == 0 {
		t.Fatal("sweep reaped nothing")
	}
	if n := f.db.ran(sqlDeleteSubs); n > 3 {
		t.Fatalf("deleted in %d batches, budget allows at most 3", n)
	}
}

func TestSweepQueryFailures(t *testing.T) {
	t.Run("dead rows query fails", func(t *testing.T) {
		f := newFix(t)
		f.failExec[sqlDeadRows] = errBoom
		if n := f.e.s.sw.sweep(context.Background(), ""); n != 0 {
			t.Fatalf("reaped %d", n)
		}
		if f.db.ran(sqlExpireGateways) != 1 {
			t.Fatal("expiry must still run")
		}
	})
	t.Run("expiry fails", func(t *testing.T) {
		f := newFix(t)
		served := 0
		f.override(sqlDeadRows, func([]any) ([]map[string]any, error) {
			if served++; served > 2 {
				return nil, nil
			}
			return []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false}}, nil
		})
		f.deleted = []map[string]any{{"conn_id": "c1", "topic": "realtime:r", "private": false, "join_ref": "1"}}
		f.failExec[sqlExpireGateways] = errBoom
		if n := f.e.s.sw.sweep(context.Background(), ""); n != 1 {
			t.Fatalf("reaped %d, want 1", n)
		}
		if f.e.s.sw.boots["gw1"] != "b1" {
			t.Fatal("failed expiry must keep the boot cache")
		}
	})
	t.Run("expiry success drops the boot cache", func(t *testing.T) {
		f := newFix(t)
		f.override(sqlExpireGateways, func([]any) ([]map[string]any, error) {
			return []map[string]any{{"id": "gw1"}}, nil
		})
		f.e.s.sw.sweep(context.Background(), "")
		if _, ok := f.e.s.sw.boots["gw1"]; ok {
			t.Fatal("expired gateway must leave the boot cache")
		}
	})
}

func TestJoinBadJoinResult(t *testing.T) {
	cases := map[string][]map[string]any{
		"no row":   {},
		"bad json": {{"r": "{"}},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.override(sqlJoin, func([]any) ([]map[string]any, error) { return rows, nil })
			_, err := f.e.Event(context.Background(), joinEv(testPK, "realtime:r", map[string]any{}))
			if err == nil || !strings.Contains(err.Error(), "realtime._join") {
				t.Fatalf("err = %v", err)
			}
			if f.db.commits != 0 || f.db.rollbacks < 1 {
				t.Fatalf("commits=%d rollbacks=%d", f.db.commits, f.db.rollbacks)
			}
		})
	}
}

func TestWithTxSetupFailures(t *testing.T) {
	for name, set := range map[string]func(f *fix){
		"begin fails":       func(f *fix) { f.db.beginErr = errBoom },
		"set session fails": func(f *fix) { f.db.rlsErr = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			set(f)
			_, err := f.e.Event(context.Background(), joinEv(testPK, "realtime:r", map[string]any{}))
			if !errors.Is(err, errBoom) {
				t.Fatalf("err = %v", err)
			}
			if f.db.commits != 0 || f.db.ran(sqlJoin) != 0 {
				t.Fatalf("commits=%d join=%d", f.db.commits, f.db.ran(sqlJoin))
			}
		})
	}
}

func TestMaybeSweepCarriesHost(t *testing.T) {
	f := newFix(t)
	var buf strings.Builder
	f.e.s.d.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	f.e.s.sw.lastSweep = time.Time{}
	f.failExec[sqlDeadRows] = errBoom
	f.e.s.sw.maybeSweep(context.Background(), "a.example.com")
	if !strings.Contains(buf.String(), "host=a.example.com") {
		t.Fatalf("sweep log lost the host: %q", buf.String())
	}
}
