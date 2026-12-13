package engine

import (
	"context"
	"testing"
	"time"
)

func clockFix(t *testing.T) (*fix, *time.Time) {
	f := newFix(t)
	now := time.Unix(1_000_000, 0)
	f.e.d.Now = func() time.Time { return now }
	f.e.lastSweep = time.Time{}
	return f, &now
}

func TestMaintainHourlyOnly(t *testing.T) {
	f, now := clockFix(t)
	ctx := context.Background()
	f.e.MaybeMaintain(ctx)
	f.e.MaybeMaintain(ctx)
	*now = now.Add(59 * time.Minute)
	f.e.MaybeMaintain(ctx)
	if n := f.db.ran(sqlMaintain); n != 1 {
		t.Fatalf("maintain ran %d times within the hour", n)
	}
	*now = now.Add(2 * time.Minute)
	f.e.MaybeMaintain(ctx)
	if n := f.db.ran(sqlMaintain); n != 2 {
		t.Fatalf("maintain ran %d times, want 2 after the hour", n)
	}
}

func TestMaybeSweepThrottledTo30s(t *testing.T) {
	f, now := clockFix(t)
	ctx := context.Background()
	f.e.MaybeSweep(ctx)
	*now = now.Add(29 * time.Second)
	f.e.MaybeSweep(ctx)
	if n := f.db.ran(sqlExpireGateways); n != 1 {
		t.Fatalf("swept %d times inside 30s", n)
	}
	*now = now.Add(2 * time.Second)
	f.e.MaybeSweep(ctx)
	if n := f.db.ran(sqlExpireGateways); n != 2 {
		t.Fatalf("swept %d times, want 2", n)
	}
}

func TestSweepWithNothingDeadTakesNoLocks(t *testing.T) {
	f, _ := clockFix(t)
	f.e.MaybeSweep(context.Background())
	if f.db.ran(sqlLockTopics) != 0 || f.db.ran(sqlDeleteSubsPairs) != 0 {
		t.Fatal("empty sweep must not lock or delete")
	}
}
