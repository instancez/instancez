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

func TestMaybeSweepHonoursInterval(t *testing.T) {
	f, now := clockFix(t)
	f.e.d.SweepEvery = 10 * time.Second
	ctx := context.Background()
	f.e.MaybeSweep(ctx)
	*now = now.Add(10*time.Second - time.Millisecond)
	f.e.MaybeSweep(ctx)
	if n := f.db.ran(sqlDeadRows); n != 1 {
		t.Fatalf("swept %d times at +9.999s", n)
	}
	*now = now.Add(time.Millisecond)
	f.e.MaybeSweep(ctx)
	if n := f.db.ran(sqlDeadRows); n != 2 {
		t.Fatalf("swept %d times at +10s, want 2", n)
	}
}

func TestNewDefaultsLeaseSweepAndCache(t *testing.T) {
	e := newFix(t).e
	if e.d.LeaseTTL != 30*time.Second || e.d.SweepEvery != 15*time.Second || e.d.BindingCacheTTL != 5*time.Second {
		t.Fatalf("defaults %v %v %v", e.d.LeaseTTL, e.d.SweepEvery, e.d.BindingCacheTTL)
	}
}

func TestSweepWithNothingDeadTakesNoLocks(t *testing.T) {
	f, _ := clockFix(t)
	f.e.MaybeSweep(context.Background())
	if f.db.ran(sqlLockTopics) != 0 || f.db.ran(sqlDeleteSubs) != 0 {
		t.Fatal("empty sweep must not lock or delete")
	}
}
