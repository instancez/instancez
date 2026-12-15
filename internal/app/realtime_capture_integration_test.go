//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
)

func capTables(realtime bool) map[string]domain.Table {
	var rt *domain.TableRealtime
	if realtime {
		rt = &domain.TableRealtime{}
	}
	return map[string]domain.Table{
		"items": {Realtime: rt, Fields: []domain.Field{
			{Name: "id", Type: "bigserial", PrimaryKey: true},
			{Name: "body", Type: "text"},
			{Name: "n", Type: "int"},
		}},
		"nopk": {Realtime: rt, Fields: []domain.Field{
			{Name: "grp", Type: "int"},
			{Name: "v", Type: "int"},
		}},
	}
}

func capSetup(t *testing.T) (domain.OwnerDB, domain.RequestDB) {
	t.Helper()
	cfg := rtConfig()
	cfg.Tables = capTables(true)
	return rtSetup(t, cfg)
}

func capSubscribe(t testing.TB, owner domain.OwnerDB, schema, table string) {
	t.Helper()
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role)
		VALUES ('c1','realtime:t',false,'1','g','b','2.0.0','anon') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("subscription: %v", err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name)
		VALUES ('c1','realtime:t',(SELECT count(*) FROM realtime.bindings),1,'*',$1,$2)`, schema, table); err != nil {
		t.Fatalf("binding: %v", err)
	}
}

func capTx(t *testing.T, owner domain.OwnerDB, capture bool) domain.Tx {
	t.Helper()
	tx, err := owner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if capture {
		capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	}
	return tx
}

func capExec(t *testing.T, tx domain.Tx, sql string) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func capInt(t *testing.T, tx domain.Tx, sql string) int64 {
	t.Helper()
	row, err := tx.QueryRow(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return row["n"].(int64)
}

type capChange struct {
	Seq        int64
	Kind       string
	Schema     string
	Table      string
	New, Old   map[string]any
	TotalCount int64
}

func capDrain(t *testing.T, tx domain.Tx) []capChange {
	t.Helper()
	rows, err := tx.Query(context.Background(), `SELECT seq, kind::text AS kind, schema_name, table_name, new::text AS new, old::text AS old, total::bigint AS total FROM realtime.drain() ORDER BY seq`)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	decode := func(v any) map[string]any {
		s, ok := v.(string)
		if !ok {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("decode %q: %v", s, err)
		}
		return m
	}
	var out []capChange
	for _, r := range rows {
		out = append(out, capChange{r["seq"].(int64), r["kind"].(string), r["schema_name"].(string), r["table_name"].(string),
			decode(r["new"]), decode(r["old"]), r["total"].(int64)})
	}
	return out
}

func kinds(cs []capChange) string {
	var b strings.Builder
	for _, c := range cs {
		b.WriteString(c.Kind)
	}
	return b.String()
}

func TestCaptureInsertUpdateDelete(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a'), (2, 'b')`)
	capExec(t, tx, `UPDATE items SET body = 'a2' WHERE id = 1`)
	capExec(t, tx, `DELETE FROM items WHERE id = 2`)

	got := capDrain(t, tx)
	if kinds(got) != "IIUD" {
		t.Fatalf("kinds = %q, want IIUD", kinds(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Errorf("seq not increasing: %d then %d", got[i-1].Seq, got[i].Seq)
		}
	}
	upd := got[2]
	if upd.New["body"] != "a2" || upd.Old["body"] != "a" || upd.Schema != "public" || upd.Table != "items" {
		t.Errorf("update pair wrong: %+v", upd)
	}
	if got[3].Old["id"] != float64(2) || got[3].New != nil {
		t.Errorf("delete should carry only old: %+v", got[3])
	}
	if got[0].TotalCount != 4 {
		t.Errorf("total = %d, want 4", got[0].TotalCount)
	}
}

func TestCaptureNoSubscribersWritesNothing(t *testing.T) {
	owner, _ := capSetup(t)
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `UPDATE items SET body = 'b'`)
	capExec(t, tx, `DELETE FROM items`)
	if n := capInt(t, tx, `SELECT count(*) AS n FROM (SELECT to_regclass('pg_temp.inz_rt_changes') AS r) x WHERE r IS NOT NULL`); n != 0 {
		t.Error("buffer must not exist without subscribers")
	}
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("drain = %+v, want none", got)
	}
}

func TestCaptureOnlyForSubscribedTable(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "nopk")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (1, 1)`)
	got := capDrain(t, tx)
	if len(got) != 1 || got[0].Table != "nopk" {
		t.Errorf("want only nopk change, got %+v", got)
	}
}

func TestCaptureOutsideServeIgnored(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, false)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `UPDATE items SET body = 'b'`)
	capExec(t, tx, `DELETE FROM items`)
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("drain = %+v, want none", got)
	}
	if n := capInt(t, tx, `SELECT count(*) AS n FROM pg_class WHERE relname = 'inz_rt_changes'`); n != 0 {
		t.Error("psql-style writes must leave no buffer behind")
	}
}

func TestCaptureUpsertOrder(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	if _, err := owner.Exec(context.Background(), `INSERT INTO items (id, body) VALUES (1, 'old')`); err != nil {
		t.Fatal(err)
	}
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (2, 'new'), (1, 'upd') ON CONFLICT (id) DO UPDATE SET body = excluded.body`)
	got := capDrain(t, tx)
	if kinds(got) != "UI" {
		t.Fatalf("kinds = %q, want UI (updates fire before the insert statement trigger)", kinds(got))
	}
	if got[0].Seq >= got[1].Seq {
		t.Errorf("update seq %d must be lower than insert seq %d", got[0].Seq, got[1].Seq)
	}
}

func TestCaptureCapLimit(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 10000)`)
	if n := capInt(t, tx, `SELECT count(*) AS n FROM pg_temp.inz_rt_changes`); n != 1001 {
		t.Errorf("buffer rows = %d, want 1001", n)
	}
	got := capDrain(t, tx)
	if len(got) != 1001 || got[0].TotalCount < 1001 {
		t.Errorf("drained %d rows, total %d; want 1001 rows and total >= 1001", len(got), got[0].TotalCount)
	}
}

func TestCaptureCustomCap(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `SET LOCAL realtime.max_changes = '5'`)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 50)`)
	capExec(t, tx, `UPDATE items SET n = 1`)
	got := capDrain(t, tx)
	if len(got) != 6 || got[0].TotalCount != 6 {
		t.Errorf("got %d rows total %d, want cap+1 = 6 buffered rows and total 6", len(got), got[0].TotalCount)
	}
}

func TestCaptureCapAcrossStatements(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `SET LOCAL realtime.max_changes = '10'`)
	for i := 0; i < 20; i++ {
		capExec(t, tx, `INSERT INTO items (body) VALUES ('x'), ('y'), ('z')`)
	}
	got := capDrain(t, tx)
	if len(got) != 11 {
		t.Errorf("buffer rows = %d, want cap+1 = 11", len(got))
	}
	if got[0].TotalCount != 11 {
		t.Errorf("total = %d, want 11: counting stops at cap+1", got[0].TotalCount)
	}
}

func TestRegressionBulkOverCapDoesNotCaptureAll(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 10000)`)
	capExec(t, tx, `UPDATE items SET n = 1`)
	capExec(t, tx, `DELETE FROM items`)
	if n := capInt(t, tx, `SELECT count(*) AS n FROM pg_temp.inz_rt_changes`); n > 1001 {
		t.Errorf("buffer holds %d rows after 30k changes, want <= 1001", n)
	}
}

func TestCaptureBufferClearedOnCommit(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	ctx := context.Background()
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	tx2 := capTx(t, owner, true)
	if got := capDrain(t, tx2); len(got) != 0 {
		t.Errorf("next tx drained stale rows: %+v", got)
	}
}

func TestCaptureSavepointRollbackEmitsNothing(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `SAVEPOINT s`)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'gone')`)
	capExec(t, tx, `ROLLBACK TO s`)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (2, 'kept')`)
	got := capDrain(t, tx)
	if len(got) != 1 || got[0].New["id"] != float64(2) || got[0].TotalCount != 1 {
		t.Errorf("want only the kept insert, got %+v", got)
	}
}

func TestCaptureRunsAsServeRole(t *testing.T) {
	owner, req := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := rtBegin(t, req, rtService)
	capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `UPDATE items SET body = 'b' WHERE id = 1`)
	if got := capDrain(t, tx); kinds(got) != "IU" {
		t.Errorf("kinds = %q, want IU", kinds(got))
	}
}

func TestRegressionUpdatePKChangeOldRecord(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `UPDATE items SET id = 100 WHERE id = 1`)
	got := capDrain(t, tx)
	u := got[len(got)-1]
	if u.Kind != "U" || u.Old["id"] != float64(1) || u.New["id"] != float64(100) {
		t.Errorf("pk change pair wrong: %+v", u)
	}
}

func TestRegressionUpdateNoPKOldNewExact(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "nopk")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (1, 1), (1, 2), (1, 3), (1, 3)`)
	capExec(t, tx, `UPDATE nopk SET v = v * 10`)
	n := 0
	for _, c := range capDrain(t, tx) {
		if c.Kind != "U" {
			continue
		}
		n++
		if c.New["v"].(float64) != c.Old["v"].(float64)*10 || c.New["grp"] != c.Old["grp"] {
			t.Errorf("mispaired update: old %v new %v", c.Old, c.New)
		}
	}
	if n != 4 {
		t.Errorf("updates = %d, want 4 (duplicates included)", n)
	}
}

func TestRegressionBulkUpdateShuffledOrderPairs(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, false)
	capExec(t, tx, `INSERT INTO items (id, body, n) SELECT i, 'x', i FROM generate_series(1, 500) i`)
	capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	capExec(t, tx, `UPDATE items i SET n = s.nn FROM (SELECT id, id * 3 + 1000 AS nn FROM items ORDER BY random()) s WHERE i.id = s.id`)
	got := capDrain(t, tx)
	if len(got) != 500 {
		t.Fatalf("captured %d, want 500", len(got))
	}
	for _, c := range got {
		id := c.New["id"].(float64)
		if c.Old["id"] != c.New["id"] || c.Old["n"] != id || c.New["n"] != id*3+1000 {
			t.Fatalf("mispaired: old %v new %v", c.Old, c.New)
		}
	}
}

func bindingScans(t *testing.T, tx domain.Tx) int64 {
	t.Helper()
	return capInt(t, tx, `SELECT coalesce(seq_scan, 0) + coalesce(idx_scan, 0) AS n FROM pg_stat_xact_user_tables WHERE relid = 'realtime.bindings'::regclass`)
}

func TestRegressionUpdateCaptureCachedProbe(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, false)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 10000)`)
	capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	before := bindingScans(t, tx)
	capExec(t, tx, `UPDATE items SET n = 1`)
	if probes := bindingScans(t, tx) - before; probes != 1 {
		t.Errorf("bindings probed %d times for 10k rows, want 1", probes)
	}
}

func TestRegressionWhenClauseSkipsOutsideServe(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, false)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 1000)`)
	if n := capInt(t, tx, `SELECT count(*) AS n FROM pg_trigger WHERE tgrelid = 'items'::regclass AND tgname IN ('inz_rt_ins','inz_rt_upd_pre','inz_rt_upd','inz_rt_del') AND tgqual IS NULL`); n != 0 {
		t.Fatalf("%d capture triggers have no WHEN clause", n)
	}
	before := bindingScans(t, tx)
	capExec(t, tx, `UPDATE items SET n = 1`)
	capExec(t, tx, `DELETE FROM items`)
	if after := bindingScans(t, tx); after != before {
		t.Errorf("trigger functions ran outside serve: bindings scans %d -> %d", before, after)
	}
}

func TestRegressionCaptureSearchPathHijack(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `CREATE SCHEMA evil`)
	capExec(t, tx, `CREATE FUNCTION evil.to_jsonb(anyelement) RETURNS jsonb LANGUAGE sql AS $$ SELECT '{"hijacked":true}'::jsonb $$`)
	capExec(t, tx, `CREATE FUNCTION evil.current_setting(text, boolean) RETURNS text LANGUAGE sql AS $$ SELECT 'n'::text $$`)
	capExec(t, tx, `SET LOCAL search_path = evil, pg_catalog, public`)
	capExec(t, tx, `INSERT INTO public.items (id, body) VALUES (1, 'a')`)
	capExec(t, tx, `UPDATE public.items SET body = 'b'`)
	got := capDrain(t, tx)
	if kinds(got) != "IU" {
		t.Fatalf("kinds = %q, want IU", kinds(got))
	}
	for _, c := range got {
		if c.New["hijacked"] != nil || c.New["id"] != float64(1) {
			t.Errorf("hijacked row: %+v", c)
		}
	}
}

func TestRegressionCaptureRejectsForeignBuffer(t *testing.T) {
	owner, req := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := rtBegin(t, req, rtService)
	capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	capExec(t, tx, `CREATE TEMP TABLE inz_rt_changes (seq bigint, kind "char", schema_name text, table_name text, new jsonb, old jsonb)`)
	if _, err := tx.Exec(context.Background(), `INSERT INTO items (id, body) VALUES (1, 'a')`); err == nil {
		t.Error("capture must refuse a buffer table it did not create")
	}
}

func TestDrainGensIncludesWildcard(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `INSERT INTO realtime.binding_gen (schema_name, table_name, gen) VALUES
		('public','items',5), ('*','*',2), ('public','*',3), ('other','zzz',9), ('public','nopk',7), ('other','*',4), ('*','items',6), ('*','nopk',8)`); err != nil {
		t.Fatal(err)
	}
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body) VALUES (1, 'a')`)
	rows, err := tx.Query(ctx, `SELECT schema_name, table_name, gen FROM realtime.drain_gens()`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[fmt.Sprintf("%s.%s=%d", r["schema_name"], r["table_name"], r["gen"])] = true
	}
	for _, want := range []string{"public.items=5", "*.*=2", "public.*=3", "*.items=6"} {
		if !got[want] {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if len(got) != 4 {
		t.Errorf("unexpected extra gens: %v", got)
	}
}

func TestDrainGensEmptyWithoutCapture(t *testing.T) {
	owner, _ := capSetup(t)
	tx := capTx(t, owner, true)
	rows, err := tx.Query(context.Background(), `SELECT * FROM realtime.drain_gens()`)
	if err != nil || len(rows) != 0 {
		t.Errorf("rows=%v err=%v, want none", rows, err)
	}
}

func TestEmptyStatementCapturesNothing(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' WHERE false`)
	capExec(t, tx, `DELETE FROM items WHERE false`)
	capExec(t, tx, `UPDATE items SET n = 1`)
	if n := capInt(t, tx, `SELECT (current_setting('realtime.captured', true) IS DISTINCT FROM 'on')::int::bigint AS n`); n != 1 {
		t.Error("zero-row statements must leave captured off")
	}
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("drain = %+v, want none", got)
	}
}

func TestTruncateEmitsNothing(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, false)
	capExec(t, tx, `INSERT INTO items (body) VALUES ('a')`)
	capExec(t, tx, `SET LOCAL realtime.capture = 'on'`)
	capExec(t, tx, `TRUNCATE items`)
	if got := capDrain(t, tx); len(got) != 0 {
		t.Errorf("truncate emitted %+v", got)
	}
}

func TestCaptureValueEdgeCases(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO items (id, body, n) VALUES (1, NULL, NULL), (2, '', 0), (3, 'héllo 🚀 "q"', -1)`)
	got := capDrain(t, tx)
	if len(got) != 3 {
		t.Fatalf("got %d", len(got))
	}
	if v, ok := got[0].New["body"]; !ok || v != nil {
		t.Errorf("NULL must be present as null: %v", got[0].New)
	}
	if got[1].New["body"] != "" || got[2].New["body"] != `héllo 🚀 "q"` {
		t.Errorf("text values mangled: %v %v", got[1].New, got[2].New)
	}
}

func triggerCount(t *testing.T, owner domain.OwnerDB, table string) int64 {
	t.Helper()
	row, err := owner.QueryRow(context.Background(),
		`SELECT count(*) AS n FROM pg_trigger WHERE tgrelid = $1::regclass AND tgname LIKE 'inz_rt_%' AND NOT tgisinternal`, table)
	if err != nil {
		t.Fatal(err)
	}
	return row["n"].(int64)
}

func TestRealtimeToggleAppliesOnDB(t *testing.T) {
	owner, _ := capSetup(t)
	m := app.NewMigrator(owner)
	cfg := rtConfig()
	for i, on := range []bool{false, true, true, false} {
		cfg.Tables = capTables(on)
		if err := m.Apply(context.Background(), cfg); err != nil {
			t.Fatalf("apply %d: %v", i, err)
		}
		want := int64(0)
		if on {
			want = 4
		}
		if got := triggerCount(t, owner, "items"); got != want {
			t.Errorf("step %d: items triggers = %d, want %d", i, got, want)
		}
	}
}

func TestRealtimeRenameKeepsCapture(t *testing.T) {
	owner, _ := capSetup(t)
	cfg := rtConfig()
	cfg.Tables = capTables(true)
	renamed := cfg.Tables["items"]
	renamed.RenamedFrom = "items"
	cfg.Tables = map[string]domain.Table{"things": renamed, "nopk": cfg.Tables["nopk"]}
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatalf("apply rename: %v", err)
	}
	if got := triggerCount(t, owner, "things"); got != 4 {
		t.Fatalf("things triggers = %d, want 4", got)
	}
	capSubscribe(t, owner, "public", "things")
	tx := capTx(t, owner, true)
	capExec(t, tx, `INSERT INTO things (id, body) VALUES (1, 'a')`)
	got := capDrain(t, tx)
	if len(got) != 1 || got[0].Table != "things" {
		t.Errorf("want capture under new name, got %+v", got)
	}
}

func TestDropRealtimeTableNotBlocked(t *testing.T) {
	owner, _ := capSetup(t)
	if _, err := owner.Exec(context.Background(), `DROP TABLE items`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := owner.Exec(context.Background(), `SELECT 1 FROM realtime.drain()`); err != nil {
		t.Errorf("shared functions must survive: %v", err)
	}
}

func TestCaptureProvisioningIdempotent(t *testing.T) {
	owner, _ := capSetup(t)
	m := app.NewMigrator(owner)
	cfg := rtConfig()
	cfg.Tables = capTables(true)
	for i := 0; i < 2; i++ {
		if err := m.Apply(context.Background(), cfg); err != nil {
			t.Fatalf("reapply %d: %v", i, err)
		}
		if err := m.Harden(context.Background(), cfg); err != nil {
			t.Fatalf("harden %d: %v", i, err)
		}
	}
	if got := triggerCount(t, owner, "items"); got != 4 {
		t.Errorf("triggers = %d, want 4", got)
	}
}

func capOverflowItems(t *testing.T, tx domain.Tx) {
	t.Helper()
	capExec(t, tx, `SET LOCAL realtime.max_changes = '5'`)
	capExec(t, tx, `INSERT INTO items (body) SELECT 'x' FROM generate_series(1, 50)`)
}

func markers(cs []capChange) map[string]int {
	m := map[string]int{}
	for _, c := range cs {
		if c.Kind == "X" {
			m[c.Table]++
		}
	}
	return m
}

func TestRegressionOverflowMarksOtherSubscribedTables(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	capSubscribe(t, owner, "public", "nopk")
	if _, err := owner.Exec(context.Background(), `INSERT INTO nopk (grp, v) VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO realtime.binding_gen (schema_name, table_name, gen) VALUES ('public','nopk',3)`); err != nil {
		t.Fatal(err)
	}
	tx := capTx(t, owner, true)
	capOverflowItems(t, tx)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (2, 2)`)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (3, 3)`)
	capExec(t, tx, `UPDATE nopk SET v = v + 1`)
	capExec(t, tx, `DELETE FROM nopk`)
	capExec(t, tx, `UPDATE items SET n = 1`)
	got := capDrain(t, tx)
	m := markers(got)
	if m["nopk"] != 1 || m["items"] != 0 || len(m) != 1 {
		t.Errorf("markers = %v, want exactly one for nopk", m)
	}
	for _, c := range got {
		if c.Kind == "X" && (c.New != nil || c.Old != nil || c.Schema != "public") {
			t.Errorf("marker must carry no data: %+v", c)
		}
	}
	rows, err := tx.Query(context.Background(), `SELECT table_name FROM realtime.drain_gens() WHERE gen = 3`)
	if err != nil || len(rows) != 1 || rows[0]["table_name"] != "nopk" {
		t.Errorf("drain_gens must include the marked table: %v %v", rows, err)
	}
}

func TestRegressionOverflowMarkerFromUpdatePath(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	capSubscribe(t, owner, "public", "nopk")
	if _, err := owner.Exec(context.Background(), `INSERT INTO nopk (grp, v) SELECT 1, i FROM generate_series(1, 20) i`); err != nil {
		t.Fatal(err)
	}
	tx := capTx(t, owner, true)
	capOverflowItems(t, tx)
	capExec(t, tx, `UPDATE nopk SET v = v + 1`)
	if m := markers(capDrain(t, tx)); m["nopk"] != 1 {
		t.Errorf("markers = %v, want one for nopk from a row-level update", m)
	}
}

func TestOverflowSkipsUnsubscribedTables(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	tx := capTx(t, owner, true)
	capOverflowItems(t, tx)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (1, 1)`)
	capExec(t, tx, `UPDATE nopk SET v = 2`)
	if m := markers(capDrain(t, tx)); len(m) != 0 {
		t.Errorf("unsubscribed table got markers: %v", m)
	}
}

func TestOverflowMarkerRollsBackWithSavepoint(t *testing.T) {
	owner, _ := capSetup(t)
	capSubscribe(t, owner, "public", "items")
	capSubscribe(t, owner, "public", "nopk")
	tx := capTx(t, owner, true)
	capOverflowItems(t, tx)
	capExec(t, tx, `SAVEPOINT s`)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (1, 1)`)
	capExec(t, tx, `ROLLBACK TO s`)
	capExec(t, tx, `INSERT INTO nopk (grp, v) VALUES (2, 2)`)
	if m := markers(capDrain(t, tx)); m["nopk"] != 1 {
		t.Errorf("markers = %v, want one for nopk after savepoint rollback", m)
	}
}

func TestCaptureCacheKeyMatchesTriggerArg(t *testing.T) {
	owner, _ := capSetup(t)
	tx := capTx(t, owner, true)
	row, err := tx.QueryRow(context.Background(), `SELECT split_part(encode(tgargs, 'escape'), '\000', 1) AS k FROM pg_trigger WHERE tgrelid = 'items'::regclass AND tgname = 'inz_rt_upd'`)
	if err != nil {
		t.Fatal(err)
	}
	key := row["k"].(string)
	capExec(t, tx, `INSERT INTO items (body) VALUES ('a')`)
	capExec(t, tx, `UPDATE items SET n = 1`)
	if v := capStr(t, tx, `SELECT current_setting('`+key+`', true) AS n`); v != "n" {
		t.Errorf("trigger arg key %q not the key _subscribed caches under (got %q)", key, v)
	}
}

func capStr(t *testing.T, tx domain.Tx, sql string) string {
	t.Helper()
	row, err := tx.QueryRow(context.Background(), sql)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := row["n"].(string)
	return s
}
