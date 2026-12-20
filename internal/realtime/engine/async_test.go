package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

type asyncRec struct {
	mu      sync.Mutex
	seen    map[string][]int64
	total   int
	block   chan struct{}
	started chan struct{}
	panicOn int64
}

func newAsyncRec() *asyncRec { return &asyncRec{seen: map[string][]int64{}} }

func (r *asyncRec) Dispatch(_ context.Context, rows []domain.Captured, _ []domain.Gen) {
	if r.started != nil {
		select {
		case r.started <- struct{}{}:
		default:
		}
	}
	if r.block != nil {
		<-r.block
	}
	if r.panicOn != 0 && rows[0].Seq == r.panicOn {
		panic("boom")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := rows[0].Schema + "." + rows[0].Table
	r.seen[k] = append(r.seen[k], rows[0].Seq)
	r.total++
}

func (r *asyncRec) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

func asyncRow(table string, seq int64) []domain.Captured {
	return []domain.Captured{{Kind: 'I', Schema: "public", Table: table, Seq: seq}}
}

func newAsync(t *testing.T, next domain.Dispatcher, after func(context.Context), workers, queue int, to time.Duration) (*AsyncDispatcher, *realtime.Metrics) {
	t.Helper()
	m := realtime.NewMetrics()
	a := NewAsyncDispatcher(next, after, workers, queue, to, slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Close(ctx)
	})
	return a, m
}

func metricsText(m *realtime.Metrics) string {
	var sb strings.Builder
	m.WriteProm(&sb)
	return sb.String()
}

func closeOK(t *testing.T, a *AsyncDispatcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncDispatchKeepsTableOrder(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 4096, time.Second)
	for i := int64(1); i <= 200; i++ {
		tbl := "a"
		if i%2 == 0 {
			tbl = "b"
		}
		a.Dispatch(context.Background(), asyncRow(tbl, i), nil)
	}
	closeOK(t, a)
	for tbl, seqs := range r.seen {
		for i := 1; i < len(seqs); i++ {
			if seqs[i] <= seqs[i-1] {
				t.Fatalf("%s out of order: %v", tbl, seqs)
			}
		}
	}
	if r.total != 200 {
		t.Fatalf("delivered %d", r.total)
	}
}

func TestAsyncDispatchFullBlocksThenDrops(t *testing.T) {
	r := newAsyncRec()
	r.block = make(chan struct{})
	r.started = make(chan struct{}, 1)
	a, m := newAsync(t, r, nil, 1, 1, time.Second)
	a.Dispatch(context.Background(), asyncRow("a", 1), nil)
	<-r.started
	a.Dispatch(context.Background(), asyncRow("a", 2), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	a.Dispatch(ctx, asyncRow("a", 3), nil)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("dispatch blocked too long")
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_dropped_total 1") {
		t.Fatalf("no drop counted:\n%s", metricsText(m))
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 1") {
		t.Fatalf("drop must leave queued at 1:\n%s", metricsText(m))
	}
	close(r.block)
	closeOK(t, a)
	if got := r.seen["public.a"]; len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("delivered %v", got)
	}
}

func TestAsyncDispatchQueuedGauge(t *testing.T) {
	r := newAsyncRec()
	r.block = make(chan struct{})
	r.started = make(chan struct{}, 1)
	a, m := newAsync(t, r, nil, 1, 4, time.Second)
	a.Dispatch(context.Background(), asyncRow("a", 1), nil)
	<-r.started
	a.Dispatch(context.Background(), asyncRow("a", 2), nil)
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 1") {
		t.Fatalf("want queued 1:\n%s", metricsText(m))
	}
	close(r.block)
	closeOK(t, a)
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 0") {
		t.Fatalf("want queued 0:\n%s", metricsText(m))
	}
}

func TestAsyncDispatchCloseDrains(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 4096, time.Second)
	for i := int64(1); i <= 100; i++ {
		a.Dispatch(context.Background(), asyncRow(fmt.Sprintf("t%d", i%7), i), nil)
	}
	closeOK(t, a)
	if r.count() != 100 {
		t.Fatalf("delivered %d", r.count())
	}
}

func TestAsyncDispatchCloseDeadline(t *testing.T) {
	r := newAsyncRec()
	r.block = make(chan struct{})
	a, _ := newAsync(t, r, nil, 1, 4, time.Second)
	a.Dispatch(context.Background(), asyncRow("a", 1), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := a.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	close(r.block)
}

func TestAsyncDispatchCloseTwice(t *testing.T) {
	a, _ := newAsync(t, newAsyncRec(), nil, 2, 4, time.Second)
	closeOK(t, a)
	closeOK(t, a)
}

func TestAsyncDispatchAfterCloseDispatchesInline(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 2, 4, time.Second)
	closeOK(t, a)
	a.Dispatch(context.Background(), asyncRow("a", 1), nil)
	if r.count() != 1 {
		t.Fatal("not delivered inline")
	}
}

func TestAsyncDispatchRacesClose(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 2, time.Second)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				a.Dispatch(context.Background(), asyncRow("a", int64(g*100+i+1)), nil)
			}
		}()
	}
	time.Sleep(time.Millisecond)
	closeOK(t, a)
	wg.Wait()
	if r.count() != 400 {
		t.Fatalf("delivered %d of 400", r.count())
	}
}

func TestAsyncDispatchEmptyRows(t *testing.T) {
	r := newAsyncRec()
	calls := 0
	a, _ := newAsync(t, r, func(context.Context) { calls++ }, 1, 1, time.Second)
	a.Dispatch(context.Background(), nil, nil)
	a.Dispatch(context.Background(), []domain.Captured{}, nil)
	closeOK(t, a)
	if r.count() != 0 || calls != 0 {
		t.Fatalf("delivered=%d after=%d", r.count(), calls)
	}
}

func TestAsyncDispatchQueueSmallerThanWorkers(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 1, time.Second)
	for i := int64(1); i <= 20; i++ {
		a.Dispatch(context.Background(), asyncRow(fmt.Sprintf("t%d", i), i), nil)
	}
	closeOK(t, a)
	if r.count() != 20 {
		t.Fatalf("delivered %d", r.count())
	}
}

func TestAsyncDispatchRecoversPanic(t *testing.T) {
	r := newAsyncRec()
	r.panicOn = 1
	a, _ := newAsync(t, r, nil, 1, 4, time.Second)
	a.Dispatch(context.Background(), asyncRow("a", 1), nil)
	a.Dispatch(context.Background(), asyncRow("a", 2), nil)
	closeOK(t, a)
	if got := r.seen["public.a"]; len(got) != 1 || got[0] != 2 {
		t.Fatalf("delivered %v", got)
	}
}

func TestAsyncDispatchRunsAfterHook(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	a, _ := newAsync(t, newAsyncRec(), func(context.Context) { mu.Lock(); calls++; mu.Unlock() }, 2, 8, time.Second)
	for i := int64(1); i <= 5; i++ {
		a.Dispatch(context.Background(), asyncRow("a", i), nil)
	}
	closeOK(t, a)
	if calls != 5 {
		t.Fatalf("after called %d times", calls)
	}
}

func TestAsyncDispatchJobOutlivesCallerCancel(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 1, 4, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	a.Dispatch(ctx, asyncRow("a", 1), nil)
	cancel()
	closeOK(t, a)
	if r.count() != 1 {
		t.Fatal("job lost after caller cancel")
	}
}

func TestShardOf(t *testing.T) {
	bc := func(topic string) domain.Captured {
		return domain.Captured{Kind: 'B', New: []byte(`{"topic":"` + topic + `"}`)}
	}
	if shardOf(nil, 4) != 0 || shardOf(asyncRow("a", 1), 1) != 0 || shardOf(asyncRow("a", 1), 0) != 0 {
		t.Fatal("empty rows or n<=1 must map to 0")
	}
	if shardOf(asyncRow("a", 1), 8) != shardOf(asyncRow("a", 2), 8) {
		t.Fatal("same table must map to the same shard")
	}
	seen := map[int]bool{}
	for i := range 64 {
		seen[shardOf([]domain.Captured{bc(fmt.Sprintf("room-%d", i))}, 4)] = true
	}
	if len(seen) < 2 {
		t.Fatal("broadcast topics must spread across shards")
	}
	mixed := append([]domain.Captured{bc("x")}, asyncRow("a", 1)...)
	if shardOf(mixed, 8) != shardOf(asyncRow("a", 1), 8) {
		t.Fatal("first non-broadcast row decides the shard")
	}
	if shardOf([]domain.Captured{{Kind: 'B', New: []byte("not json")}}, 4) != shardOf([]domain.Captured{{Kind: 'B'}}, 4) {
		t.Fatal("unparseable broadcast rows share one key")
	}
}

func TestShardOfMultiTableJobsKeyOnFirstTable(t *testing.T) {
	two := func(first, second string) []domain.Captured {
		return []domain.Captured{asyncRow(first, 1)[0], asyncRow(second, 2)[0]}
	}
	n := 64
	if shardOf(two("a", "b"), n) != shardOf(two("a", "c"), n) || shardOf(two("a", "b"), n) != shardOf(asyncRow("a", 3), n) {
		t.Fatal("jobs with the same first table must share a shard")
	}
	if shardOf(two("b", "a"), n) != shardOf(asyncRow("b", 3), n) {
		t.Fatal("a multi-table job shards by its first table")
	}
}

func TestAsyncDispatchSameFirstTableKeepsOrder(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 4096, time.Second)
	for i := int64(1); i <= 100; i++ {
		rows := []domain.Captured{asyncRow("a", i)[0], asyncRow(fmt.Sprintf("x%d", i%5), i)[0]}
		a.Dispatch(context.Background(), rows, nil)
	}
	closeOK(t, a)
	got := r.seen["public.a"]
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("out of order: %v", got)
		}
	}
}

func TestCloseReleasesBlockedEnqueuerAndHonoursCtx(t *testing.T) {
	block, inline := make(chan struct{}), make(chan struct{})
	defer close(block)
	a := NewAsyncDispatcher(blockingDispatcher{block, inline, new(atomic.Int32)}, nil, 1, 1, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)), realtime.NewMetrics())
	row := []domain.Captured{{Seq: 1, Kind: 'I', Table: "t"}}
	a.Dispatch(context.Background(), row, nil)
	a.Dispatch(context.Background(), row, nil)
	go func() { a.Dispatch(context.Background(), row, nil) }()
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := a.Close(ctx); err != context.DeadlineExceeded {
		t.Fatalf("Close = %v, want deadline exceeded", err)
	}
	select {
	case <-inline:
	case <-time.After(time.Second):
		t.Fatal("blocked enqueuer was not released to dispatch inline")
	}
}

// the worker takes the first call; the second is the released enqueuer dispatching inline.
type blockingDispatcher struct {
	block, inline chan struct{}
	calls         *atomic.Int32
}

func (b blockingDispatcher) Dispatch(context.Context, []domain.Captured, []domain.Gen) {
	if b.calls.Add(1) == 2 {
		close(b.inline)
	}
	<-b.block
}
