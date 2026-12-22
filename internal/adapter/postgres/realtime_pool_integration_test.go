//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/instancez/instancez/internal/adapter/postgres"
	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/testutil/dbboot"
)

func TestNewRealtimePoolIsLazyAndSized(t *testing.T) {
	_, auth := dbboot.StartContainer(t)
	ctx := context.Background()
	rt, err := postgres.NewRealtime(ctx, auth, 3)
	if err != nil {
		t.Fatal(err)
	}
	rtPool := rt.Database.(*postgres.DB).Pool()
	authPool := auth.Database.(*postgres.DB).Pool()
	if n := rtPool.Stat().TotalConns(); n != 0 {
		t.Fatalf("pool not lazy: %d conns", n)
	}
	if rtPool.Config().MaxConns != 3 || rtPool.Config().MinConns != 0 {
		t.Fatalf("max/min = %d/%d", rtPool.Config().MaxConns, rtPool.Config().MinConns)
	}
	if rtPool == authPool {
		t.Fatal("realtime pool must differ from the auth pool")
	}

	rctx, err := rt.WithRLS(ctx, domain.Session{Role: "service_role", IsAuthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := rt.Begin(rctx)
	if err != nil {
		t.Fatal(err)
	}
	row, err := tx.QueryRow(rctx, "select current_user")
	_ = tx.Rollback(rctx)
	if err != nil || row["current_user"] != "service_role" {
		t.Fatalf("current_user %v err %v", row, err)
	}

	_ = rt.Close()
	if err := auth.Ping(ctx); err != nil {
		t.Fatalf("auth pool broken after closing realtime pool: %v", err)
	}
}
