package postgres

import (
	"context"
	"testing"

	"github.com/instancez/instancez/internal/domain"
	"github.com/jackc/pgx/v5"
)

func TestNewRealtimeRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	if _, err := NewRealtime(ctx, domain.RequestDB{}, 4); err == nil {
		t.Error("nil base must error")
	}
	roles := domain.DefaultRoles()
	base := domain.RequestDB{Database: &DB{roles: &roles}}
	for _, n := range []int{0, -1} {
		if _, err := NewRealtime(ctx, base, n); err == nil {
			t.Errorf("maxConns %d must error", n)
		}
	}
}

func TestRealtimePoolConfig(t *testing.T) {
	base, err := parsePoolConfig("postgres://u:p@localhost:5432/db", domain.PoolConfig{Max: 20, Min: 5})
	if err != nil {
		t.Fatal(err)
	}
	cfg := realtimePoolConfig(base, 5)
	if cfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeExec {
		t.Errorf("mode = %v, want Exec", cfg.ConnConfig.DefaultQueryExecMode)
	}
	if cfg.MaxConns != 5 || cfg.MinConns != 0 {
		t.Errorf("max/min = %d/%d, want 5/0", cfg.MaxConns, cfg.MinConns)
	}
	if base.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeDescribeExec || base.MaxConns != 20 || base.MinConns != 5 {
		t.Error("base config mutated")
	}
}
