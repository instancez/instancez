package postgres

import (
	"context"
	"testing"

	"github.com/instancez/instancez/internal/domain"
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
