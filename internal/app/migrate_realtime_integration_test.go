//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

const rtUser = "11111111-1111-1111-1111-111111111111"

var (
	rtAnon    = domain.Session{Role: "anon"}
	rtAuthed  = domain.Session{Role: "authenticated", UserID: rtUser, IsAuthenticated: true}
	rtService = domain.Session{Role: "service_role"}
)

func rtConfig(policies ...domain.RealtimePolicy) *domain.Config {
	return &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Policies: policies}}
}

func rtSetup(t *testing.T, cfg *domain.Config) (domain.OwnerDB, domain.RequestDB) {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	return owner, req
}

func rtBegin(t *testing.T, req domain.RequestDB, s domain.Session) domain.Tx {
	t.Helper()
	ctx, err := req.WithRLS(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := req.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func rtAuthorize(t *testing.T, req domain.RequestDB, s domain.Session, topic string, read, write []string) (string, string) {
	t.Helper()
	tx := rtBegin(t, req, s)
	row, err := tx.QueryRow(context.Background(),
		`SELECT read_ok::text AS r, write_ok::text AS w FROM realtime.authorize($1, $2::text[], $3::text[])`, topic, read, write)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(row["r"]), fmt.Sprint(row["w"])
}

func utcDay(offset int) string {
	return time.Now().UTC().AddDate(0, 0, offset).Format("2006_01_02")
}

func partitionExists(t *testing.T, db domain.OwnerDB, day string) bool {
	t.Helper()
	row, err := db.QueryRow(context.Background(), `SELECT to_regclass('realtime.messages_' || $1) IS NOT NULL AS ok`, day)
	if err != nil {
		t.Fatal(err)
	}
	return row["ok"] == true
}

func TestRealtimeSchemaApplies(t *testing.T) {
	owner, _ := rtSetup(t, &domain.Config{Version: 1})
	ctx := context.Background()
	m := app.NewMigrator(owner)
	p := domain.RealtimePolicy{Operations: []string{"select"}, Using: "true"}
	for i, cfg := range []*domain.Config{rtConfig(p), rtConfig(p, p), rtConfig()} {
		if err := m.Apply(ctx, cfg); err != nil {
			t.Fatalf("reapply %d: %v", i, err)
		}
	}
	if err := m.ProvisionIdempotent(ctx, rtConfig(p)); err != nil {
		t.Fatalf("provision idempotent: %v", err)
	}
	if err := m.Harden(ctx, rtConfig(p)); err != nil {
		t.Fatalf("harden: %v", err)
	}
	for _, tbl := range []string{"gateways", "subscriptions", "bindings", "binding_gen", "presence", "messages"} {
		row, err := owner.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL AS ok`, "realtime."+tbl)
		if err != nil || row["ok"] != true {
			t.Errorf("realtime.%s missing (%v)", tbl, err)
		}
	}
}

func relPersistence(t *testing.T, db domain.OwnerDB, tbl string) string {
	t.Helper()
	row, err := db.QueryRow(context.Background(), `SELECT relpersistence::text AS p FROM pg_class WHERE oid = to_regclass($1)`, "realtime."+tbl)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(row["p"])
}

func assertRealtimePersistence(t *testing.T, db domain.OwnerDB) {
	t.Helper()
	want := map[string]string{"gateways": "u", "subscriptions": "u", "bindings": "u", "presence": "u", "binding_gen": "p", "messages": "p"}
	for tbl, p := range want {
		if got := relPersistence(t, db, tbl); got != p {
			t.Errorf("realtime.%s relpersistence = %q, want %q", tbl, got, p)
		}
	}
}

func TestRealtimeStateTablesConvertFromLogged(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	ctx := context.Background()
	assertRealtimePersistence(t, owner)
	for _, tbl := range []string{"gateways", "subscriptions", "bindings", "presence"} {
		if err := owner.ExecDDL(ctx, "ALTER TABLE realtime."+tbl+" SET LOGGED"); err != nil {
			t.Fatalf("set logged %s: %v", tbl, err)
		}
	}
	if err := owner.ExecDDL(ctx, `INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role)
VALUES ('c1', 't1', false, '1', 'g1', 'b1', '2.0.0', 'anon');
INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name) VALUES ('c1', 't1', 0, 1, '*', 'public', 'x')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A busy table must not fail boot; the heal waits for the next one.
	hold, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec(ctx, "LOCK TABLE realtime.presence IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	if err := app.NewMigrator(owner).LockTimeout(200*time.Millisecond).Harden(ctx, rtConfig()); err != nil {
		t.Fatalf("harden with a busy table: %v", err)
	}
	if got := relPersistence(t, owner, "subscriptions"); got != "p" {
		t.Fatalf("subscriptions converted while presence was locked: %q", got)
	}
	_ = hold.Rollback(ctx)

	if err := app.NewMigrator(owner).Harden(ctx, rtConfig()); err != nil {
		t.Fatalf("harden: %v", err)
	}
	assertRealtimePersistence(t, owner)
	row, err := owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM realtime.subscriptions)::int AS s, (SELECT count(*) FROM realtime.bindings)::int AS b`)
	if err != nil || fmt.Sprint(row["s"]) != "1" || fmt.Sprint(row["b"]) != "1" {
		t.Fatalf("rows lost in conversion: %v %v", row, err)
	}
}

func TestMaintainCreatesAndDrops(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	ctx := context.Background()
	for _, off := range []int{-4, -3} {
		d := time.Now().UTC().AddDate(0, 0, off)
		_, err := owner.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE realtime.messages_%s PARTITION OF realtime.messages FOR VALUES FROM ('%s') TO ('%s')`,
			utcDay(off), d.Format("2006-01-02"), d.AddDate(0, 0, 1).Format("2006-01-02")))
		if err != nil {
			t.Fatalf("seed partition %d: %v", off, err)
		}
	}
	if _, err := owner.Exec(ctx, fmt.Sprintf(`INSERT INTO realtime.messages (topic, extension, inserted_at) VALUES ('t','broadcast', '%s 12:00')`,
		time.Now().UTC().AddDate(0, 0, -4).Format("2006-01-02"))); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	if _, err := owner.Exec(ctx, `SELECT realtime.maintain()`); err != nil {
		t.Fatalf("maintain: %v", err)
	}
	for off := -1; off <= 3; off++ {
		if !partitionExists(t, owner, utcDay(off)) {
			t.Errorf("partition for day %+d missing", off)
		}
	}
	if partitionExists(t, owner, utcDay(-4)) {
		t.Error("partition bounded 4 days ago must be dropped")
	}
	if !partitionExists(t, owner, utcDay(-3)) {
		t.Error("partition inside the 72h window must stay")
	}
	if _, err := owner.Exec(ctx, `SELECT realtime.maintain()`); err != nil {
		t.Fatalf("maintain is not idempotent: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.messages`)
	if err != nil || fmt.Sprint(row["n"]) != "0" {
		t.Errorf("dropped partition must take its rows, got %v %v", row, err)
	}
}

func TestEnsurePartitionConcurrent(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	ctx := context.Background()
	const q = `SELECT realtime._ensure_partition(timezone('utc', now()) + interval '10 days')`
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := owner.Exec(ctx, q); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent ensure: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM pg_inherits WHERE inhparent = 'realtime.messages'::regclass AND inhrelid::regclass::text = 'realtime.messages_' || $1`, utcDay(10))
	if err != nil || fmt.Sprint(row["n"]) != "1" {
		t.Fatalf("want exactly one partition, got %v %v", row, err)
	}
}

func TestEnsurePartitionRejectsFarTimestamps(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	for _, iv := range []string{"90 days", "-90 days"} {
		_, err := owner.Exec(context.Background(), `SELECT realtime._ensure_partition(timezone('utc', now()) + $1::interval)`, iv)
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("%s: want out of range error, got %v", iv, err)
		}
	}
}

func TestAuthorizeReadWrite(t *testing.T) {
	topicRole := "realtime.topic() = 'room:1' AND auth.role() = 'authenticated'"
	sel := domain.RealtimePolicy{Operations: []string{"select"}, Using: topicRole}
	ins := domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: topicRole}
	persist := domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"persistence"}, WithCheck: "true"}
	allow := domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}
	deny := domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "false", WithCheck: "false", Type: "restrictive"}
	bcastRead := domain.RealtimePolicy{Operations: []string{"select"}, Extensions: []string{"broadcast"}, Using: "true"}
	presWrite := domain.RealtimePolicy{Operations: []string{"insert"}, Extensions: []string{"presence"}, WithCheck: "true"}
	defaultExt := domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "true"}
	read, write := []string{"broadcast", "presence"}, []string{"broadcast", "presence", "persistence"}
	cases := []struct {
		name         string
		policies     []domain.RealtimePolicy
		session      domain.Session
		topic        string
		read, write  []string
		wantR, wantW string
	}{
		{"none", nil, rtAuthed, "room:1", read, write, "{f,f}", "{f,f,f}"},
		{"select only", []domain.RealtimePolicy{sel}, rtAuthed, "room:1", read, write, "{t,t}", "{f,f,f}"},
		{"insert only", []domain.RealtimePolicy{ins}, rtAuthed, "room:1", read, write, "{f,f}", "{t,t,f}"},
		{"insert with persistence", []domain.RealtimePolicy{persist}, rtAuthed, "room:1", read, write, "{f,f}", "{f,f,t}"},
		{"both", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:1", read, write, "{t,t}", "{t,t,f}"},
		{"topic mismatch", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:2", read, write, "{f,f}", "{f,f,f}"},
		{"anon denied", []domain.RealtimePolicy{sel, ins}, rtAnon, "room:1", read, write, "{f,f}", "{f,f,f}"},
		{"unicode topic", []domain.RealtimePolicy{sel, ins}, rtAuthed, "room:é\u200d", read, write, "{f,f}", "{f,f,f}"},
		{"restrictive vetoes", []domain.RealtimePolicy{allow, deny}, rtAuthed, "room:1", []string{"broadcast"}, []string{"broadcast"}, "{f}", "{f}"},
		{"empty probes", []domain.RealtimePolicy{allow}, rtAuthed, "room:1", nil, nil, "{}", "{}"},
		{"extension scoping", []domain.RealtimePolicy{bcastRead, presWrite}, rtAuthed, "room:1", read, write, "{t,f}", "{f,t,f}"},
		{"default extensions exclude persistence", []domain.RealtimePolicy{defaultExt}, rtAuthed, "room:1", nil, write, "{}", "{t,t,f}"},
	}
	owner, req := dbboot.StartContainer(t)
	m := app.NewMigrator(owner)
	for _, c := range cases {
		if err := m.Apply(context.Background(), rtConfig(c.policies...)); err != nil {
			t.Fatalf("%s: apply: %v", c.name, err)
		}
		r, w := rtAuthorize(t, req, c.session, c.topic, c.read, c.write)
		if r != c.wantR || w != c.wantW {
			t.Errorf("%s: got read=%s write=%s, want read=%s write=%s", c.name, r, w, c.wantR, c.wantW)
		}
	}
}

func TestAuthorizeRollsBackProbes(t *testing.T) {
	owner, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}))
	count := func() string {
		row, err := owner.QueryRow(context.Background(), `SELECT count(*) AS n FROM realtime.messages`)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(row["n"])
	}
	before := count()
	r, w := rtAuthorize(t, req, rtAuthed, "room:1", []string{"broadcast"}, []string{"broadcast"})
	if r != "{t}" || w != "{t}" {
		t.Fatalf("probes must succeed first, got %s %s", r, w)
	}
	if after := count(); after != before {
		t.Errorf("probes leaked: %s -> %s", before, after)
	}
}

func deniedWith42501(t *testing.T, req domain.RequestDB, s domain.Session, sql string) bool {
	t.Helper()
	tx := rtBegin(t, req, s)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err := tx.Exec(context.Background(), sql)
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func TestRealtimeGrants(t *testing.T) {
	_, req := rtSetup(t, rtConfig())
	ctx := context.Background()
	denied := func(s domain.Session, sql string) {
		t.Helper()
		if !deniedWith42501(t, req, s, sql) {
			t.Errorf("%s must get insufficient_privilege: %s", s.Role, sql)
		}
	}
	state := []string{"gateways", "subscriptions", "bindings", "binding_gen", "presence"}
	for _, tbl := range state {
		for _, s := range []domain.Session{rtAnon, rtAuthed} {
			denied(s, "SELECT 1 FROM realtime."+tbl)
			denied(s, "INSERT INTO realtime."+tbl+" DEFAULT VALUES")
			denied(s, "UPDATE realtime."+tbl+" SET "+firstColumn(tbl)+" = 'x'")
			denied(s, "DELETE FROM realtime."+tbl)
		}
		tx := rtBegin(t, req, rtService)
		if _, err := tx.Query(ctx, "SELECT * FROM realtime."+tbl); err != nil {
			t.Errorf("service_role must read realtime.%s: %v", tbl, err)
		}
		_ = tx.Rollback(ctx)
	}
	for _, s := range []domain.Session{rtAnon, rtAuthed} {
		denied(s, "SELECT realtime.maintain()")
		denied(s, "DELETE FROM realtime.messages")
		denied(s, "UPDATE realtime.messages SET topic = 'x'")
		denied(s, "SELECT 1 FROM realtime.messages_"+utcDay(0))
		denied(s, "INSERT INTO realtime.messages_"+utcDay(0)+" (topic, extension) VALUES ('t', 'broadcast')")
		for _, col := range []string{"inserted_at", "expires_at", "skip_broadcast", "updated_at"} {
			denied(s, "INSERT INTO realtime.messages (topic, extension, "+col+") VALUES ('t', 'broadcast', DEFAULT)")
		}
	}
	tx := rtBegin(t, req, rtService)
	if _, err := tx.Exec(ctx, "SELECT realtime.maintain()"); err != nil {
		t.Errorf("service_role maintain: %v", err)
	}
}

func TestRealtimeGrantCheckDetectsLeak(t *testing.T) {
	owner, req := rtSetup(t, rtConfig())
	stmts := []string{"INSERT INTO realtime.gateways DEFAULT VALUES", "UPDATE realtime.gateways SET id = 'x'"}
	for _, q := range stmts {
		if !deniedWith42501(t, req, rtAnon, q) {
			t.Fatalf("baseline must be denied: %s", q)
		}
	}
	if _, err := owner.Exec(context.Background(), "GRANT INSERT, UPDATE ON realtime.gateways TO anon"); err != nil {
		t.Fatal(err)
	}
	for _, q := range stmts {
		if deniedWith42501(t, req, rtAnon, q) {
			t.Errorf("check must notice a leaked grant: %s", q)
		}
	}
}

func firstColumn(tbl string) string {
	return map[string]string{"gateways": "id", "subscriptions": "conn_id", "bindings": "conn_id", "binding_gen": "schema_name", "presence": "conn_id"}[tbl]
}

func TestRealtimeClientInsertColumns(t *testing.T) {
	_, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "true"}))
	ctx := context.Background()
	tx := rtBegin(t, req, rtAuthed)
	if _, err := tx.Exec(ctx, `INSERT INTO realtime.messages (id, topic, extension, payload, event, private) VALUES (gen_random_uuid(), 'room:1', 'broadcast', '{}', 'e', true)`); err != nil {
		t.Errorf("send-shaped insert must work: %v", err)
	}
	_ = tx.Rollback(ctx)
	tx = rtBegin(t, req, rtAuthed)
	if _, err := tx.Exec(ctx, `INSERT INTO realtime.messages (topic, extension, expires_at) VALUES ('room:1', 'broadcast', 'infinity')`); err == nil {
		t.Error("clients must not set expires_at")
	}
}

func TestHardenSkipsRealtimePolicies(t *testing.T) {
	owner, _ := rtSetup(t, &domain.Config{Version: 1})
	ctx := context.Background()
	cfg := rtConfig(domain.RealtimePolicy{Operations: []string{"select"}, Using: "public.missing_fn()"})
	if err := app.NewMigrator(owner).Harden(ctx, cfg); err != nil {
		t.Fatalf("harden must not fail on unmigrated policy: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_policies WHERE schemaname='realtime') AS n,
		(SELECT relrowsecurity FROM pg_class WHERE oid = 'realtime.messages'::regclass) AS rls`)
	if err != nil || fmt.Sprint(row["n"]) != "0" || row["rls"] != true {
		t.Errorf("want no policy and RLS on, got %v %v", row, err)
	}
}

func TestEnsurePartitionNull(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	_, err := owner.Exec(context.Background(), `SELECT realtime._ensure_partition(NULL)`)
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("want out of range error, got %v", err)
	}
}

func TestRealtimeProbeRowsNeverReplayable(t *testing.T) {
	owner, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"select", "insert"}, Using: "true", WithCheck: "true"}))
	ctx := context.Background()
	for name, q := range map[string]string{
		"read probe":  `SELECT realtime.authorize('room:1', '{broadcast}', '{}')`,
		"write probe": `SELECT realtime.authorize('room:1', '{}', '{broadcast,presence}')`,
	} {
		tx := rtBegin(t, req, rtAuthed)
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS total,
		count(*) FILTER (WHERE COALESCE(expires_at, 'infinity') > timezone('utc', now()) OR NOT skip_broadcast) AS live
		FROM realtime.messages`)
	if err != nil || fmt.Sprint(row["total"]) != "3" || fmt.Sprint(row["live"]) != "0" {
		t.Errorf("committed probe rows must be expired and skip_broadcast, got %v %v", row, err)
	}
}

func TestRealtimeClientSendNotSealed(t *testing.T) {
	owner, req := rtSetup(t, rtConfig(domain.RealtimePolicy{Operations: []string{"insert"}, WithCheck: "true"}))
	ctx := context.Background()
	tx := rtBegin(t, req, rtAuthed)
	if _, err := tx.Exec(ctx, `INSERT INTO realtime.messages (topic, extension, private) VALUES ('room:1', 'broadcast', true)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := owner.QueryRow(ctx, `SELECT skip_broadcast, expires_at IS NULL AS open FROM realtime.messages`)
	if err != nil || row["skip_broadcast"] != false || row["open"] != true {
		t.Errorf("normal sends must stay live, got %v %v", row, err)
	}
}

func TestProbeAndEnsurePartitionRejectDirectAPICalls(t *testing.T) {
	_, req := rtSetup(t, rtConfig(rtAllowInsert))
	ctx := context.Background()
	for _, s := range []domain.Session{rtAnon, rtAuthed} {
		for name, q := range map[string]string{
			"_probe":            `SELECT realtime._probe('room:1', '{broadcast}')`,
			"_ensure_partition": `SELECT realtime._ensure_partition()`,
		} {
			tx := rtBegin(t, req, s)
			_, err := tx.Exec(ctx, q)
			_ = tx.Rollback(ctx)
			if err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s as %s: want permission denied, got %v", name, s.Role, err)
			}
		}
	}
	tx := rtBegin(t, req, rtAuthed)
	defer func() { _ = tx.Rollback(ctx) }()
	for name, q := range map[string]string{
		"authorize": `SELECT realtime.authorize('room:1', '{broadcast}', '{broadcast}')`,
		"send":      `SELECT realtime.send('{}'::jsonb, 'e', 'room:1')`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Errorf("%s must keep working through its definer helpers: %v", name, err)
		}
	}
}

func TestRealtimeInternalFunctionsNotCallableByUsers(t *testing.T) {
	owner, _ := rtSetup(t, rtConfig())
	for _, fn := range []string{"realtime._join(jsonb)", "realtime._presence(jsonb)", "realtime._live(text, boolean)", "realtime._presence_state(text, boolean)"} {
		for role, want := range map[string]bool{"anon": false, "authenticated": false, "service_role": true} {
			row, err := owner.QueryRow(context.Background(), `SELECT has_function_privilege($1, $2, 'EXECUTE') AS ok`, role, fn)
			if err != nil {
				t.Fatal(err)
			}
			if row["ok"] != want {
				t.Errorf("%s may execute %s: %v, want %v", role, fn, row["ok"], want)
			}
		}
	}
}

func rtJoinArgs(conn, topic string, extra map[string]any) string {
	m := map[string]any{
		"conn_id": conn, "topic": topic, "private": false, "join_ref": "1", "gateway_id": "gw", "boot": "b", "url": "http://gw",
		"vsn": "2.0.0", "role": "anon", "user_id": nil, "email": nil, "claims": map[string]any{}, "token_exp": 0,
		"self": false, "ack": false, "presence_enabled": false, "presence_key": "", "can_read": true, "can_write": true,
		"can_persist": false, "can_presence_read": true, "can_presence_write": true, "host": "", "lease_ms": 60000,
		"max_channels": 0, "want_state": false, "bindings": []any{},
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestRealtimeJoinFunctionEdgeInputs(t *testing.T) {
	owner, req := rtSetup(t, rtConfig())
	ctx := context.Background()
	join := func(conn, topic string, extra map[string]any) string {
		t.Helper()
		tx := rtBegin(t, req, rtService)
		row, err := tx.QueryRow(ctx, `SELECT realtime._join($1::jsonb)::text AS r`, rtJoinArgs(conn, topic, extra))
		if err != nil {
			t.Fatalf("_join: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(row["r"])
	}
	// max_channels 0 is unlimited, null identity and empty claims store as NULL and {}.
	for i := range 5 {
		if got := join("c", fmt.Sprintf("room%d", i), nil); strings.Contains(got, `"limit"`) {
			t.Fatalf("max_channels=0 must not limit: %s", got)
		}
	}
	row, err := owner.QueryRow(ctx, `SELECT user_id IS NULL AND email IS NULL AND token_exp IS NULL AND claims = '{}' AS ok, (SELECT count(*) FROM realtime.subscriptions) AS n FROM realtime.subscriptions LIMIT 1`)
	if err != nil || row["ok"] != true || row["n"] != int64(5) {
		t.Fatalf("row %v err %v", row, err)
	}
	if got := join("c", "extra", map[string]any{"max_channels": 5}); got != `{"limit": true}` {
		t.Fatalf("sixth topic over a cap of 5: %s", got)
	}
	if got := join("c", "room0", map[string]any{"max_channels": 5, "join_ref": "2"}); !strings.Contains(got, `"old": {"private": false, "join_ref": "1"`) {
		t.Fatalf("rejoin of an existing topic is not capped and reports the old row: %s", got)
	}
	if n, _ := owner.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.bindings`); n["n"] != int64(0) {
		t.Fatalf("empty bindings stored rows: %v", n)
	}
	if n, _ := owner.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.binding_gen`); n["n"] != int64(0) {
		t.Fatalf("empty bindings must not bump gens: %v", n)
	}
}

func TestRealtimeJoinFunctionIdempotentAcrossReboots(t *testing.T) {
	owner, req := rtSetup(t, rtConfig())
	if err := app.NewMigrator(owner).Apply(context.Background(), rtConfig()); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	tx := rtBegin(t, req, rtService)
	if _, err := tx.QueryRow(context.Background(), `SELECT realtime._join($1::jsonb)::text AS r`, rtJoinArgs("c", "room", nil)); err != nil {
		t.Fatalf("_join after reapply: %v", err)
	}
}

func TestRealtimePresenceFunctionEdges(t *testing.T) {
	_, req := rtSetup(t, rtConfig())
	ctx := context.Background()
	tx := rtBegin(t, req, rtService)
	if _, err := tx.QueryRow(ctx, `SELECT realtime._join($1::jsonb)::text AS r`, rtJoinArgs("c", "room", nil)); err != nil {
		t.Fatal(err)
	}
	call := func(extra map[string]any) string {
		m := map[string]any{"conn_id": "c", "topic": "room", "join_ref": "1", "op": "track", "phx_ref": "r1", "meta": map[string]any{}, "want_state": false}
		maps.Copy(m, extra)
		b, _ := json.Marshal(m)
		row, err := tx.QueryRow(ctx, `SELECT realtime._presence($1::jsonb)::text AS r`, string(b))
		if err != nil {
			t.Fatalf("_presence: %v", err)
		}
		return fmt.Sprint(row["r"])
	}
	if got := call(map[string]any{"conn_id": "nobody"}); got != `{"matched": false}` {
		t.Fatalf("unknown conn: %s", got)
	}
	if got := call(map[string]any{"join_ref": "stale"}); got != `{"matched": false}` {
		t.Fatalf("stale join_ref: %s", got)
	}
	if got := call(map[string]any{"op": "untrack"}); !strings.Contains(got, `"calls": 1`) || !strings.Contains(got, `"old_ref": null`) {
		t.Fatalf("untrack without track: %s", got)
	}
	if got := call(nil); !strings.Contains(got, `"matched": true`) || !strings.Contains(got, `"calls": 2`) {
		t.Fatalf("track: %s", got)
	}
	for range 3 {
		call(nil)
	}
	if got := call(nil); !strings.Contains(got, `"calls": 6`) {
		t.Fatalf("sixth call must report calls 6: %s", got)
	}
	if n, _ := tx.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.presence`); n["n"] != int64(1) {
		t.Fatalf("presence rows: %v", n)
	}
}

func TestUpgradeAddsUpsertGateway(t *testing.T) {
	owner, req := rtSetup(t, rtConfig())
	ctx := context.Background()
	for _, q := range []string{
		`DROP FUNCTION realtime._upsert_gateway(text, text, text, bigint) CASCADE`,
		`CREATE OR REPLACE FUNCTION realtime._join(p jsonb) RETURNS jsonb LANGUAGE sql AS $$ SELECT '{}'::jsonb $$`,
	} {
		if _, err := owner.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := app.NewMigrator(owner).Harden(ctx, rtConfig()); err != nil {
		t.Fatalf("upgrade harden: %v", err)
	}
	tx := rtBegin(t, req, rtService)
	args := rtJoinArgs("c", "room", map[string]any{"gateway_id": "gw-up", "boot": "b1"})
	if _, err := tx.QueryRow(ctx, `SELECT realtime._join($1::jsonb)::text AS r`, args); err != nil {
		t.Fatalf("_join after upgrade: %v", err)
	}
	if _, err := tx.QueryRow(ctx, `SELECT realtime._upsert_gateway($1, $2, $3, $4::bigint)::text AS r`, "gw-lease", "b1", "http://x", int64(30000)); err != nil {
		t.Fatalf("_upsert_gateway after upgrade: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM realtime.gateways WHERE id IN ('gw-up', 'gw-lease')`)
	if err != nil || row["n"] != int64(2) {
		t.Fatalf("gateways %v err %v", row, err)
	}
	row, err = owner.QueryRow(ctx, `SELECT extract(epoch FROM lease_expires - now())::float8 AS left FROM realtime.gateways WHERE id = 'gw-lease'`)
	if left, _ := row["left"].(float64); err != nil || left < 20 || left > 31 {
		t.Fatalf("lease_expires left %v err %v, want about 30s", row["left"], err)
	}
}
