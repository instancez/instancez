//go:build integration

package engine

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/domain"
)

func spanSince(r *tracetest.SpanRecorder, from int, name string) (map[string]string, trace.SpanKind, bool) {
	for _, s := range r.Ended()[from:] {
		if s.Name() == name {
			return attrs(s), s.SpanKind(), true
		}
	}
	return nil, 0, false
}

func TestAuthorizeSpanAttributes(t *testing.T) {
	r := recorder()
	env := itSetup(t, domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "auth.uid() is not null", WithCheck: "auth.uid() is not null"})
	eng := env.engine("gw1", nil)
	user := Sub{SubTopic: "r", Private: true, Session: domain.Session{Role: "authenticated", UserID: testUA, IsAuthenticated: true}}
	anon := Sub{SubTopic: "r", Private: false, Session: domain.Session{Role: "anon"}}
	for _, c := range []struct {
		sub         Sub
		read, write string
	}{{user, "true", "true"}, {anon, "false", "false"}} {
		from := len(r.Ended())
		if _, _, err := eng.s.authorizeTopic(context.Background(), c.sub, []string{"broadcast"}, []string{"broadcast"}); err != nil {
			t.Fatal(err)
		}
		a, kind, ok := spanSince(r, from, "realtime.authorize")
		if !ok || kind != trace.SpanKindInternal {
			t.Fatalf("authorize span present=%v kind=%v", ok, kind)
		}
		want := map[string]string{"instancez.realtime.private": boolStr(c.sub.Private), "instancez.realtime.read": c.read, "instancez.realtime.write": c.write}
		for k, v := range want {
			if a[k] != v {
				t.Errorf("%s = %q, want %q (%v)", k, a[k], v, a)
			}
		}
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestLeaseSpanCountsReapedAndSweptRows(t *testing.T) {
	r := recorder()
	env := itSetup(t)
	eng := env.engine("gw1", nil)
	env.insertRows(2, "gw1", "b1")
	env.insertRows(3, "dead", "b0")
	from := len(r.Ended())
	if _, err := eng.Lease(context.Background(), leaseReq("gw1", "b1")); err != nil {
		t.Fatal(err)
	}
	a, kind, ok := spanSince(r, from, "realtime.lease")
	if !ok || kind != trace.SpanKindServer {
		t.Fatalf("lease span present=%v kind=%v", ok, kind)
	}
	if a["instancez.realtime.swept"] != "5" {
		t.Errorf("swept = %q, want 5 (2 unreported + 3 dead): %v", a["instancez.realtime.swept"], a)
	}
}
