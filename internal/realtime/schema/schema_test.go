package schema

import (
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func mustContain(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("missing %q", want)
	}
}

func mustNotContain(t *testing.T, got, bad string) {
	t.Helper()
	if strings.Contains(got, bad) {
		t.Errorf("unexpected %q", bad)
	}
}

func TestRealtimeNoSequences(t *testing.T) {
	state := append(generateRealtimeSchema(domain.DefaultRoles()), generateRealtimeFunctions(domain.DefaultRoles())...)
	got := strings.ToLower(strings.Join(state, "\n"))
	for _, bad := range []string{"serial", "identity", "nextval", "create sequence"} {
		if strings.Contains(got, bad) {
			t.Errorf("realtime state must not use %q", bad)
		}
	}
}

func TestRealtimeGrantsUseConfiguredRoles(t *testing.T) {
	roles := domain.Roles{Authenticator: "a", Anon: "web_anon", Authenticated: "web_user", Service: "web_admin"}
	got := strings.Join(Provisioning(roles), "\n")
	mustContain(t, got, "GRANT SELECT, INSERT (id, topic, extension, payload, event, private, binary_payload) ON realtime.messages TO web_anon, web_user;")
	mustContain(t, got, "TO web_admin;")
	mustNotContain(t, got, "service_role")
}

func TestGenerateRealtimeCaptureFunctionsPinned(t *testing.T) {
	fns := generateRealtimeCaptureFunctions()
	got := strings.Join(fns, "\n")
	for _, name := range []string{"_subscribed", "_ensure_buffer", "capture", "capture_update", "capture_prime", "drain", "drain_gens"} {
		mustContain(t, got, "CREATE OR REPLACE FUNCTION realtime."+name+"(")
	}
	for _, fn := range fns {
		if !strings.HasPrefix(fn, "CREATE OR REPLACE FUNCTION") {
			continue
		}
		mustContain(t, fn, "SECURITY DEFINER SET search_path = pg_catalog, pg_temp")
	}
}

func TestCaptureFunctionGrants(t *testing.T) {
	got := strings.Join(generateRealtimeFunctionGrants(domain.DefaultRoles()), "\n")
	mustContain(t, got, "REVOKE ALL ON FUNCTION realtime._subscribed(text, text), realtime._ensure_buffer(), realtime.capture(), realtime.capture_update(), realtime.capture_prime(), realtime.capture_messages(), realtime.drain(), realtime.drain_gens() FROM PUBLIC;")
	mustContain(t, got, "GRANT EXECUTE ON FUNCTION realtime.drain(), realtime.drain_gens() TO ")
}

func TestLiveGatewayJoinUsedEverywhere(t *testing.T) {
	got := strings.Join(Provisioning(domain.DefaultRoles()), "\n")
	if n := strings.Count(got, "g.lease_expires > now()"); n != 4 {
		t.Fatalf("liveness predicate appears %d times, want 4 (_live, _presence_state, _presence track and untrack)", n)
	}
	if n := strings.Count(got, LiveGatewayJoin); n != 4 {
		t.Fatalf("LiveGatewayJoin appears %d times, want 4", n)
	}
}

func TestUpsertGatewayDefinedOnce(t *testing.T) {
	got := strings.Join(Provisioning(domain.DefaultRoles()), "\n")
	if n := strings.Count(got, "ON CONFLICT (id) DO UPDATE SET boot"); n != 1 {
		t.Fatalf("gateway upsert appears %d times, want 1", n)
	}
	up, join := strings.Index(got, "realtime._upsert_gateway(p_id text"), strings.Index(got, "realtime._join(p jsonb)")
	if up < 0 || join < 0 || up > join {
		t.Fatalf("_upsert_gateway at %d must precede _join at %d", up, join)
	}
	mustContain(t, got, "PERFORM realtime._upsert_gateway(p->>'gateway_id'")
	mustContain(t, got, "realtime._join(jsonb), realtime._upsert_gateway(text, text, text, bigint)")
}
