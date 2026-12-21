package engine

import (
	"context"
	"testing"
	"time"
)

func clockFix(t *testing.T) (*fix, *time.Time) {
	f := newFix(t)
	now := time.Unix(1_000_000, 0)
	f.e.s.d.Now = func() time.Time { return now }
	f.e.s.sw.lastSweep = time.Time{}
	return f, &now
}

func TestMaintainHourlyOnly(t *testing.T) {
	f, now := clockFix(t)
	ctx := context.Background()
	f.e.s.sw.maybeMaintain(ctx)
	f.e.s.sw.maybeMaintain(ctx)
	*now = now.Add(59 * time.Minute)
	f.e.s.sw.maybeMaintain(ctx)
	if n := f.db.ran(sqlMaintain); n != 1 {
		t.Fatalf("maintain ran %d times within the hour", n)
	}
	*now = now.Add(2 * time.Minute)
	f.e.s.sw.maybeMaintain(ctx)
	if n := f.db.ran(sqlMaintain); n != 2 {
		t.Fatalf("maintain ran %d times, want 2 after the hour", n)
	}
}

func TestMaybeSweepHonoursInterval(t *testing.T) {
	f, now := clockFix(t)
	f.e.s.d.SweepEvery = 10 * time.Second
	ctx := context.Background()
	f.e.s.sw.maybeSweep(ctx, "")
	*now = now.Add(10*time.Second - time.Millisecond)
	f.e.s.sw.maybeSweep(ctx, "")
	if n := f.db.ran(sqlDeadRows); n != 1 {
		t.Fatalf("swept %d times at +9.999s", n)
	}
	*now = now.Add(time.Millisecond)
	f.e.s.sw.maybeSweep(ctx, "")
	if n := f.db.ran(sqlDeadRows); n != 2 {
		t.Fatalf("swept %d times at +10s, want 2", n)
	}
}

func TestNewDefaultsLeaseSweepAndCache(t *testing.T) {
	e := newFix(t).e.s
	if e.d.LeaseTTL != 30*time.Second || e.d.SweepEvery != 15*time.Second || e.d.BindingCacheTTL != 5*time.Second {
		t.Fatalf("defaults %v %v %v", e.d.LeaseTTL, e.d.SweepEvery, e.d.BindingCacheTTL)
	}
}

func TestSweepWithNothingDeadTakesNoLocks(t *testing.T) {
	f, _ := clockFix(t)
	f.e.s.sw.maybeSweep(context.Background(), "")
	if f.db.ran(sqlLockTopics) != 0 || f.db.ran(sqlDeleteSubs) != 0 {
		t.Fatal("empty sweep must not lock or delete")
	}
}

func TestSweepModeFollowsLambda(t *testing.T) {
	for _, inline := range []bool{false, true} {
		f := newFix(t)
		f.e.s.d.InlineSweep = inline
		f.e.s.sw.lastSweep = time.Time{}
		f.event(frameEv("frame", testPK, "heartbeat", "phoenix", "", "7", map[string]any{}))
		want := 0
		if inline {
			want = 1
		}
		if n := f.db.ran(sqlDeadRows); n != want {
			t.Fatalf("InlineSweep=%v: %d sweeps, want %d", inline, n, want)
		}
	}
}

func TestRunSweeperTicksAndStops(t *testing.T) {
	f := newFix(t)
	f.e.s.d.SweepEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.e.RunSweeper(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for f.db.ran(sqlDeadRows) < 2 || f.db.ran(sqlExpireGateways) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("sweeper did not reap and expire twice")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunSweeper did not return after cancel")
	}
}
