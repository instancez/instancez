package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func rtCfg(policies ...domain.RealtimePolicy) *domain.Config {
	return &domain.Config{Version: 1, Realtime: &domain.Realtime{Policies: policies}}
}

func TestPlanRealtimeSchemaAlwaysEmitted(t *testing.T) {
	roles := domain.DefaultRoles()
	for name, stmts := range map[string][]string{
		"scratch": planFromScratchStatements(&domain.Config{Version: 1}, roles),
		"update":  planUpdateStatements(&domain.Config{Version: 1}, &domain.Config{Version: 1}, roles),
	} {
		got := strings.Join(stmts, "\n")
		mustContain(t, got, "CREATE SCHEMA IF NOT EXISTS realtime;")
		for _, tbl := range realtimeStateTables {
			mustContain(t, got, "CREATE TABLE IF NOT EXISTS realtime."+tbl+" (")
		}
		mustContain(t, got, "CREATE OR REPLACE FUNCTION realtime.authorize(")
		mustContain(t, got, "ALTER TABLE realtime.messages ENABLE ROW LEVEL SECURITY;")
		if stmts[len(stmts)-1] != realtimeMaintainStatement {
			t.Errorf("%s: maintain() must be the last statement, got %q", name, stmts[len(stmts)-1])
		}
	}
}

func TestPlanRealtimeOrdering(t *testing.T) {
	cfg := rtCfg(domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"})
	cfg.RPC = map[string]domain.Function{"f": {Language: "sql", Returns: domain.FuncReturn{Type: "int"}, Body: "SELECT 1"}}
	for name, stmts := range map[string][]string{
		"scratch": planFromScratchStatements(cfg, domain.DefaultRoles()),
		"update":  planUpdateStatements(cfg, cfg, domain.DefaultRoles()),
	} {
		idx := func(prefix string) int {
			return slices.IndexFunc(stmts, func(s string) bool { return strings.HasPrefix(s, prefix) })
		}
		rpc, pol := idx(`CREATE OR REPLACE FUNCTION public."f"(`), idx("CREATE POLICY realtime_messages_select_0")
		auth := idx("CREATE OR REPLACE FUNCTION realtime.authorize(")
		if auth < 0 || rpc < 0 || pol < 0 || auth >= rpc || rpc >= pol {
			t.Errorf("%s: want realtime functions < rpc < realtime policies, got %d %d %d", name, auth, rpc, pol)
		}
	}
}

func TestPlanRealtimePoliciesCompile(t *testing.T) {
	got := strings.Join(generateRealtimePolicies(&domain.Realtime{Policies: []domain.RealtimePolicy{
		{Operations: []string{"select", "insert"}, Extensions: []string{"broadcast", "presence"}, Using: "realtime.topic() LIKE 'room:%'", WithCheck: "true", Type: "restrictive"},
		{Operations: []string{"insert"}, WithCheck: "auth.uid() IS NOT NULL"},
	}}), "\n")
	mustContain(t, got, "CREATE POLICY realtime_messages_select_0 ON realtime.messages AS RESTRICTIVE FOR SELECT USING (extension = ANY ('{broadcast,presence}') AND (realtime.topic() LIKE 'room:%'));")
	mustContain(t, got, "CREATE POLICY realtime_messages_insert_0 ON realtime.messages AS RESTRICTIVE FOR INSERT WITH CHECK (extension = ANY ('{broadcast,presence}') AND (true));")
	mustContain(t, got, "realtime_messages_insert_1 ON realtime.messages AS PERMISSIVE FOR INSERT WITH CHECK (extension = ANY ('{broadcast,presence}') AND (auth.uid() IS NOT NULL));")
	mustNotContain(t, got, "FORCE ROW LEVEL SECURITY")
}

func TestPlanRealtimePoliciesPersistenceOnly(t *testing.T) {
	got := strings.Join(generateRealtimePolicies(&domain.Realtime{Policies: []domain.RealtimePolicy{
		{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "true"},
	}}), "\n")
	mustContain(t, got, "extension = ANY ('{persistence}')")
}

func TestPlanRealtimePoliciesNone(t *testing.T) {
	for _, rt := range []*domain.Realtime{nil, {}} {
		got := generateRealtimePolicies(rt)
		if len(got) != 1 || !strings.Contains(got[0], "ENABLE ROW LEVEL SECURITY") {
			t.Fatalf("no policies must only enable RLS (deny all), got %v", got)
		}
	}
}

func TestPlanRealtimePoliciesShrink(t *testing.T) {
	p := domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}
	got := strings.Join(diffRemovedRealtimePolicies(rtCfg(p, p, p), rtCfg(p)), "\n")
	mustContain(t, got, "DROP POLICY IF EXISTS realtime_messages_select_1 ON realtime.messages;")
	mustContain(t, got, "DROP POLICY IF EXISTS realtime_messages_select_2 ON realtime.messages;")
	mustNotContain(t, got, "select_0")
}

func TestPlanRealtimePoliciesShrinkEdges(t *testing.T) {
	both := domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}
	sel := domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}
	if got := strings.Join(diffRemovedRealtimePolicies(rtCfg(both), rtCfg(sel)), "\n"); !strings.Contains(got, "realtime_messages_insert_0") || strings.Contains(got, "select_0") {
		t.Errorf("dropped op must be removed alone, got %q", got)
	}
	if got := diffRemovedRealtimePolicies(rtCfg(both), &domain.Config{}); len(got) != 2 {
		t.Errorf("realtime block removed drops all, got %v", got)
	}
	if got := diffRemovedRealtimePolicies(&domain.Config{}, rtCfg(both)); len(got) != 0 {
		t.Errorf("nothing old means nothing to drop, got %v", got)
	}
	if got := diffRemovedRealtimePolicies(rtCfg(both), rtCfg(both)); len(got) != 0 {
		t.Errorf("unchanged must drop nothing, got %v", got)
	}
}

func TestPlanRealtimeShrinkWiredIntoUpdate(t *testing.T) {
	p := domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}
	got := strings.Join(planUpdateStatements(rtCfg(p, p), rtCfg(p), domain.DefaultRoles()), "\n")
	mustContain(t, got, "DROP POLICY IF EXISTS realtime_messages_select_1 ON realtime.messages;")
}

func TestPlanRealtimeIdempotent(t *testing.T) {
	cfg := rtCfg(domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"})
	roles := domain.DefaultRoles()
	a := strings.Join(planUpdateStatements(cfg, cfg, roles), "\n")
	b := strings.Join(planUpdateStatements(cfg, cfg, roles), "\n")
	if a != b {
		t.Fatal("plan must be deterministic")
	}
	for _, s := range realtimeProvisioning(roles) {
		if strings.HasPrefix(s, "CREATE TABLE ") || strings.HasPrefix(s, "CREATE INDEX ") || strings.HasPrefix(s, "CREATE SCHEMA ") {
			if !strings.Contains(s, "IF NOT EXISTS") {
				t.Errorf("not idempotent: %.60s", s)
			}
		}
	}
}

func TestRealtimeNoSequences(t *testing.T) {
	got := strings.ToLower(strings.Join(realtimeProvisioning(domain.DefaultRoles()), "\n"))
	for _, bad := range []string{"serial", "identity", "nextval", "create sequence"} {
		if strings.Contains(got, bad) {
			t.Errorf("realtime state must not use %q", bad)
		}
	}
}

func TestRealtimeGrantsUseConfiguredRoles(t *testing.T) {
	roles := domain.Roles{Authenticator: "a", Anon: "web_anon", Authenticated: "web_user", Service: "web_admin"}
	got := strings.Join(realtimeProvisioning(roles), "\n")
	mustContain(t, got, "GRANT SELECT, INSERT ON realtime.messages TO web_anon, web_user;")
	mustContain(t, got, "TO web_admin;")
	mustNotContain(t, got, "service_role")
}

func TestRealtimeIsReservedSchema(t *testing.T) {
	if !isReservedSchema("realtime") {
		t.Fatal("realtime must be reserved")
	}
}

func TestRealtimeBaselinePlanKeepsDropInsideFunctionBody(t *testing.T) {
	stmts := planFromScratchStatements(&domain.Config{Version: 1}, domain.DefaultRoles())
	for _, s := range stmts {
		if !strings.Contains(strings.ToUpper(s), "DROP ") {
			continue
		}
		if !strings.Contains(s, "$$") {
			t.Errorf("DROP outside a function body in baseline plan: %.80s", s)
		}
	}
}
