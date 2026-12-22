package http

import (
	"context"
	"io"
	"log/slog"
	nethttp "net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/engine"
)

type slowDispatcher struct {
	delay   time.Duration
	block   chan struct{}
	deliver atomic.Int32
	budget  atomic.Int64
	entered atomic.Int32
}

func (s *slowDispatcher) Dispatch(ctx context.Context, _ string, _ []domain.Captured, _ []domain.Gen) {
	s.entered.Add(1)
	if dl, ok := ctx.Deadline(); ok {
		s.budget.Store(int64(time.Until(dl)))
	}
	if s.block != nil {
		<-s.block
	}
	time.Sleep(s.delay)
	s.deliver.Add(1)
}

func newTestAsync(next domain.Dispatcher, after func(context.Context, string), workers, queue int) *engine.AsyncDispatcher {
	a, _ := newTestAsyncMetrics(next, after, workers, queue)
	return a
}

func newTestAsyncMetrics(next domain.Dispatcher, after func(context.Context, string), workers, queue int) (*engine.AsyncDispatcher, *realtime.Metrics) {
	m := realtime.NewMetrics()
	return engine.NewAsyncDispatcher(next, engine.AsyncOptions{Workers: workers, Queue: queue, Batch: 1, Timeout: 5 * time.Second, After: after, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: m}), m
}

func TestAfterCommitAsyncDoesNotWait(t *testing.T) {
	slow := &slowDispatcher{block: make(chan struct{})}
	var sweeps atomic.Int32
	rd := sweepingRD(true, func() { sweeps.Add(1) })
	rd.async = newTestAsync(slow, rd.maybeSweep, 2, 8)
	rd.Dispatcher = rd.async
	t.Cleanup(func() {
		close(slow.block)
		rd.closeDispatch(context.Background())
	})

	var log []string
	done := make(chan int, 1)
	go func() {
		_, code := commitCase(t, rd, &fakeTx{log: &log, rows: []domain.Captured{{Seq: 1, Kind: 'I', Table: "t"}}}, true, "")
		done <- code
	}()
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("code %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request waited for the dispatch")
	}
	if sweeps.Load() != 0 || slow.deliver.Load() != 0 {
		t.Fatalf("request ran sweep or dispatch inline (sweeps=%d)", sweeps.Load())
	}
}

func TestAfterCommitAsyncSweepRunsInWorker(t *testing.T) {
	slow := &slowDispatcher{}
	swept := make(chan struct{}, 1)
	rd := sweepingRD(true, func() { swept <- struct{}{} })
	rd.async = newTestAsync(slow, rd.maybeSweep, 1, 4)
	rd.Dispatcher = rd.async
	t.Cleanup(func() { rd.closeDispatch(context.Background()) })

	commitCase(t, rd, &fakeTx{log: new([]string), rows: []domain.Captured{{Seq: 1, Kind: 'I', Table: "t"}}}, true, "")
	select {
	case <-swept:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never swept")
	}
}

func TestAfterCommitUsesConfiguredTimeout(t *testing.T) {
	slow := &slowDispatcher{}
	rd := &RealtimeDeps{Enabled: true, Dispatcher: slow, DispatchTimeout: 700 * time.Millisecond}
	commitCase(t, rd, &fakeTx{log: new([]string), rows: []domain.Captured{{Seq: 1}}}, true, "")
	if b := time.Duration(slow.budget.Load()); b <= 0 || b > 700*time.Millisecond {
		t.Fatalf("budget %v", b)
	}
}

func TestServerShutdownDrainsDispatchQueue(t *testing.T) {
	slow := &slowDispatcher{delay: 100 * time.Millisecond}
	rd := &RealtimeDeps{Enabled: true}
	rd.async = newTestAsync(slow, nil, 1, 16)
	rd.Dispatcher = rd.async
	srv := &Server{realtime: rd}
	for i := range 5 {
		rd.Dispatcher.Dispatch(context.Background(), "", []domain.Captured{{Seq: int64(i), Kind: 'I', Table: "t"}}, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if n := slow.deliver.Load(); n != 5 {
		t.Fatalf("delivered %d of 5 before Shutdown returned", n)
	}
}

func TestCloseDispatchNilAndSync(t *testing.T) {
	var nilRD *RealtimeDeps
	nilRD.closeDispatch(context.Background())
	(&RealtimeDeps{}).closeDispatch(context.Background())
}

func TestShutdownDrainsQueueBeforeHub(t *testing.T) {
	slow := &slowDispatcher{delay: 50 * time.Millisecond}
	rd := &RealtimeDeps{Enabled: true}
	rd.async = newTestAsync(slow, nil, 1, 16)
	rd.Dispatcher = rd.async
	var deliveredAtHubDrain int32 = -1
	rd.onHubDrain = func() { deliveredAtHubDrain = slow.deliver.Load() }
	for i := range 4 {
		rd.Dispatcher.Dispatch(context.Background(), "", []domain.Captured{{Seq: int64(i), Kind: 'I', Table: "t"}}, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := (&Server{realtime: rd}).Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if deliveredAtHubDrain != 4 {
		t.Fatalf("hub drained after %d of 4 deliveries", deliveredAtHubDrain)
	}
}

func TestEmptyCommitSweepsInAsyncModeOnlyWhenInline(t *testing.T) {
	for _, inline := range []bool{true, false} {
		var sweeps atomic.Int32
		rd := sweepingRD(inline, func() { sweeps.Add(1) })
		rd.async = newTestAsync(&slowDispatcher{}, rd.maybeSweep, 1, 4)
		rd.Dispatcher = rd.async
		t.Cleanup(func() { rd.closeDispatch(context.Background()) })
		commitCase(t, rd, &fakeTx{log: new([]string)}, true, "")
		want := int32(0)
		if inline {
			want = 1
		}
		if sweeps.Load() != want {
			t.Fatalf("inline=%v: sweeps=%d, want %d", inline, sweeps.Load(), want)
		}
	}
}

func TestShutdownWithStuckQueueLeavesHTTPBudget(t *testing.T) {
	slow := &slowDispatcher{block: make(chan struct{})}
	defer close(slow.block)
	rd := &RealtimeDeps{Enabled: true}
	var m *realtime.Metrics
	rd.async, m = newTestAsyncMetrics(slow, nil, 1, 1)
	rd.Dispatcher = rd.async
	row := []domain.Captured{{Seq: 1, Kind: 'I', Table: "t"}}
	rd.Dispatcher.Dispatch(context.Background(), "", row, nil)
	eventually(t, "worker takes the first job", func() bool { return slow.entered.Load() > 0 })
	rd.Dispatcher.Dispatch(context.Background(), "", row, nil)
	go rd.Dispatcher.Dispatch(context.Background(), "", row, nil) // blocks on the full shard
	eventually(t, "third enqueuer reaches the full queue", func() bool {
		var sb strings.Builder
		m.WriteProm(&sb)
		return strings.Contains(sb.String(), "instancez_realtime_dispatch_queued 2")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := (&Server{realtime: rd, httpServer: &nethttp.Server{}}).Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if took := time.Since(start); took >= 2*time.Second {
		t.Fatalf("shutdown took %s, dispatch drain must stop at half the budget", took)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func countingRD(begins *atomic.Int64, inline bool) *RealtimeDeps {
	db := domain.RequestDB{Database: &stubDB{beginFn: func(context.Context) (domain.Tx, error) {
		begins.Add(1)
		return &stubTx{}, nil
	}}}
	return &RealtimeDeps{Enabled: true, Engine: engine.New(engine.Deps{DB: db, InlineSweep: inline, SweepEvery: 10 * time.Millisecond})}
}

func stopsWithin(t *testing.T, stop func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return")
	}
}

func TestShutdownStopsSweeper(t *testing.T) {
	var begins atomic.Int64
	srv := &Server{realtime: countingRD(&begins, false)}
	srv.beginLeases()
	eventually(t, "sweeper runs", func() bool { return begins.Load() > 0 })
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := begins.Load()
	time.Sleep(50 * time.Millisecond)
	if got := begins.Load(); got != after {
		t.Fatalf("sweeper kept hitting the db after Shutdown: %d -> %d", after, got)
	}
}

func TestStartSweeperSkipsWhenInlineOrIdle(t *testing.T) {
	var begins atomic.Int64
	for name, rd := range map[string]*RealtimeDeps{"nil": nil, "no engine": {}, "inline": countingRD(&begins, true)} {
		stop := rd.startSweeper()
		time.Sleep(50 * time.Millisecond)
		if n := begins.Load(); n != 0 {
			t.Fatalf("%s: started a sweeper (%d begins)", name, n)
		}
		stopsWithin(t, stop)
	}
}

func TestStartSweeperRunsWhenNotInline(t *testing.T) {
	var begins atomic.Int64
	stop := countingRD(&begins, false).startSweeper()
	eventually(t, "sweeper runs", func() bool { return begins.Load() > 0 })
	stopsWithin(t, stop)
	after := begins.Load()
	time.Sleep(50 * time.Millisecond)
	if got := begins.Load(); got != after {
		t.Fatalf("sweeper still running after stop: %d -> %d", after, got)
	}
}
