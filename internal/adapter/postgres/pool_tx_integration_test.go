//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
	"github.com/jackc/pgx/v5"
)

func acquired(db domain.RequestDB) int32 {
	return db.Database.(*postgres.DB).Pool().Stat().AcquiredConns()
}

func beginAs(t *testing.T, db domain.RequestDB, s domain.Session) (context.Context, domain.Tx) {
	t.Helper()
	ctx, err := db.WithRLS(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, tx
}

func TestBeginAndCommitReleaseConn(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	row, err := tx.QueryRow(ctx, `select current_setting('app.role') as r`)
	if err != nil || row["r"] != "service_role" {
		t.Fatalf("row %v err %v", row, err)
	}
	if acquired(auth) != 1 {
		t.Fatalf("conn must be held during the tx, got %d", acquired(auth))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := acquired(auth); n != 0 {
		t.Fatalf("conn leaked after commit: %d", n)
	}
}

func TestSessionValuesWithQuotesAndSemicolonsAreLiteral(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	evil := `x'; SELECT pg_sleep(30); --"\`
	ctx, tx := beginAs(t, auth, domain.Session{Role: "authenticated", UserID: evil, Email: evil, JWT: evil, IsAuthenticated: true})
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := tx.QueryRow(ctx, `select current_setting('app.email') as e, current_setting('app.jwt') as j, current_setting('app.user_id') as u`)
	if err != nil {
		t.Fatal(err)
	}
	if row["e"] != evil || row["j"] != evil || row["u"] != evil {
		t.Fatalf("values altered: %v", row)
	}
}

func TestBeginSetupFailureReleasesConn(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx := context.Background()
	roles := domain.DefaultRoles()
	roles.Anon = "no_such_role"
	bad, err := postgres.NewRequest(ctx, auth.Database.(*postgres.DB).Pool().Config().ConnString(), domain.PoolConfig{Max: 2}, roles)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bad.Close() }()

	_, err = bad.Begin(ctx)
	var dbErr *domain.DatabaseError
	if !errors.As(err, &dbErr) || dbErr.Op != "set_session_vars" {
		t.Fatalf("want set_session_vars error, got %v", err)
	}
	if n := acquired(bad); n != 0 {
		t.Fatalf("conn leaked after setup failure: %d", n)
	}
	sctx, tx := beginAs(t, bad, domain.Session{Role: "service_role", IsAuthenticated: true})
	if _, err := tx.QueryRow(sctx, `select 1 as one`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(sctx); err != nil {
		t.Fatal(err)
	}
	if n := acquired(bad); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
}

func TestCommitOfAbortedTxErrors(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	if _, err := tx.Exec(ctx, `select 1/0`); err == nil {
		t.Fatal("want division error")
	}
	err := tx.Commit(ctx)
	if err == nil || !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Fatalf("want ErrTxCommitRollback, got %v", err)
	}
	var dbErr *domain.DatabaseError
	if !errors.As(err, &dbErr) || dbErr.Op != "commit" {
		t.Fatalf("want commit DatabaseError, got %v", err)
	}
	if n := acquired(auth); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
}

func TestFinishedTxNeverTouchesConnAgain(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// another request now owns the pooled conn
	ctx2, tx2 := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	defer func() { _ = tx2.Rollback(ctx2) }()

	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("rollback after commit: %v", err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("double commit: %v", err)
	}
	if _, err := tx.Exec(ctx, `select 1`); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("exec after commit: %v", err)
	}
	if _, err := tx.Query(ctx, `select 1`); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("query after commit: %v", err)
	}
	if _, err := tx.QueryRow(ctx, `select 1`); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("queryrow after commit: %v", err)
	}
	if _, _, err := tx.(domain.CaptureDrainer).DrainCommit(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("drain after commit: %v", err)
	}
	// tx2 must still be alive and intact
	if _, err := tx2.QueryRow(ctx2, `select 1 as one`); err != nil {
		t.Fatalf("second tx hurt by stale handle: %v", err)
	}
	if n := acquired(auth); n != 1 {
		t.Fatalf("acquired %d, want 1 (only tx2)", n)
	}
}

func TestRollbackReleasesAndDoubleRollbackIsClosedError(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("double rollback: %v", err)
	}
	if n := acquired(auth); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
}

func TestCancelledContextReleasesConn(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := tx.Commit(cctx); err == nil {
		t.Fatal("commit with a cancelled ctx must fail")
	}
	deadline := time.Now().Add(3 * time.Second)
	for acquired(auth) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := acquired(auth); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
	if err := auth.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSessionValuesSurviveStandardConformingStringsOff(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	pool := auth.Database.(*postgres.DB).Pool()
	c, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(context.Background(), "SET standard_conforming_strings = off"); err != nil {
		t.Fatal(err)
	}
	c.Release()
	evil := `a\'b\\c'; SELECT 1; --\`
	ctx, tx := beginAs(t, auth, domain.Session{Role: "authenticated", UserID: evil, Email: evil, JWT: evil, IsAuthenticated: true})
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := tx.QueryRow(ctx, `select current_setting('standard_conforming_strings') as s, current_setting('app.email') as e, current_setting('app.user_id') as u`)
	if err != nil {
		t.Fatal(err)
	}
	if row["s"] != "off" {
		t.Fatalf("test setup lost the session setting: %v", row["s"])
	}
	if row["e"] != evil || row["u"] != evil {
		t.Fatalf("values altered: %v", row)
	}
}

func TestRollbackWithCancelledContextKeepsConn(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx, tx := beginAs(t, auth, domain.Session{Role: "service_role", IsAuthenticated: true})
	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	pool := auth.Database.(*postgres.DB).Pool()
	created := pool.Stat().NewConnsCount()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := tx.Rollback(cctx); err != nil {
		t.Fatalf("rollback with a cancelled ctx: %v", err)
	}
	if n := acquired(auth); n != 0 {
		t.Fatalf("conn leaked: %d", n)
	}
	if err := auth.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := pool.Stat().NewConnsCount(); got != created {
		t.Fatalf("rollback destroyed the conn: %d new conns after, %d before", got, created)
	}
}
