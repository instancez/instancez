//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
	"github.com/jackc/pgx/v5"
)

func drainSetup(t *testing.T) (context.Context, domain.OwnerDB) {
	t.Helper()
	owner, _ := dbboot.StartContainer(t)
	cfg := &domain.Config{Version: 1, Realtime: &domain.Realtime{}, Tables: map[string]domain.Table{
		"parents": {Fields: []domain.Field{{Name: "id", Type: "bigint", PrimaryKey: true}}},
		"items": {Realtime: &domain.TableRealtime{}, Fields: []domain.Field{
			{Name: "id", Type: "bigint", PrimaryKey: true}, {Name: "parent_id", Type: "bigint"}}},
	}}
	if err := app.NewMigrator(owner).Apply(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`ALTER TABLE items ADD CONSTRAINT items_parent_fk FOREIGN KEY (parent_id) REFERENCES parents(id) DEFERRABLE INITIALLY DEFERRED`,
	} {
		if _, err := owner.Exec(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO realtime.subscriptions (conn_id, topic, private, join_ref, gateway_id, boot, vsn, role) VALUES ('c','t',false,'1','g','b','2.0.0','anon')`,
		`INSERT INTO realtime.bindings (conn_id, topic, ord, id, event, schema_name, table_name) VALUES ('c','t',0,1,'*','*','*')`,
	} {
		if _, err := owner.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return context.Background(), owner
}

func TestDrainCommitFailureCommitsWithoutRows(t *testing.T) {
	ctx, owner := drainSetup(t)
	if _, err := owner.Exec(ctx, `CREATE OR REPLACE FUNCTION realtime.drain_gens() RETURNS TABLE (schema_name text, table_name text, gen bigint)
LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom' USING ERRCODE = 'XX000'; END $$`); err != nil {
		t.Fatal(err)
	}
	tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO items (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.(domain.CaptureDrainer).DrainCommit(ctx)
	var skipped *domain.DrainSkipped
	if !errors.As(err, &skipped) {
		t.Fatalf("want DrainSkipped, got %v", err)
	}
	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("tx must be finished: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM items`)
	if err != nil || row["n"] != int64(1) {
		t.Fatalf("row not committed: %v %v", row, err)
	}
}

func TestDrainCommitDeferredConstraintViolationStaysAnError(t *testing.T) {
	ctx, owner := drainSetup(t)
	tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO items (id, parent_id) VALUES (1, 999)`); err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.(domain.CaptureDrainer).DrainCommit(ctx)
	var skipped *domain.DrainSkipped
	if err == nil || errors.As(err, &skipped) {
		t.Fatalf("a deferred FK violation must fail the request, got %v", err)
	}
	row, qerr := owner.QueryRow(ctx, `SELECT count(*) AS n FROM items`)
	if qerr != nil || row["n"] != int64(0) {
		t.Fatalf("write must be absent: %v %v", row, qerr)
	}
}

func TestDrainCommitCommitsAndReturnsRows(t *testing.T) {
	ctx, owner := drainSetup(t)
	tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO items (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	rows, _, err := tx.(domain.CaptureDrainer).DrainCommit(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM items`)
	if err != nil || row["n"] != int64(1) {
		t.Fatalf("not visible from another conn: %v %v", row, err)
	}
	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("rollback after drain-commit: %v", err)
	}
	row, _ = owner.QueryRow(ctx, `SELECT count(*) AS n FROM items`)
	if row["n"] != int64(1) {
		t.Fatalf("rollback undid the commit: %v", row)
	}
	if n := owner.Database.(*postgres.DB).Pool().Stat().AcquiredConns(); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
}

func TestDrainCommitEmptyBufferCommits(t *testing.T) {
	ctx, owner := drainSetup(t)
	tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO parents (id) VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	rows, gens, err := tx.(domain.CaptureDrainer).DrainCommit(ctx)
	if err != nil || len(rows) != 0 || len(gens) != 0 {
		t.Fatalf("rows=%d gens=%d err=%v", len(rows), len(gens), err)
	}
	row, _ := owner.QueryRow(ctx, `SELECT count(*) AS n FROM parents`)
	if row["n"] != int64(1) {
		t.Fatalf("not committed: %v", row)
	}
}

func TestDrainCommitSerializationFailureIsError(t *testing.T) {
	ctx, owner := drainSetup(t)
	begin := func() domain.Tx {
		tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	a, b := begin(), begin()
	for _, s := range []struct {
		tx  domain.Tx
		sql string
	}{
		{a, `SELECT count(*) FROM parents`}, {b, `SELECT count(*) FROM items`},
	} {
		if _, err := s.tx.Exec(ctx, s.sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Exec(ctx, `INSERT INTO items (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Exec(ctx, `INSERT INTO parents (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	_, _, errA := a.(domain.CaptureDrainer).DrainCommit(ctx)
	_, _, errB := b.(domain.CaptureDrainer).DrainCommit(ctx)
	var skipped *domain.DrainSkipped
	for _, e := range []error{errA, errB} {
		if errors.As(e, &skipped) {
			t.Fatalf("serialization failure must not be a skip: %v", e)
		}
	}
	if (errA == nil) == (errB == nil) {
		t.Fatalf("exactly one must fail: a=%v b=%v", errA, errB)
	}
	row, _ := owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM items) + (SELECT count(*) FROM parents) AS n`)
	if row["n"] != int64(1) {
		t.Fatalf("loser's write must be absent: %v", row)
	}
	if n := owner.Database.(*postgres.DB).Pool().Stat().AcquiredConns(); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
}
