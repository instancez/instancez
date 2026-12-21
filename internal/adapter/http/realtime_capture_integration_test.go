//go:build integration

package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	instancezhttp "github.com/instancez/instancez/internal/adapter/http"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

type recDispatcher struct {
	mu    sync.Mutex
	calls [][]domain.Captured
	boom  bool
}

func (r *recDispatcher) Dispatch(_ context.Context, rows []domain.Captured, _ []domain.Gen) {
	r.mu.Lock()
	r.calls = append(r.calls, rows)
	r.mu.Unlock()
	if r.boom {
		panic("dispatch boom")
	}
}

func (r *recDispatcher) all() []domain.Captured {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.Captured
	for _, c := range r.calls {
		out = append(out, c...)
	}
	return out
}

func (r *recDispatcher) reset() {
	r.mu.Lock()
	r.calls = nil
	r.mu.Unlock()
}

func fn(lang, sec, body string, args ...domain.FuncArg) domain.Function {
	return domain.Function{Language: lang, Volatility: "volatile", Security: sec, Args: args, Body: body,
		Returns: domain.FuncReturn{Type: "void"}, ReturnCategory: "void"}
}

type capEnv struct {
	ts    *httptest.Server
	owner domain.OwnerDB
	disp  *recDispatcher
	key   string
}

func newCapEnv(t *testing.T, enabled bool) *capEnv {
	t.Helper()
	return newCapEnvWith(t, enabled, nil)
}

// newCapEnvWith lets a test put its own dispatcher in front of the recorder.
func newCapEnvWith(t *testing.T, enabled bool, wrap func(domain.Dispatcher) domain.Dispatcher) *capEnv {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	ctx := context.Background()
	rt := &domain.TableRealtime{}
	cfg := &domain.Config{Version: 1, Realtime: &domain.Realtime{},
		Tables: map[string]domain.Table{
			"parents": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "name", Type: "text"}}},
			"kids": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true},
				{Name: "parent_id", Type: "bigint", ForeignKey: &domain.ForeignKey{References: "parents.id", OnDelete: "cascade"}}}},
			"dkids": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "parent_id", Type: "bigint"}}},
			"items": {Realtime: rt, Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "body", Type: "text"}}},
		},
		RPC: map[string]domain.Function{
			"add_item":     fn("sql", "invoker", "INSERT INTO items(body) VALUES (txt)", domain.FuncArg{Name: "txt", Type: "text", Required: true}),
			"add_definer":  fn("sql", "definer", "INSERT INTO items(body) VALUES (txt)", domain.FuncArg{Name: "txt", Type: "text", Required: true}),
			"boom":         fn("plpgsql", "invoker", "BEGIN INSERT INTO items(body) VALUES ('boom'); RAISE EXCEPTION 'x'; END;"),
			"savepointing": fn("plpgsql", "invoker", "BEGIN INSERT INTO items(body) VALUES ('keep'); BEGIN INSERT INTO items(body) VALUES ('drop'); RAISE EXCEPTION 'x'; EXCEPTION WHEN OTHERS THEN NULL; END; END;"),
		},
	}
	require.NoError(t, app.NewMigrator(owner).Apply(ctx, cfg))
	_, err := owner.Exec(ctx, `ALTER TABLE dkids ADD CONSTRAINT dkids_p FOREIGN KEY (parent_id) REFERENCES parents(id) DEFERRABLE INITIALLY DEFERRED`)
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role) VALUES ('c1','realtime:t',false,'1','g','b','2.0.0','anon')`)
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name) VALUES ('c1','realtime:t',0,1,'*','*','*')`)
	require.NoError(t, err)

	keys := app.NewJWTKeyManager(owner)
	_, err = keys.Active(ctx)
	require.NoError(t, err)
	key := fmt.Sprintf("cap%t", enabled)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_"+key)
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_"+key)
	disp := &recDispatcher{}
	var front domain.Dispatcher = disp
	if wrap != nil {
		front = wrap(disp)
	}
	srv := instancezhttp.NewServer(instancezhttp.ServerDeps{
		Config: cfg, DB: req, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DevMode: true, JWTKeys: keys,
		Realtime: &instancezhttp.RealtimeDeps{Enabled: enabled, DispatchTimeout: 3 * time.Second, Dispatcher: front},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &capEnv{ts: ts, owner: owner, disp: disp, key: "inz_secret_" + key}
}

func (e *capEnv) do(t *testing.T, method, path, body string, extra ...string) (int, string) {
	t.Helper()
	h := map[string]string{"apikey": e.key, "Prefer": "return=minimal"}
	if len(extra) > 0 {
		h["Prefer"] = extra[0]
	}
	code, _, raw := doJSON(t, method, e.ts.URL+path, body, h)
	return code, raw
}

func (e *capEnv) count(t *testing.T, table string) int64 {
	t.Helper()
	row, err := e.owner.QueryRow(context.Background(), "SELECT count(*) AS n FROM "+table)
	require.NoError(t, err)
	return row["n"].(int64)
}

func TestCaptureDispatchOnCommit(t *testing.T) {
	e := newCapEnv(t, true)
	code, raw := e.do(t, "POST", "/rest/v1/items", `[{"body":"a"},{"body":"b"}]`)
	require.Equal(t, 201, code, raw)
	got := e.disp.all()
	require.Len(t, got, 2)
	assert.Equal(t, byte('I'), got[0].Kind)
	assert.Equal(t, "items", got[0].Table)
	assert.JSONEq(t, `"a"`, string(mustField(t, got[0].New, "body")))
	assert.Equal(t, 2, got[0].Total)
}

func TestCaptureRollback(t *testing.T) {
	e := newCapEnv(t, true)
	code, _ := e.do(t, "POST", "/rest/v1/items", `[{"body":"a"},{"nope":1}]`)
	assert.GreaterOrEqual(t, code, 400)
	assert.Empty(t, e.disp.all())
	assert.EqualValues(t, 0, e.count(t, "items"))
}

func TestCaptureTxRollbackPrefer(t *testing.T) {
	e := newCapEnv(t, true)
	code, raw := e.do(t, "POST", "/rest/v1/items", `{"body":"a"}`, "return=minimal, tx=rollback")
	require.Less(t, code, 300, raw)
	assert.Empty(t, e.disp.all())
	assert.EqualValues(t, 0, e.count(t, "items"))
}

func TestCaptureRPCExceptionBlockRollsBack(t *testing.T) {
	e := newCapEnv(t, true)
	code, _ := e.do(t, "POST", "/rest/v1/rpc/boom", `{}`)
	assert.GreaterOrEqual(t, code, 400)
	assert.Empty(t, e.disp.all())
	assert.EqualValues(t, 0, e.count(t, "items"))
}

func TestRegressionSavepointRollbackEmitsNothing(t *testing.T) {
	e := newCapEnv(t, true)
	code, raw := e.do(t, "POST", "/rest/v1/rpc/savepointing", `{}`)
	require.Less(t, code, 300, raw)
	got := e.disp.all()
	require.Len(t, got, 1)
	assert.JSONEq(t, `"keep"`, string(mustField(t, got[0].New, "body")))
}

func TestCaptureDeferredFKViolationNoDispatch(t *testing.T) {
	var codes [2]int
	var bodies [2]string
	for i, enabled := range []bool{false, true} {
		e := newCapEnv(t, enabled)
		codes[i], bodies[i] = e.do(t, "POST", "/rest/v1/dkids", `{"parent_id":999}`)
		assert.Empty(t, e.disp.all())
		assert.EqualValues(t, 0, e.count(t, "dkids"))
	}
	assert.Equal(t, codes[0], codes[1])
	assert.Equal(t, bodies[0], bodies[1])
	assert.GreaterOrEqual(t, codes[1], 400)
}

func TestCaptureDeferredFKSatisfiedInTxDispatches(t *testing.T) {
	e := newCapEnv(t, true)
	code, raw := e.do(t, "POST", "/rest/v1/parents", `{"name":"p"}`)
	require.Equal(t, 201, code, raw)
	e.disp.reset()
	code, raw = e.do(t, "POST", "/rest/v1/dkids", `{"parent_id":1}`)
	require.Equal(t, 201, code, raw)
	require.Len(t, e.disp.all(), 1)
}

func TestCaptureCascadeDelete(t *testing.T) {
	e := newCapEnv(t, true)
	require.Equal(t, 201, func() int { c, _ := e.do(t, "POST", "/rest/v1/parents", `{"name":"p"}`); return c }())
	require.Equal(t, 201, func() int { c, _ := e.do(t, "POST", "/rest/v1/kids", `[{"parent_id":1},{"parent_id":1}]`); return c }())
	e.disp.reset()
	code, raw := e.do(t, "DELETE", "/rest/v1/parents?id=eq.1", "")
	require.Less(t, code, 300, raw)
	tables := map[string]int{}
	for _, r := range e.disp.all() {
		assert.Equal(t, byte('D'), r.Kind)
		tables[r.Table]++
	}
	assert.Equal(t, map[string]int{"parents": 1, "kids": 2}, tables)
}

func TestCaptureDefinerRPC(t *testing.T) {
	e := newCapEnv(t, true)
	code, raw := e.do(t, "POST", "/rest/v1/rpc/add_definer", `{"txt":"d"}`)
	require.Less(t, code, 300, raw)
	require.Len(t, e.disp.all(), 1)
	code, raw = e.do(t, "POST", "/rest/v1/rpc/add_item", `{"txt":"i"}`)
	require.Less(t, code, 300, raw)
	require.Len(t, e.disp.all(), 2)
}

func TestRealtimeDisabledNoCapture(t *testing.T) {
	e := newCapEnv(t, false)
	code, raw := e.do(t, "POST", "/rest/v1/items", `{"body":"a"}`)
	require.Equal(t, 201, code, raw)
	code, raw = e.do(t, "POST", "/rest/v1/rpc/add_item", `{"txt":"b"}`)
	require.Less(t, code, 300, raw)
	assert.Empty(t, e.disp.all())
	assert.EqualValues(t, 2, e.count(t, "items"))
}

func TestDispatchErrorDoesNotFailWrite(t *testing.T) {
	e := newCapEnv(t, true)
	e.disp.boom = true
	code, raw := e.do(t, "POST", "/rest/v1/items", `{"body":"a"}`)
	assert.Equal(t, 201, code, raw)
	assert.EqualValues(t, 1, e.count(t, "items"))
}

func mustField(t *testing.T, raw json.RawMessage, key string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &m))
	return m[key]
}

type countingDB struct {
	domain.Database
	drains atomic.Int64
	begins atomic.Int64
}

func (d *countingDB) Begin(ctx context.Context) (domain.Tx, error) {
	tx, err := d.Database.Begin(ctx)
	if err != nil {
		return nil, err
	}
	d.begins.Add(1)
	return &countingTx{Tx: tx, db: d}, nil
}

type countingTx struct {
	domain.Tx
	db *countingDB
}

func (t *countingTx) DrainCommit(ctx context.Context) ([]domain.Captured, []domain.Gen, error) {
	t.db.drains.Add(1)
	return t.Tx.(domain.CaptureDrainer).DrainCommit(ctx)
}

func rpcCountServer(t *testing.T, cfg *domain.Config) (*httptest.Server, *countingDB) {
	t.Helper()
	owner, req := dbboot.StartContainer(t)
	require.NoError(t, app.NewMigrator(owner).Apply(context.Background(), cfg))
	keys := app.NewJWTKeyManager(owner)
	_, err := keys.Active(context.Background())
	require.NoError(t, err)
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_cnt")
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_cnt")
	db := &countingDB{Database: req.Database}
	srv := instancezhttp.NewServer(instancezhttp.ServerDeps{
		Config: cfg, DB: domain.RequestDB{Database: db}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DevMode: true, JWTKeys: keys,
		Realtime: &instancezhttp.RealtimeDeps{Enabled: true, DispatchTimeout: 3 * time.Second, Dispatcher: &recDispatcher{}},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, db
}

func TestRPCCaptureOnlyWhenConfigNeedsIt(t *testing.T) {
	plain := map[string]domain.Table{"items": {Fields: []domain.Field{{Name: "id", Type: "bigserial", PrimaryKey: true}, {Name: "body", Type: "text"}}}}
	realtimeTbl := map[string]domain.Table{"items": {Realtime: &domain.TableRealtime{}, Fields: plain["items"].Fields}}
	noop := fn("plpgsql", "invoker", "BEGIN PERFORM 1; END;")
	sender := fn("plpgsql", "invoker", "BEGIN PERFORM 1; /* realtime.send */ END;")
	cases := []struct {
		name       string
		tables     map[string]domain.Table
		rpc        domain.Function
		wantDrains int64
	}{
		{"no realtime table, no realtime.* body: zero extra queries", plain, noop, 0},
		{"realtime table captures", realtimeTbl, noop, 1},
		{"rpc body calling realtime.send captures", plain, sender, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &domain.Config{Version: 1, Realtime: &domain.Realtime{}, Tables: tc.tables, RPC: map[string]domain.Function{"f": tc.rpc}}
			ts, db := rpcCountServer(t, cfg)
			code, _, raw := doJSON(t, "POST", ts.URL+"/rest/v1/rpc/f", `{}`, map[string]string{"apikey": "inz_secret_cnt"})
			require.Less(t, code, 300, raw)
			assert.Equal(t, int64(1), db.begins.Load())
			assert.Equal(t, tc.wantDrains, db.drains.Load())
		})
	}
}

func TestRealtimeAsyncDispatchOrderOverHTTP(t *testing.T) {
	var async *engine.AsyncDispatcher
	e := newCapEnvWith(t, true, func(next domain.Dispatcher) domain.Dispatcher {
		async = engine.NewAsyncDispatcher(next, engine.AsyncOptions{Workers: 4, Queue: 4096, Batch: 500, Timeout: 5 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: realtime.NewMetrics()})
		return async
	})
	for i := range 50 {
		code, raw := e.do(t, "POST", "/rest/v1/items", fmt.Sprintf(`{"body":"n%d"}`, i))
		require.Equal(t, 201, code, raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, async.Close(ctx))
	got := e.disp.all()
	require.Len(t, got, 50)
	for i, c := range got {
		assert.JSONEq(t, fmt.Sprintf(`"n%d"`, i), string(mustField(t, c.New, "body")), "row %d out of order", i)
	}
}
