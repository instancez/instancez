//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

const (
	userA = testUA
	userB = testUB
)

func ownRows() []domain.RLSPolicy {
	return []domain.RLSPolicy{{Operations: []string{"select"}, Using: "user_id = auth.uid()"}}
}

func dFields(extra ...domain.Field) []domain.Field {
	return append([]domain.Field{
		{Name: "id", Type: "bigint", PrimaryKey: true}, {Name: "user_id", Type: "uuid"},
		{Name: "body", Type: "text"}, {Name: "room", Type: "int"},
	}, extra...)
}

func dConfig(maxChanges int) *domain.Config {
	rt := &domain.TableRealtime{}
	limits := domain.RealtimeLimits{}
	if maxChanges > 0 {
		limits.MaxChangesPerTx = &maxChanges
	}
	return &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{Limits: limits}, Tables: map[string]domain.Table{
		"msgs":    {Realtime: rt, RLS: ownRows(), Fields: dFields(domain.Field{Name: "done", Type: "boolean"})},
		"oldfull": {Realtime: &domain.TableRealtime{Old: "full"}, RLS: ownRows(), Fields: dFields()},
		"plain":   {Realtime: rt, Fields: dFields(domain.Field{Name: "n", Type: "bigint"})},
		"nopk":    {Realtime: rt, Fields: []domain.Field{{Name: "body", Type: "text"}}},
		"parents": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigint", PrimaryKey: true}}},
		"kids": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigint", PrimaryKey: true},
			{Name: "parent_id", Type: "bigint", ForeignKey: &domain.ForeignKey{References: "parents.id", OnDelete: "cascade"}}}},
	}}
}

type dEnv struct {
	*itEnv
	cfg atomic.Pointer[domain.Config]
}

func dSetup(t testing.TB, cfg *domain.Config) *dEnv {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", testPK)
	t.Setenv("INSTANCEZ_SECRET_KEY", testSK)
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	km, err := app.NewInMemoryJWTKeyManager("k1", testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	d := &dEnv{itEnv: &itEnv{t: t, owner: owner, req: realtimePool(t, req, 4), km: km, sender: &fakeSender{}}}
	d.cfg.Store(cfg)
	return d
}

func (d *dEnv) eng(gw string, db domain.RequestDB) *Engine {
	return New(Deps{
		DB: db, Keys: d.km, Config: d.cfg.Load,
		Local: realtime.GatewayRef{ID: gw}, LocalSender: d.sender, Remote: d.sender,
	})
}

func (d *dEnv) join(eng *Engine, conn, token, apikey string, bs ...bnd) {
	d.t.Helper()
	cfg := map[string]any{"postgres_changes": bs}
	payload := map[string]any{"config": cfg}
	if token != "" {
		payload["access_token"] = token
	}
	res := mustEvent(d.t, eng, "gw1", conn, "phx_join", "realtime:"+conn, "1", payload, apikey)
	if status, resp := replyOf(d.t, res); status != "ok" {
		d.t.Fatalf("join %s: %s %v", conn, status, resp)
	}
	for _, m := range res.Messages {
		if m.Event == "system" {
			var p map[string]any
			_ = json.Unmarshal(m.Data, &p)
			if p["extension"] == "postgres_changes" && p["status"] != "ok" {
				d.t.Fatalf("binding rejected: %v", p)
			}
		}
	}
}

func (d *dEnv) write(sqls ...string) ([]domain.Captured, []domain.Gen) {
	d.t.Helper()
	ctx := context.Background()
	tx, err := d.owner.Begin(ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL realtime.capture = 'on'`); err != nil {
		d.t.Fatal(err)
	}
	for _, s := range sqls {
		if _, err := tx.Exec(ctx, s); err != nil {
			_ = tx.Rollback(ctx)
			d.t.Fatalf("%s: %v", s, err)
		}
	}
	rows, gens, err := tx.(domain.CaptureDrainer).DrainCommit(ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	return rows, gens
}

func (d *dEnv) dispatch(eng *Engine, sqls ...string) {
	d.t.Helper()
	rows, gens := d.write(sqls...)
	eng.Dispatch(WithHost(context.Background(), "h"), rows, gens)
}

type evt struct {
	event string
	data  map[string]any
	to    []realtime.Recipient
	raw   string
}

func (d *dEnv) events() []evt {
	d.sender.mu.Lock()
	defer d.sender.mu.Unlock()
	var out []evt
	for _, bs := range d.sender.batches {
		for _, b := range bs {
			for _, m := range b.Messages {
				var data map[string]any
				_ = json.Unmarshal(m.Data, &data)
				out = append(out, evt{m.Event, data, m.To, string(m.Data)})
			}
		}
	}
	return out
}

func (d *dEnv) reset() {
	d.sender.mu.Lock()
	d.sender.batches = nil
	d.sender.mu.Unlock()
}

func (d *dEnv) conns() string {
	var cs []string
	for _, e := range d.events() {
		for _, r := range e.to {
			cs = append(cs, r.Conn)
		}
	}
	slices.Sort(cs)
	return strings.Join(cs, ",")
}

func (d *dEnv) tokenFor(sub string) string { return d.user(sub, nil) }

type countingDB struct {
	domain.Database
	begins, stmts, batches, bindingQueries atomic.Int64
}

func (c *countingDB) Begin(ctx context.Context) (domain.Tx, error) {
	tx, err := c.Database.Begin(ctx)
	if err != nil {
		return nil, err
	}
	c.begins.Add(1)
	return &countingTx{Tx: tx, db: c}, nil
}

type countingTx struct {
	domain.Tx
	db *countingDB
}

func (t *countingTx) Query(ctx context.Context, q string, a ...any) ([]map[string]any, error) {
	t.db.stmts.Add(1)
	if q == sqlDispatchBindings {
		t.db.bindingQueries.Add(1)
	}
	return t.Tx.Query(ctx, q, a...)
}

func (t *countingTx) QuerySessions(ctx context.Context, s []domain.SessionStmt, to time.Duration) ([][]map[string]any, error) {
	t.db.stmts.Add(1)
	t.db.batches.Add(1)
	return t.Tx.(domain.SessionBatcher).QuerySessions(ctx, s, to)
}

func (d *dEnv) countingEngine(gw string) (*Engine, *countingDB) {
	c := &countingDB{Database: d.req.Database}
	return d.eng(gw, domain.RequestDB{Database: c}), c
}

func tbl(table string, extra bnd) bnd {
	b := bnd{"event": "*", "schema": "public", "table": table}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func ins1(table string, id int, user string) string {
	return fmt.Sprintf(`INSERT INTO %s (id, user_id, body, room) VALUES (%d, '%s', 'b', 1)`, table, id, user)
}

func TestRLSBatchAllowDeny(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	d.join(eng, "ca", d.tokenFor(userA), testPK, tbl("msgs", nil))
	d.join(eng, "cb", d.tokenFor(userB), testPK, tbl("msgs", nil))
	d.join(eng, "canon", "", testPK, tbl("msgs", nil))
	d.dispatch(eng, ins1("msgs", 1, userA))
	if got := d.conns(); got != "ca" {
		t.Fatalf("only the owner may see the row, got %q", got)
	}
	if db.batches.Load() != 1 {
		t.Fatalf("batches = %d", db.batches.Load())
	}
	ev := d.events()[0]
	if ev.data["type"] != "INSERT" || ev.data["record"].(map[string]any)["body"] != "b" {
		t.Fatalf("event %+v", ev.data)
	}
}

func TestRLSAllowDenyTransition(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "ca", d.tokenFor(userA), testPK, tbl("msgs", nil))
	d.join(eng, "cb", d.tokenFor(userB), testPK, tbl("msgs", nil))
	d.dispatch(eng, ins1("msgs", 1, userA))
	d.reset()
	d.dispatch(eng, fmt.Sprintf(`UPDATE msgs SET user_id = '%s' WHERE id = 1`, userB))
	if got := d.conns(); got != "cb" {
		t.Fatalf("after the row moved, only the new owner sees it: %q", got)
	}
	d.reset()
	d.dispatch(eng, `UPDATE msgs SET body = 'x' WHERE id = 1`)
	if got := d.conns(); got != "cb" {
		t.Fatalf("got %q", got)
	}
}

func TestRLSServiceRoleSkip(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	d.join(eng, "svc", "", testSK, tbl("msgs", nil))
	d.dispatch(eng, ins1("msgs", 1, userA))
	if d.conns() != "svc" || db.batches.Load() != 0 {
		t.Fatalf("service role bypasses rls: conns=%q batches=%d", d.conns(), db.batches.Load())
	}
}

func TestRLSNoRLSTableSkip(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	d.join(eng, "canon", "", testPK, tbl("plain", nil))
	d.dispatch(eng, ins1("plain", 1, userA))
	if d.conns() != "canon" || db.batches.Load() != 0 {
		t.Fatalf("conns=%q batches=%d", d.conns(), db.batches.Load())
	}
}

func TestDeleteFilterNonPKOldPKNoMatch(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", bnd{"filter": "room=eq.1"}))
	d.dispatch(eng, ins1("plain", 1, userA))
	d.reset()
	d.dispatch(eng, `DELETE FROM plain WHERE id = 1`)
	if d.conns() != "" {
		t.Fatalf("non pk filter with old: pk must not match, got %q", d.conns())
	}
}

func TestRegressionRLSDeleteNonPKFilterNeverMatches(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "probe", d.tokenFor(userB), testPK, tbl("oldfull", bnd{"filter": "room=eq.1"}))
	d.join(eng, "svc", "", testSK, tbl("oldfull", bnd{"filter": "room=eq.1"}))
	d.join(eng, "pk", "", testSK, tbl("oldfull", bnd{"filter": "id=eq.1"}))
	d.dispatch(eng, ins1("oldfull", 1, userA))
	d.reset()
	d.dispatch(eng, `DELETE FROM oldfull WHERE id = 1`)
	if d.conns() != "pk" {
		t.Fatalf("non-pk filters must not reveal a deleted rls row, got %q", d.conns())
	}
	old := d.events()[0].data["old_record"].(map[string]any)
	if len(old) != 1 || old["id"] != float64(1) {
		t.Fatalf("old_record = %v", old)
	}
}

func TestDeleteFilterPKMatches(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", bnd{"filter": "id=eq.1"}))
	d.join(eng, "c2", "", testPK, tbl("plain", bnd{"filter": "id=eq.2"}))
	d.dispatch(eng, ins1("plain", 1, userA))
	d.reset()
	d.dispatch(eng, `DELETE FROM plain WHERE id = 1`)
	if d.conns() != "c1" {
		t.Fatalf("got %q", d.conns())
	}
}

func TestBindingCacheGenHit(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(eng, ins1("plain", 1, userA))
	d.dispatch(eng, ins1("plain", 2, userA))
	d.dispatch(eng, ins1("plain", 3, userA))
	if db.bindingQueries.Load() != 1 {
		t.Fatalf("binding queries = %d, want 1", db.bindingQueries.Load())
	}
	d.join(eng, "c2", "", testPK, tbl("plain", nil))
	d.reset()
	d.dispatch(eng, ins1("plain", 4, userA))
	if db.bindingQueries.Load() != 2 || d.conns() != "c1,c2" {
		t.Fatalf("new binding must bump the gen: queries=%d conns=%q", db.bindingQueries.Load(), d.conns())
	}
}

func TestBindingCacheWildcardGen(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(eng, ins1("plain", 1, userA))
	d.join(eng, "c2", "", testPK, bnd{"event": "*", "schema": "*"})
	d.reset()
	d.dispatch(eng, ins1("plain", 2, userA))
	if d.conns() != "c1,c2" || db.bindingQueries.Load() != 2 {
		t.Fatalf("wildcard join must invalidate: conns=%q queries=%d", d.conns(), db.bindingQueries.Load())
	}
}

func TestBindingCacheTwoReplicas(t *testing.T) {
	d := dSetup(t, dConfig(0))
	a, b := d.eng("gw1", d.req), d.eng("gw1", d.req)
	d.join(a, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(b, ins1("plain", 1, userA))
	if d.conns() != "c1" {
		t.Fatalf("replica b must see a's binding: %q", d.conns())
	}
	d.join(a, "c2", "", testPK, tbl("plain", nil))
	d.reset()
	d.dispatch(b, ins1("plain", 2, userA))
	if d.conns() != "c1,c2" {
		t.Fatalf("replica b must reload on gen bump: %q", d.conns())
	}
	mustEvent(t, a, "gw1", "c1", "phx_leave", "realtime:c1", "1", map[string]any{}, testPK)
	d.reset()
	d.dispatch(b, ins1("plain", 3, userA))
	if d.conns() != "c2" {
		t.Fatalf("leave must bump the gen: %q", d.conns())
	}
}

func TestDispatchRoundTripCount(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng, db := d.countingEngine("gw1")
	users := make([]string, 10)
	for i := range users {
		users[i] = fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
	}
	for i := range 100 {
		d.join(eng, fmt.Sprintf("c%d", i), d.tokenFor(users[i%10]), testPK, tbl("msgs", nil))
	}
	rows, gens := d.write(ins1("msgs", 1, users[0]))
	db.begins.Store(0)
	db.stmts.Store(0)
	eng.Dispatch(context.Background(), rows, gens)
	if s := db.stmts.Load(); s > 3 {
		t.Fatalf("statements = %d, want <= 3", s)
	}
	if b := db.begins.Load(); b != 1 {
		t.Fatalf("begins = %d, want 1 shared tx", b)
	}
	if n := len(strings.Split(d.conns(), ",")); n != 10 {
		t.Fatalf("recipients = %d, want the owner's 10 channels", n)
	}
}

func TestConcurrentWritersAllDelivered(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, gens := d.write(ins1("plain", i+1, userA))
			eng.Dispatch(context.Background(), rows, gens)
		}()
	}
	wg.Wait()
	ids := map[float64]bool{}
	for _, e := range d.events() {
		ids[e.data["record"].(map[string]any)["id"].(float64)] = true
	}
	if len(ids) != 20 {
		t.Fatalf("delivered %d of 20", len(ids))
	}
}

func TestToggleRealtimeOffDropsTriggers(t *testing.T) {
	cfg := dConfig(0)
	d := dSetup(t, cfg)
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	off := dConfig(0)
	p := off.Tables["plain"]
	p.Realtime = nil
	off.Tables["plain"] = p
	if err := app.NewMigrator(d.owner).Apply(context.Background(), off); err != nil {
		t.Fatal(err)
	}
	d.cfg.Store(off)
	rows, _ := d.write(ins1("plain", 1, userA))
	if len(rows) != 0 {
		t.Fatalf("triggers must be gone, captured %d", len(rows))
	}
	d.dispatch(eng, ins1("plain", 2, userA))
	if len(d.events()) != 0 {
		t.Fatal("subscribers silently get nothing")
	}
}

func TestTableDroppedWhileSubscribed(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	rows, gens := d.write(ins1("plain", 1, userA))
	gone := dConfig(0)
	delete(gone.Tables, "plain")
	d.cfg.Store(gone)
	eng.Dispatch(context.Background(), rows, gens)
	if len(d.events()) != 0 {
		t.Fatal("a table missing from the config must not dispatch")
	}
}

func TestColumnDroppedFilterNoMatch(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", d.tokenFor(userA), testPK, tbl("msgs", bnd{"filter": "done=eq.true"}))
	d.join(eng, "c2", d.tokenFor(userA), testPK, tbl("msgs", nil))
	narrowed := dConfig(0)
	m := narrowed.Tables["msgs"]
	m.Fields = dFields()
	narrowed.Tables["msgs"] = m
	d.cfg.Store(narrowed)
	d.dispatch(eng, `INSERT INTO msgs (id, user_id, body, room, done) VALUES (1, '`+userA+`', 'b', 1, true)`)
	if d.conns() != "c2" {
		t.Fatalf("filter on a dropped column must not match: %q", d.conns())
	}
}

func TestDispatchInt8PrecisionAndTypes(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(eng, `INSERT INTO plain (id, user_id, body, room, n) VALUES (9007199254740993, NULL, 'x', 1, 9223372036854775807)`)
	evs := d.events()
	if len(evs) != 1 || !strings.Contains(evs[0].raw, `"id":9007199254740993`) || !strings.Contains(evs[0].raw, `"n":9223372036854775807`) {
		t.Fatalf("int8 must stay an exact json number: %v", evs)
	}
	if !strings.Contains(evs[0].raw, `{"name":"n","type":"int8"}`) || !strings.Contains(evs[0].raw, `"user_id":null`) {
		t.Fatalf("columns/null: %s", evs[0].raw)
	}
}

func TestDispatchCascadeDelete(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, bnd{"event": "DELETE", "schema": "public"})
	d.dispatch(eng, `INSERT INTO parents (id) VALUES (1)`, `INSERT INTO kids (id, parent_id) VALUES (1, 1), (2, 1)`)
	d.reset()
	d.dispatch(eng, `DELETE FROM parents WHERE id = 1`)
	tables := map[string]int{}
	for _, e := range d.events() {
		tables[e.data["table"].(string)]++
	}
	if tables["parents"] != 1 || tables["kids"] != 2 {
		t.Fatalf("tables = %v", tables)
	}
}

func TestDispatchSavepointRollbackEmitsNothing(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(eng, `SAVEPOINT s`, ins1("plain", 1, userA), `ROLLBACK TO s`, ins1("plain", 2, userA))
	evs := d.events()
	if len(evs) != 1 || evs[0].data["record"].(map[string]any)["id"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
}

func TestDispatchOverCapSendsOneSystemError(t *testing.T) {
	d := dSetup(t, dConfig(5))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	var sqls []string
	for i := range 10 {
		sqls = append(sqls, ins1("plain", i+1, userA))
	}
	d.dispatch(eng, sqls...)
	evs := d.events()
	if len(evs) != 1 || evs[0].event != "system" || !strings.Contains(evs[0].raw, "TooManyChanges: 10 changes in one transaction exceed max_changes_per_tx (5); refetch") {
		t.Fatalf("events = %v", evs)
	}
}

func TestRegressionDeleteNotLeakedOnRLSTable(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "other", d.tokenFor(userB), testPK, tbl("oldfull", nil))
	d.dispatch(eng, `INSERT INTO oldfull (id, user_id, body, room) VALUES (1, '`+userA+`', 'topsecret', 1)`)
	d.reset()
	d.dispatch(eng, `DELETE FROM oldfull WHERE id = 1`)
	evs := d.events()
	if len(evs) != 1 || strings.Contains(evs[0].raw, "topsecret") || strings.Contains(evs[0].raw, userA) {
		t.Fatalf("delete on an rls table may only carry the pk: %v", evs)
	}
}

func TestRegressionNoPKNoRecordLeak(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("nopk", nil))
	d.dispatch(eng, `INSERT INTO nopk (body) VALUES ('topsecret')`)
	evs := d.events()
	if len(evs) != 1 || strings.Contains(evs[0].raw, "topsecret") || !strings.Contains(evs[0].raw, "no primary key") {
		t.Fatalf("events = %v", evs)
	}
}

func TestRegressionExpiredTokenNoEvents(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", d.user(userA, jwt.MapClaims{"exp": time.Now().Add(time.Hour).Unix()}), testPK, tbl("plain", nil))
	if _, err := d.owner.Exec(context.Background(), `UPDATE realtime.subscriptions SET token_exp = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	d.dispatch(eng, ins1("plain", 1, userA))
	if len(d.events()) != 0 {
		t.Fatal("expired tokens receive nothing")
	}
}

func TestRegressionBindingCacheDoesNotOutliveToken(t *testing.T) {
	d := dSetup(t, dConfig(0))
	eng := d.eng("gw1", d.req)
	d.join(eng, "c1", "", testPK, tbl("plain", nil))
	d.dispatch(eng, ins1("plain", 1, userA))
	eng.disp.mu.Lock()
	for _, en := range eng.disp.bindings {
		for _, s := range en.subs {
			s.exp = time.Now().Add(-time.Second)
		}
	}
	eng.disp.mu.Unlock()
	d.reset()
	d.dispatch(eng, ins1("plain", 2, userA))
	if len(d.events()) != 0 {
		t.Fatal("cached rows must be re-checked against token_exp")
	}
}

func TestQuerySessionsGuards(t *testing.T) {
	d := dSetup(t, dConfig(0))
	ctx := context.Background()
	stmt := domain.SessionStmt{Session: domain.Session{Role: "anon"}, SQL: `SELECT 1 AS n`}
	otx, err := d.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otx.Rollback(ctx) }()
	if _, err := otx.(domain.SessionBatcher).QuerySessions(ctx, []domain.SessionStmt{stmt}, time.Second); err == nil {
		t.Fatal("owner pool has no roles and must refuse")
	}
	rtx, err := d.req.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback(ctx) }()
	b := rtx.(domain.SessionBatcher)
	if res, err := b.QuerySessions(ctx, nil, time.Second); err != nil || res != nil {
		t.Fatalf("empty batch: %v %v", res, err)
	}
	res, err := b.QuerySessions(ctx, []domain.SessionStmt{stmt, {Session: domain.Session{Role: "authenticated", UserID: userA, IsAuthenticated: true}, SQL: `SELECT current_user AS u, auth.uid()::text AS id`}}, time.Second)
	if err != nil || len(res) != 2 || res[1][0]["u"] != "authenticated" || res[1][0]["id"] != userA {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if _, err := b.QuerySessions(ctx, []domain.SessionStmt{{Session: stmt.Session, SQL: `SELECT pg_sleep(2)`}}, 50*time.Millisecond); err == nil {
		t.Fatal("statement timeout must apply")
	}
}

func TestDispatchRLSRecheckPKTypes(t *testing.T) {
	pk := func(name, typ string) domain.Field { return domain.Field{Name: name, Type: typ, PrimaryKey: true} }
	owner := domain.Field{Name: "owner", Type: "uuid"}
	rls := []domain.RLSPolicy{{Operations: []string{"select"}, Using: "owner = auth.uid()"}}
	rt := &domain.TableRealtime{}
	cases := []struct {
		table  string
		fields []domain.Field
		insert string
	}{
		{"k_uuid", []domain.Field{pk("id", "uuid"), owner}, `INSERT INTO k_uuid VALUES ('11111111-1111-1111-1111-111111111111', '%s')`},
		{"k_bigint", []domain.Field{pk("id", "bigint"), owner}, `INSERT INTO k_bigint VALUES (9007199254740993, '%s')`},
		{"k_text", []domain.Field{pk("id", "text"), owner}, `INSERT INTO k_text VALUES ('it''s', '%s')`},
		{"k_comp", []domain.Field{pk("a", "int"), pk("b", "text"), owner}, `INSERT INTO k_comp VALUES (7, 'x', '%s')`},
	}
	tables := map[string]domain.Table{}
	for _, c := range cases {
		tables[c.table] = domain.Table{Realtime: rt, RLS: rls, Fields: c.fields}
	}
	d := dSetup(t, &domain.Config{Version: 1, Auth: &domain.Auth{}, Realtime: &domain.Realtime{}, Tables: tables})
	m := realtime.NewMetrics()
	eng := New(Deps{
		DB: d.req, Keys: d.km, Config: d.cfg.Load, Metrics: m,
		Local: realtime.GatewayRef{ID: "gw1"}, LocalSender: d.sender, Remote: d.sender,
	})
	for _, c := range cases {
		d.join(eng, "ca_"+c.table, d.tokenFor(userA), testPK, tbl(c.table, nil))
		d.join(eng, "cb_"+c.table, d.tokenFor(userB), testPK, tbl(c.table, nil))
	}
	for _, c := range cases {
		t.Run(c.table, func(t *testing.T) {
			d.reset()
			d.dispatch(eng, fmt.Sprintf(c.insert, userA))
			if got := d.conns(); got != "ca_"+c.table {
				t.Fatalf("only the owner may receive the row, got %q", got)
			}
		})
	}
	var sb strings.Builder
	m.WriteProm(&sb)
	if strings.Contains(sb.String(), `rls_checks_total{result="error"}`) {
		t.Fatalf("rls checks errored:\n%s", sb.String())
	}
	if !strings.Contains(sb.String(), `rls_checks_total{result="allow"} 4`) {
		t.Fatalf("want 4 allowed checks:\n%s", sb.String())
	}
	if !strings.Contains(sb.String(), `rls_checks_total{result="deny"} 4`) {
		t.Fatalf("want 4 denied checks:\n%s", sb.String())
	}
}
