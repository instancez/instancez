package engine

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const dropLogGap = time.Minute

type asyncJob struct {
	ctx  context.Context
	host string
	rows []domain.Captured
	gens []domain.Gen
}

// AsyncDispatcher runs dispatch on sharded serial workers so a table's jobs keep enqueue order; a worker folds queued jobs into one dispatch of up to batch rows.
type AsyncDispatcher struct {
	next    domain.Dispatcher
	after   func(context.Context, string)
	timeout time.Duration
	batch   int
	limit   func() int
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

// AsyncOptions tune the dispatcher; Workers, Queue and Batch are clamped to at least 1.
type AsyncOptions struct {
	Workers, Queue, Batch int
	Limit                 func() int
	Timeout               time.Duration
	After                 func(context.Context, string) // set only when sweeps run inline (Lambda)
	Logger                *slog.Logger
	Metrics               *realtime.Metrics
}

func NewAsyncDispatcher(next domain.Dispatcher, o AsyncOptions) *AsyncDispatcher {
	workers := max(1, o.Workers)
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Metrics == nil {
		o.Metrics = realtime.NewMetrics()
	}
	perShard := max(1, (o.Queue+workers-1)/workers)
	a := &AsyncDispatcher{
		next: next, after: o.After, timeout: o.Timeout, batch: max(1, o.Batch), limit: o.Limit, logger: o.Logger, metrics: o.Metrics,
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
func (a *AsyncDispatcher) Dispatch(ctx context.Context, host string, rows []domain.Captured, gens []domain.Gen) {
	if len(rows) == 0 {
		return
	}
	if !a.enqueue(ctx, host, rows, gens) {
		a.next.Dispatch(ctx, host, rows, gens)
	}
}

// enqueue reports false when the caller must dispatch inline.
func (a *AsyncDispatcher) enqueue(ctx context.Context, host string, rows []domain.Captured, gens []domain.Gen) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return false
	}
	job := asyncJob{ctx: context.WithoutCancel(ctx), host: host, rows: rows, gens: gens}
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

// Close stops intake (releasing blocked enqueuers, which dispatch inline), lets the workers drain the queues, and waits for them or ctx.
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
	var held *asyncJob
	for {
		var first asyncJob
		if held != nil {
			first = *held
		} else {
			j, ok := <-ch
			if !ok {
				return
			}
			a.metrics.Gauge("instancez_realtime_dispatch_queued", -1)
			first = j
		}
		var parts []asyncJob
		parts, held = a.coalesce(ch, first)
		job := mergeJobs(parts)
		if !a.run(func(ctx context.Context) { a.next.Dispatch(ctx, job.host, job.rows, job.gens) }, job.ctx) && len(parts) > 1 {
			// a re-run can redeliver rows sent before a late panic
			for _, p := range parts {
				a.run(func(ctx context.Context) { a.next.Dispatch(ctx, p.host, p.rows, p.gens) }, p.ctx)
			}
		}
		if a.after != nil {
			a.run(func(ctx context.Context) { a.after(ctx, job.host) }, job.ctx)
		}
	}
}

// coalesce folds already-queued jobs into first in order; a job for another host, past the row cap, or that must run alone is returned to head the next batch.
// ponytail: a policy error or timeout drops the merged batch fail-closed; set INSTANCEZ_REALTIME_DISPATCH_BATCH=1 to isolate.
func (a *AsyncDispatcher) coalesce(ch <-chan asyncJob, first asyncJob) ([]asyncJob, *asyncJob) {
	parts := []asyncJob{first}
	if a.solo(first.rows) {
		return parts, nil
	}
	rows := len(first.rows)
	for {
		select {
		case j, ok := <-ch:
			if !ok {
				return parts, nil
			}
			a.metrics.Gauge("instancez_realtime_dispatch_queued", -1)
			if j.host != first.host || rows+len(j.rows) > a.batch || a.solo(j.rows) {
				return parts, &j
			}
			rows += len(j.rows)
			parts = append(parts, j)
		default:
			return parts, nil
		}
	}
}

// solo reports jobs that keep their own dispatch so broadcasts and too-many pushes cannot overtake other changes.
func (a *AsyncDispatcher) solo(rows []domain.Captured) bool {
	limit := 0
	if a.limit != nil {
		limit = a.limit()
	}
	for _, r := range rows {
		if r.Kind == 'B' || r.Kind == 'X' || (limit > 0 && r.Total > limit) {
			return true
		}
	}
	return false
}

func mergeJobs(parts []asyncJob) asyncJob {
	if len(parts) == 1 {
		return parts[0]
	}
	out := asyncJob{ctx: parts[0].ctx, host: parts[0].host}
	for _, p := range parts {
		out.rows = append(out.rows, p.rows...)
		for _, g := range p.gens {
			if !slices.Contains(out.gens, g) {
				out.gens = append(out.gens, g)
			}
		}
	}
	return out
}

// run reports false when fn panicked.
func (a *AsyncDispatcher) run(fn func(context.Context), parent context.Context) (ok bool) {
	ctx, cancel := context.WithTimeout(parent, a.timeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("realtime dispatch panic", "panic", r)
			ok = false
		}
	}()
	fn(ctx)
	return true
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
