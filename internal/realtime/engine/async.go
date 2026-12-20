package engine

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const dropLogGap = time.Minute

type asyncJob struct {
	ctx  context.Context
	rows []domain.Captured
	gens []domain.Gen
}

// AsyncDispatcher runs dispatch on sharded serial workers so a table's jobs keep enqueue order.
type AsyncDispatcher struct {
	next    domain.Dispatcher
	after   func(context.Context)
	timeout time.Duration
	logger  *slog.Logger
	metrics *realtime.Metrics

	mu     sync.RWMutex
	closed bool
	shards []chan asyncJob
	wg     sync.WaitGroup
	done   chan struct{}
	quit   chan struct{}
	quitOn sync.Once

	lastDropLog atomic.Int64
}

func NewAsyncDispatcher(next domain.Dispatcher, after func(context.Context), workers, queue int, timeout time.Duration, logger *slog.Logger, metrics *realtime.Metrics) *AsyncDispatcher {
	workers = max(1, workers)
	perShard := max(1, (queue+workers-1)/workers)
	a := &AsyncDispatcher{
		next: next, after: after, timeout: timeout, logger: logger, metrics: metrics,
		shards: make([]chan asyncJob, workers), done: make(chan struct{}), quit: make(chan struct{}),
	}
	for i := range a.shards {
		a.shards[i] = make(chan asyncJob, perShard)
		a.wg.Add(1)
		go a.work(a.shards[i])
	}
	return a
}

// Dispatch enqueues the job; a full shard blocks until ctx ends, then drops. After Close, or when Close interrupts the wait, it runs inline.
func (a *AsyncDispatcher) Dispatch(ctx context.Context, rows []domain.Captured, gens []domain.Gen) {
	if len(rows) == 0 {
		return
	}
	if !a.enqueue(ctx, rows, gens) {
		a.next.Dispatch(ctx, rows, gens)
	}
}

// enqueue reports false when the caller must dispatch inline.
func (a *AsyncDispatcher) enqueue(ctx context.Context, rows []domain.Captured, gens []domain.Gen) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return false
	}
	job := asyncJob{ctx: context.WithoutCancel(ctx), rows: rows, gens: gens}
	shard := a.shards[shardOf(rows, len(a.shards))]
	a.metrics.Gauge("instancez_realtime_dispatch_queued", 1)
	select {
	case shard <- job:
		return true
	default:
	}
	select {
	case shard <- job:
	case <-ctx.Done():
		a.metrics.Gauge("instancez_realtime_dispatch_queued", -1)
		a.metrics.Inc("instancez_realtime_dispatch_dropped_total")
		a.warnDropped(len(rows))
	case <-a.quit:
		a.metrics.Gauge("instancez_realtime_dispatch_queued", -1)
		return false
	}
	return true
}

// Close stops intake (releasing blocked enqueuers, which drop), lets the workers drain the queues, and waits for them or ctx.
func (a *AsyncDispatcher) Close(ctx context.Context) error {
	a.quitOn.Do(func() { close(a.quit) })
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		for _, ch := range a.shards {
			close(ch)
		}
		go func() { a.wg.Wait(); close(a.done) }()
	}
	a.mu.Unlock()
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *AsyncDispatcher) work(ch <-chan asyncJob) {
	defer a.wg.Done()
	for job := range ch {
		a.metrics.Gauge("instancez_realtime_dispatch_queued", -1)
		a.run(func(ctx context.Context) { a.next.Dispatch(ctx, job.rows, job.gens) }, job.ctx)
		if a.after != nil {
			a.run(a.after, job.ctx)
		}
	}
}

func (a *AsyncDispatcher) run(fn func(context.Context), parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, a.timeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("realtime dispatch panic", "panic", r)
		}
	}()
	fn(ctx)
}

func (a *AsyncDispatcher) warnDropped(rows int) {
	if realtime.LogEvery(&a.lastDropLog, dropLogGap) {
		a.logger.Warn("realtime dispatch queue is full, dropping changes", "rows", rows)
	}
}

// shardOf keys on the first non-broadcast row's table, else the first broadcast's topic.
func shardOf(rows []domain.Captured, n int) int {
	if n <= 1 || len(rows) == 0 {
		return 0
	}
	key := ""
	for _, r := range rows {
		if r.Kind != 'B' {
			key = r.Schema + "." + r.Table
			break
		}
		if key == "" {
			var s struct {
				Topic string `json:"topic"`
			}
			_ = json.Unmarshal(r.New, &s)
			key = "topic:" + s.Topic
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(n))
}
