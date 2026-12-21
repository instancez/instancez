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

func (s *slowDispatcher) Dispatch(ctx context.Context, _ []domain.Captured, _ []domain.Gen) {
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

func newTestAsync(next domain.Dispatcher, after func(context.Context), workers, queue int) *engine.AsyncDispatcher {
	a, _ := newTestAsyncMetrics(next, after, workers, queue)
	return a
}

func newTestAsyncMetrics(next domain.Dispatcher, after func(context.Context), workers, queue int) (*engine.AsyncDispatcher, *realtime.Metrics) {
	m := realtime.NewMetrics()
	return engine.NewAsyncDispatcher(next, after, workers, queue, 1, nil, 5*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)), m), m
}

func TestAfterCommitAsyncDoesNotWait(t *testing.T) {
	slow := &slowDispatcher{block: make(chan struct{})}
	var sweeps atomic.Int32
	rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, sweeper: func(context.Context) { sweeps.Add(1) }}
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
	rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, sweeper: func(context.Context) { swept <- struct{}{} }}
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
		rd.Dispatcher.Dispatch(context.Background(), []domain.Captured{{Seq: int64(i), Kind: 'I', Table: "t"}}, nil)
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

func TestStartDispatchModes(t *testing.T) {
	cases := []struct {
		name      string
		rs        realtime.Settings
		wantAsync bool
	}{
		{"async", realtime.Settings{DispatchAsync: true, DispatchQueue: 1, DBPoolMax: 1, DispatchTimeout: time.Second}, true},
		{"sync", realtime.Settings{DispatchQueue: 1, DBPoolMax: 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rd := &RealtimeDeps{}
			rd.startDispatch(tc.rs, slog.Default())
			defer rd.closeDispatch(context.Background())
			if (rd.async != nil) != tc.wantAsync {
				t.Fatalf("async=%v", rd.async != nil)
			}
		})
	}
}

func TestShutdownDrainsQueueBeforeHub(t *testing.T) {
	slow := &slowDispatcher{delay: 50 * time.Millisecond}
	rd := &RealtimeDeps{Enabled: true}
	rd.async = newTestAsync(slow, nil, 1, 16)
	rd.Dispatcher = rd.async
	var deliveredAtHubDrain int32 = -1
	rd.onHubDrain = func() { deliveredAtHubDrain = slow.deliver.Load() }
	for i := range 4 {
		rd.Dispatcher.Dispatch(context.Background(), []domain.Captured{{Seq: int64(i), Kind: 'I', Table: "t"}}, nil)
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

func TestEmptyCommitStillSweepsInAsyncMode(t *testing.T) {
	var sweeps atomic.Int32
	rd := &RealtimeDeps{Enabled: true, DispatchTimeout: time.Second, sweeper: func(context.Context) { sweeps.Add(1) }}
	rd.async = newTestAsync(&slowDispatcher{}, rd.maybeSweep, 1, 4)
	rd.Dispatcher = rd.async
	t.Cleanup(func() { rd.closeDispatch(context.Background()) })
	commitCase(t, rd, &fakeTx{log: new([]string)}, true, "")
	if sweeps.Load() != 1 {
		t.Fatalf("sweeps=%d", sweeps.Load())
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
	rd.Dispatcher.Dispatch(context.Background(), row, nil)
	deadline := time.Now().Add(5 * time.Second)
	for slow.entered.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("worker never took the first job")
		}
		time.Sleep(time.Millisecond)
	}
	rd.Dispatcher.Dispatch(context.Background(), row, nil)
	go rd.Dispatcher.Dispatch(context.Background(), row, nil) // blocks on the full shard
	for {
		var sb strings.Builder
		m.WriteProm(&sb)
		if strings.Contains(sb.String(), "instancez_realtime_dispatch_queued 2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("third enqueuer never reached the full queue")
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := (&Server{realtime: rd, httpServer: &nethttp.Server{}}).Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if took := time.Since(start); took >= 2*time.Second-100*time.Millisecond {
		t.Fatalf("shutdown took %s, dispatch drain must stop at half the budget", took)
	}
}
