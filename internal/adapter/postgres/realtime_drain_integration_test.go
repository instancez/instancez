//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/instancez/instancez/internal/app"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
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
	return context.Background(), owner
}

func TestDrainCaptureFailureRollsBackToSavepointAndTxCommits(t *testing.T) {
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
	_, _, err = tx.(domain.CaptureDrainer).DrainCapture(ctx)
	var skipped *domain.DrainSkipped
	if !errors.As(err, &skipped) {
		t.Fatalf("want DrainSkipped, got %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("the write must still commit: %v", err)
	}
	row, err := owner.QueryRow(ctx, `SELECT count(*) AS n FROM items`)
	if err != nil || row["n"] != int64(1) {
		t.Fatalf("row not committed: %v %v", row, err)
	}
}

func TestDrainCaptureDeferredConstraintViolationStaysAnError(t *testing.T) {
	ctx, owner := drainSetup(t)
	tx, err := owner.Begin(domain.WithRealtimeCapture(ctx, 100))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO items (id, parent_id) VALUES (1, 999)`); err != nil {
		t.Fatal(err)
	}
	_, _, err = tx.(domain.CaptureDrainer).DrainCapture(ctx)
	var skipped *domain.DrainSkipped
	if err == nil || errors.As(err, &skipped) {
		t.Fatalf("a deferred FK violation must fail the request, got %v", err)
	}
}
