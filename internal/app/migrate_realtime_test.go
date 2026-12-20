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
		for _, tbl := range []string{"gateways", "subscriptions", "bindings", "presence"} {
			mustContain(t, got, "CREATE UNLOGGED TABLE IF NOT EXISTS realtime."+tbl+" (")
		}
		for _, tbl := range []string{"binding_gen", "messages"} {
			mustContain(t, got, "CREATE TABLE IF NOT EXISTS realtime."+tbl+" (")
		}
		mustNotContain(t, got, "SET UNLOGGED")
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
	roles := domain.DefaultRoles()
	for _, s := range realtimeProvisioning(roles) {
		if strings.HasPrefix(s, "CREATE TABLE ") || strings.HasPrefix(s, "CREATE INDEX ") || strings.HasPrefix(s, "CREATE SCHEMA ") {
			if !strings.Contains(s, "IF NOT EXISTS") {
				t.Errorf("not idempotent: %.60s", s)
			}
		}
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
	got := strings.Join(realtimeProvisioning(roles), "\n")
	mustContain(t, got, "GRANT SELECT, INSERT (id, topic, extension, payload, event, private, binary_payload) ON realtime.messages TO web_anon, web_user;")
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

func rtTable(rt *domain.TableRealtime, extra ...domain.Field) domain.Table {
	fields := append([]domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}}, extra...)
	return domain.Table{Fields: fields, Realtime: rt}
}

func TestGenerateRealtimeTriggers(t *testing.T) {
	got := strings.Join(generateRealtimeTriggers("todos", rtTable(&domain.TableRealtime{})), "\n")
	for _, want := range []string{
		"CREATE OR REPLACE TRIGGER inz_rt_ins AFTER INSERT ON todos\n  REFERENCING NEW TABLE AS inz_new FOR EACH STATEMENT",
		"CREATE OR REPLACE TRIGGER inz_rt_upd_pre BEFORE UPDATE ON todos\n  FOR EACH STATEMENT",
		"CREATE OR REPLACE TRIGGER inz_rt_upd AFTER UPDATE ON todos\n  FOR EACH ROW",
		"CREATE OR REPLACE TRIGGER inz_rt_del AFTER DELETE ON todos\n  REFERENCING OLD TABLE AS inz_old FOR EACH STATEMENT",
		"current_setting('realtime.t_",
		"EXECUTE FUNCTION realtime.capture_update('realtime.t_",
	} {
		mustContain(t, got, want)
	}
	if n := strings.Count(got, "WHEN (current_setting('realtime.capture', true) IS NOT DISTINCT FROM 'on'"); n != 4 {
		t.Errorf("want WHEN on all four triggers, got %d", n)
	}
	mustContain(t, strings.Join(generateRealtimeTriggers("todos", domain.Table{Schema: "app", Realtime: &domain.TableRealtime{}}), "\n"), "ON app.todos")
}

func TestGenerateRealtimeTriggersOffOrNil(t *testing.T) {
	disabled := &domain.TableRealtime{}
	if err := disabled.UnmarshalJSON([]byte("false")); err != nil {
		t.Fatal(err)
	}
	for name, tbl := range map[string]domain.Table{"nil": rtTable(nil), "disabled": rtTable(disabled)} {
		if got := generateRealtimeTriggers("todos", tbl); len(got) != 0 {
			t.Errorf("%s: want no triggers, got %v", name, got)
		}
	}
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

func TestPlanRealtimeToggleOnOff(t *testing.T) {
	on := &domain.Config{Tables: map[string]domain.Table{"todos": rtTable(&domain.TableRealtime{})}}
	off := &domain.Config{Tables: map[string]domain.Table{"todos": rtTable(nil)}}
	roles := domain.DefaultRoles()

	enabled := strings.Join(planUpdateStatements(off, on, roles), "\n")
	if n := strings.Count(enabled, "CREATE OR REPLACE TRIGGER inz_rt_"); n != 4 {
		t.Errorf("toggle on: want 4 table triggers, got %d", n)
	}
	mustContain(t, enabled, "tgname = 'inz_rt_msg'")
	mustNotContain(t, enabled, "DROP TRIGGER IF EXISTS inz_rt_")

	disabled := planUpdateStatements(on, off, roles)
	joined := strings.Join(disabled, "\n")
	for _, trg := range []string{"inz_rt_ins", "inz_rt_upd_pre", "inz_rt_upd", "inz_rt_del"} {
		mustContain(t, joined, "DROP TRIGGER IF EXISTS "+trg+" ON todos;")
	}
	mustNotContain(t, joined, "CREATE OR REPLACE TRIGGER inz_rt_ins")

	mustContain(t, strings.Join(planFromScratchStatements(on, roles), "\n"), "CREATE OR REPLACE TRIGGER inz_rt_ins")
	mustNotContain(t, strings.Join(planFromScratchStatements(off, roles), "\n"), "TRIGGER inz_rt_ins")
}

func TestPlanRealtimeRemovedTableDropsNoTriggerStatements(t *testing.T) {
	on := &domain.Config{Tables: map[string]domain.Table{"todos": rtTable(&domain.TableRealtime{})}}
	if got := diffRemovedRealtimeTriggers(on, &domain.Config{}); len(got) != 0 {
		t.Errorf("DROP TABLE removes triggers, got %v", got)
	}
	if got := diffRemovedRealtimeTriggers(on, on); len(got) != 0 {
		t.Errorf("unchanged config must emit nothing, got %v", got)
	}
}

func TestPlanRealtimeTriggersFollowRename(t *testing.T) {
	old := &domain.Config{Tables: map[string]domain.Table{"notes": rtTable(&domain.TableRealtime{})}}
	renamed := rtTable(&domain.TableRealtime{})
	renamed.RenamedFrom = "notes"
	updated := &domain.Config{Tables: map[string]domain.Table{"memos": renamed}}

	stmts := planUpdateStatements(old, updated, domain.DefaultRoles())
	joined := strings.Join(stmts, "\n")
	mustContain(t, joined, "ALTER TABLE notes RENAME TO memos;")
	mustContain(t, joined, "CREATE OR REPLACE TRIGGER inz_rt_upd AFTER UPDATE ON memos")
	mustNotContain(t, joined, "DROP TRIGGER IF EXISTS inz_rt_")
	mustNotContain(t, joined, "ON notes")
}

func TestPlanRealtimeRenameAndToggleOff(t *testing.T) {
	old := &domain.Config{Tables: map[string]domain.Table{"notes": rtTable(&domain.TableRealtime{})}}
	renamed := rtTable(nil)
	renamed.RenamedFrom = "notes"
	updated := &domain.Config{Tables: map[string]domain.Table{"memos": renamed}}

	joined := strings.Join(planUpdateStatements(old, updated, domain.DefaultRoles()), "\n")
	mustContain(t, joined, "DROP TRIGGER IF EXISTS inz_rt_ins ON memos;")
	mustNotContain(t, joined, "CREATE OR REPLACE TRIGGER inz_rt_ins")
}

func TestRealtimeCacheKeyNoDotCollision(t *testing.T) {
	if realtimeCacheKey("a", "b.c") == realtimeCacheKey("a.b", "c") {
		t.Error("schema/table split must not collide")
	}
}
