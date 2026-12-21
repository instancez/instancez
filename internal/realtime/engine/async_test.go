package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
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
	calls   [][]int64
	hosts   []string
	total   int
	block   chan struct{}
	started chan struct{}
	panicOn int64
}

func newAsyncRec() *asyncRec { return &asyncRec{seen: map[string][]int64{}} }

func (r *asyncRec) Dispatch(_ context.Context, host string, rows []domain.Captured, _ []domain.Gen) {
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
	var call []int64
	for _, row := range rows {
		k := row.Schema + "." + row.Table
		r.seen[k] = append(r.seen[k], row.Seq)
		call = append(call, row.Seq)
		r.total++
	}
	r.calls = append(r.calls, call)
	r.hosts = append(r.hosts, host)
}

func (r *asyncRec) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

func asyncRow(table string, seq int64) []domain.Captured {
	return []domain.Captured{{Kind: 'I', Schema: "public", Table: table, Seq: seq}}
}

func newAsync(t *testing.T, next domain.Dispatcher, after func(context.Context, string), workers, queue int, to time.Duration) (*AsyncDispatcher, *realtime.Metrics) {
	t.Helper()
	return newAsyncBatch(t, next, after, workers, queue, 500, to)
}

func newAsyncBatch(t *testing.T, next domain.Dispatcher, after func(context.Context, string), workers, queue, batch int, to time.Duration) (*AsyncDispatcher, *realtime.Metrics) {
	t.Helper()
	m := realtime.NewMetrics()
	a := NewAsyncDispatcher(next, AsyncOptions{Workers: workers, Queue: queue, Batch: batch, Limit: func() int { return 1000 }, Timeout: to, After: after, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: m})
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
		a.Dispatch(context.Background(), "", asyncRow(tbl, i), nil)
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
	var release sync.Once
	unblock := func() { release.Do(func() { close(r.block) }) }
	t.Cleanup(unblock)
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
	<-r.started
	a.Dispatch(context.Background(), "", asyncRow("a", 2), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { a.Dispatch(ctx, "", asyncRow("a", 3), nil); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch ignored the ctx deadline")
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_dropped_total 1") {
		t.Fatalf("no drop counted:\n%s", metricsText(m))
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 1") {
		t.Fatalf("drop must leave queued at 1:\n%s", metricsText(m))
	}
	unblock()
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
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
	<-r.started
	a.Dispatch(context.Background(), "", asyncRow("a", 2), nil)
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
		a.Dispatch(context.Background(), "", asyncRow(fmt.Sprintf("t%d", i%7), i), nil)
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
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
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
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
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
				a.Dispatch(context.Background(), "", asyncRow("a", int64(g*100+i+1)), nil)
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
	a, _ := newAsync(t, r, func(context.Context, string) { calls++ }, 1, 1, time.Second)
	a.Dispatch(context.Background(), "", nil, nil)
	a.Dispatch(context.Background(), "", []domain.Captured{}, nil)
	closeOK(t, a)
	if r.count() != 0 || calls != 0 {
		t.Fatalf("delivered=%d after=%d", r.count(), calls)
	}
}

func TestAsyncDispatchQueueSmallerThanWorkers(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 4, 1, time.Second)
	for i := int64(1); i <= 20; i++ {
		a.Dispatch(context.Background(), "", asyncRow(fmt.Sprintf("t%d", i), i), nil)
	}
	closeOK(t, a)
	if r.count() != 20 {
		t.Fatalf("delivered %d", r.count())
	}
}

func TestAsyncDispatchRecoversPanic(t *testing.T) {
	r := newAsyncRec()
	r.panicOn = 2
	r.block = make(chan struct{})
	r.started = make(chan struct{}, 1)
	a, _ := newAsync(t, r, nil, 1, 8, time.Second)
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
	<-r.started
	for i := int64(2); i <= 5; i++ {
		a.Dispatch(context.Background(), "", asyncRow("a", i), nil)
	}
	close(r.block)
	closeOK(t, a)
	if got := fmt.Sprint(r.seen["public.a"]); got != "[1 3 4 5]" {
		t.Fatalf("delivered %v: only the panicking job may be lost", got)
	}
}

func TestAsyncDispatchPanicInSingleJobIsContained(t *testing.T) {
	r := newAsyncRec()
	r.panicOn = 1
	a, _ := newAsyncBatch(t, r, nil, 1, 4, 1, time.Second)
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
	a.Dispatch(context.Background(), "", asyncRow("a", 2), nil)
	closeOK(t, a)
	if got := r.seen["public.a"]; len(got) != 1 || got[0] != 2 {
		t.Fatalf("delivered %v", got)
	}
}

func TestAsyncDispatchBoundariesRunAlone(t *testing.T) {
	a, r, m := blockedAsync(t, nil, 500)
	over := asyncRow("a", 4)
	over[0].Total = 1001
	bc := []domain.Captured{{Kind: 'B', Seq: 5, Table: "a", New: []byte(`{"topic":"x"}`)}}
	marker := []domain.Captured{{Kind: 'X', Seq: 7, Table: "a", Total: 1001}}
	for _, rows := range [][]domain.Captured{asyncRow("a", 2), asyncRow("a", 3), over, bc, asyncRow("a", 6), marker, asyncRow("a", 8)} {
		a.Dispatch(context.Background(), "", rows, nil)
	}
	close(r.block)
	closeOK(t, a)
	if got := fmt.Sprint(r.calls); got != "[[1] [2 3] [4] [5] [6] [7] [8]]" {
		t.Fatalf("calls %v", got)
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 0") {
		t.Fatalf("gauge unbalanced:\n%s", metricsText(m))
	}
}

func TestAsyncDispatchRunsAfterHook(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	a, _ := newAsyncBatch(t, newAsyncRec(), func(_ context.Context, host string) { mu.Lock(); hosts = append(hosts, host); mu.Unlock() }, 2, 8, 1, time.Second)
	for i := int64(1); i <= 5; i++ {
		a.Dispatch(context.Background(), "h1", asyncRow("a", i), nil)
	}
	closeOK(t, a)
	if want := []string{"h1", "h1", "h1", "h1", "h1"}; !slices.Equal(hosts, want) {
		t.Fatalf("after hosts = %v, want %v", hosts, want)
	}
}

func TestAsyncDispatchJobOutlivesCallerCancel(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsync(t, r, nil, 1, 4, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	a.Dispatch(ctx, "", asyncRow("a", 1), nil)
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
		a.Dispatch(context.Background(), "", rows, nil)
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
	calls := new(atomic.Int32)
	m := realtime.NewMetrics()
	a := NewAsyncDispatcher(blockingDispatcher{block, inline, calls}, AsyncOptions{Workers: 1, Queue: 1, Batch: 500, Timeout: time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: m})
	row := []domain.Captured{{Seq: 1, Kind: 'I', Table: "t"}}
	a.Dispatch(context.Background(), "", row, nil)
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	a.Dispatch(context.Background(), "", row, nil)
	go func() { a.Dispatch(context.Background(), "", row, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 2") {
		if time.Now().After(deadline) {
			t.Fatal("third enqueuer never reached the full queue")
		}
		time.Sleep(time.Millisecond)
	}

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

func (b blockingDispatcher) Dispatch(context.Context, string, []domain.Captured, []domain.Gen) {
	if b.calls.Add(1) == 2 {
		close(b.inline)
	}
	<-b.block
}

func blockedAsync(t *testing.T, after func(context.Context, string), batch int) (*AsyncDispatcher, *asyncRec, *realtime.Metrics) {
	t.Helper()
	r := newAsyncRec()
	r.block = make(chan struct{})
	r.started = make(chan struct{}, 1)
	a, m := newAsyncBatch(t, r, after, 1, 64, batch, time.Second)
	a.Dispatch(context.Background(), "", asyncRow("a", 1), nil)
	<-r.started
	return a, r, m
}

func TestAsyncDispatchCoalescesQueuedJobsInOrder(t *testing.T) {
	a, r, m := blockedAsync(t, nil, 500)
	for i := int64(2); i <= 10; i++ {
		a.Dispatch(context.Background(), "", asyncRow("a", i), nil)
	}
	close(r.block)
	closeOK(t, a)
	if len(r.calls) != 2 || len(r.calls[0]) != 1 || fmt.Sprint(r.calls[1]) != "[2 3 4 5 6 7 8 9 10]" {
		t.Fatalf("calls %v", r.calls)
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 0") {
		t.Fatalf("gauge unbalanced:\n%s", metricsText(m))
	}
}

func TestAsyncDispatchBatchCapSplits(t *testing.T) {
	a, r, m := blockedAsync(t, nil, 3)
	for i := int64(2); i <= 9; i++ {
		a.Dispatch(context.Background(), "", asyncRow("a", i), nil)
	}
	close(r.block)
	closeOK(t, a)
	want := "[[1] [2 3 4] [5 6 7] [8 9]]"
	if fmt.Sprint(r.calls) != want {
		t.Fatalf("calls %v, want %s", r.calls, want)
	}
	if !strings.Contains(metricsText(m), "instancez_realtime_dispatch_queued 0") {
		t.Fatalf("gauge unbalanced after splits:\n%s", metricsText(m))
	}
}

func TestAsyncDispatchOversizedJobIsNotSplit(t *testing.T) {
	a, r, _ := blockedAsync(t, nil, 2)
	big := []domain.Captured{asyncRow("a", 2)[0], asyncRow("a", 3)[0], asyncRow("a", 4)[0]}
	a.Dispatch(context.Background(), "", big, nil)
	a.Dispatch(context.Background(), "", asyncRow("a", 5), nil)
	close(r.block)
	closeOK(t, a)
	if fmt.Sprint(r.calls) != "[[1] [2 3 4] [5]]" {
		t.Fatalf("calls %v", r.calls)
	}
}

func TestAsyncDispatchBatchesKeepPerTableOrder(t *testing.T) {
	r := newAsyncRec()
	a, _ := newAsyncBatch(t, r, nil, 4, 4096, 7, time.Second)
	for i := int64(1); i <= 500; i++ {
		a.Dispatch(context.Background(), "", asyncRow(fmt.Sprintf("t%d", i%3), i), nil)
	}
	closeOK(t, a)
	for tbl, seqs := range r.seen {
		for i := 1; i < len(seqs); i++ {
			if seqs[i] <= seqs[i-1] {
				t.Fatalf("%s out of order: %v", tbl, seqs)
			}
		}
	}
	for _, c := range r.calls {
		if len(c) > 7 {
			t.Fatalf("batch of %d rows passes the cap", len(c))
		}
	}
	if r.total != 500 {
		t.Fatalf("delivered %d", r.total)
	}
}

func TestAsyncDispatchAfterHookRunsOncePerBatch(t *testing.T) {
	var calls atomic.Int32
	a, r, _ := blockedAsync(t, func(context.Context, string) { calls.Add(1) }, 500)
	for i := int64(2); i <= 6; i++ {
		a.Dispatch(context.Background(), "", asyncRow("a", i), nil)
	}
	close(r.block)
	closeOK(t, a)
	if int(calls.Load()) != len(r.calls) || len(r.calls) != 2 {
		t.Fatalf("after=%d dispatches=%d", calls.Load(), len(r.calls))
	}
}

func TestMergeDedupesGensAndKeepsFirstCtx(t *testing.T) {
	type key struct{}
	c1 := context.WithValue(context.Background(), key{}, 1)
	c2 := context.WithValue(context.Background(), key{}, 2)
	g1, g2 := domain.Gen{Schema: "public", Table: "a", Gen: 3}, domain.Gen{Schema: "public", Table: "a", Gen: 4}
	out := mergeJobs([]asyncJob{
		{ctx: c1, rows: asyncRow("a", 1), gens: []domain.Gen{g1}},
		{ctx: c2, rows: asyncRow("a", 2), gens: []domain.Gen{g1, g2}},
		{ctx: c2, rows: asyncRow("a", 3)},
	})
	if len(out.rows) != 3 || len(out.gens) != 2 || out.ctx.Value(key{}) != 1 {
		t.Fatalf("%+v", out)
	}
}

func TestMergeDoesNotMutateCallerRows(t *testing.T) {
	rows := make([]domain.Captured, 1, 8)
	rows[0] = asyncRow("a", 1)[0]
	spare := rows[:2]
	out := mergeJobs([]asyncJob{{rows: rows}, {rows: asyncRow("a", 2)}})
	if len(out.rows) != 2 || spare[1].Seq != 0 {
		t.Fatalf("caller backing array written: %+v", spare)
	}
}

func TestNewAsyncDispatcherOptions(t *testing.T) {
	a := NewAsyncDispatcher(blockingDispatcher{}, AsyncOptions{})
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	if len(a.shards) != 1 || cap(a.shards[0]) < 1 || a.batch < 1 {
		t.Fatalf("shards=%d cap=%d batch=%d", len(a.shards), cap(a.shards[0]), a.batch)
	}
	if a.after != nil || a.logger == nil || a.metrics == nil {
		t.Fatal("nil After must stay nil and logger and metrics default")
	}
}

func TestCoalesceKeepsHostsApart(t *testing.T) {
	r := newAsyncRec()
	r.block = make(chan struct{})
	r.started = make(chan struct{}, 1)
	a, _ := newAsync(t, r, nil, 1, 16, time.Second)
	a.Dispatch(context.Background(), "h0", asyncRow("a", 0), nil)
	<-r.started
	a.Dispatch(context.Background(), "h1", asyncRow("a", 1), nil)
	a.Dispatch(context.Background(), "h1", asyncRow("a", 2), nil)
	a.Dispatch(context.Background(), "h2", asyncRow("a", 3), nil)
	close(r.block)
	closeOK(t, a)
	r.mu.Lock()
	defer r.mu.Unlock()
	if got := fmt.Sprint(r.hosts, r.calls); got != "[h0 h1 h2] [[0] [1 2] [3]]" {
		t.Fatalf("hosts/calls = %s", got)
	}
}
