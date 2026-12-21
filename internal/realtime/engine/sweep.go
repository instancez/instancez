package engine

import (
	"context"
	"sync"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	sweepBudget   = 2 * time.Second
	maintainEvery = time.Hour
	// reapMaxTopics bounds advisory locks held by one reap transaction.
	reapMaxTopics = 500
)

// sweeper reaps dead gateways' rows and runs periodic maintenance.
type sweeper struct {
	*core
	r *router

	mu           sync.Mutex
	lastSweep    time.Time
	lastMaintain time.Time
	boots        map[string]string
}

// reapQuery selects candidate rows; $1 and $2 are reserved for the (conn, topic) re-check filter.
type reapQuery struct {
	sql  string
	rest []any
}

// due reports whether last is older than every, and stamps it.
func (e *sweeper) due(last *time.Time, every time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.d.Now()
	if !last.IsZero() && now.Sub(*last) < every {
		return false
	}
	*last = now
	return true
}

func (e *sweeper) maybeSweep(ctx context.Context, host string) {
	if e.due(&e.lastSweep, e.d.SweepEvery) {
		e.sweep(withHost(ctx, host), "")
	}
}

func (e *sweeper) runSweeper(ctx context.Context) {
	t := time.NewTicker(e.d.SweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.sweep(ctx, "")
			e.maybeMaintain(ctx)
		}
	}
}

func (e *sweeper) maybeMaintain(ctx context.Context) {
	if !e.due(&e.lastMaintain, maintainEvery) {
		return
	}
	err := e.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		_, err := tx.Exec(ctx, sqlMaintain)
		return err
	})
	if err != nil {
		e.d.Logger.Warn("realtime maintain failed", "host", hostOf(ctx), "err", err)
	}
}

// sweep returns how many rows it reaped.
func (e *sweeper) sweep(ctx context.Context, callerGW string) int {
	n, err := e.reap(ctx, callerGW, reapQuery{sql: sqlDeadRows, rest: []any{""}})
	if err != nil {
		e.d.Logger.Warn("realtime sweep failed", "host", hostOf(ctx), "err", err)
	}
	rows, err := e.query(ctx, sqlExpireGateways)
	if err != nil {
		e.d.Logger.Warn("realtime gateway expiry failed", "host", hostOf(ctx), "err", err)
		return n
	}
	if len(rows) == 0 {
		return n
	}
	e.d.Metrics.Add("instancez_realtime_gateway_leases_expired_total", int64(len(rows)))
	e.mu.Lock()
	for _, r := range rows {
		delete(e.boots, str(r["id"]))
	}
	e.mu.Unlock()
	return n
}

// noteBoot sweeps a gateway's older-boot rows the first time this process sees a newer boot.
func (e *sweeper) noteBoot(ctx context.Context, gw realtime.GatewayRef) {
	e.mu.Lock()
	prev, seen := e.boots[gw.ID]
	if gw.ID == "" || (seen && prev >= gw.Boot) {
		e.mu.Unlock()
		return
	}
	e.boots[gw.ID] = gw.Boot
	e.mu.Unlock()
	if _, err := e.reap(ctx, gw.ID, reapQuery{sql: sqlDeadRows, rest: []any{gw.ID}}); err != nil {
		e.d.Logger.Warn("boot change sweep failed", "host", hostOf(ctx), "gateway", gw.ID, "err", err)
	}
}

// reap deletes rows the query selects, in batches, until none are left or the budget is used.
func (e *sweeper) reap(ctx context.Context, callerGW string, q reapQuery) (int, error) {
	deadline := e.d.Now().Add(sweepBudget)
	total := 0
	for {
		cand, err := e.query(ctx, q.sql, q.args([]string{}, []string{})...)
		if err != nil || len(cand) == 0 {
			return total, err
		}
		n, err := e.reapBatch(ctx, callerGW, q, cand)
		total += n
		if err != nil || n == 0 || !e.d.Now().Before(deadline) {
			return total, err
		}
	}
}

func (q reapQuery) args(conns, topics []string) []any {
	return append([]any{conns, topics}, q.rest...)
}

func (e *sweeper) reapBatch(ctx context.Context, callerGW string, q reapQuery, cand []map[string]any) (int, error) {
	conns := make([]string, len(cand))
	topics := make([]string, len(cand))
	seen := map[TopicKey]bool{}
	var keys []TopicKey
	for i, r := range cand {
		conns[i], topics[i] = str(r["conn_id"]), str(r["topic"])
		k := TopicKey{Topic: topics[i], Private: boolean(r["private"])}
		if !seen[k] {
			if len(keys) == reapMaxTopics {
				conns, topics = conns[:i], topics[:i]
				break
			}
			seen[k] = true
			keys = append(keys, k)
		}
	}
	var (
		outs    []realtime.Outbound
		deleted int
		cur     map[TopicKey][]gateway
	)
	err := e.WithTopicLock(ctx, keys, func(tx domain.Tx) error {
		rows, err := tx.Query(ctx, q.sql, q.args(conns, topics)...)
		if err != nil {
			return err
		}
		dc, dt := make([]string, len(rows)), make([]string, len(rows))
		for i, r := range rows {
			dc[i], dt[i] = str(r["conn_id"]), str(r["topic"])
		}
		gone, err := e.deletePairs(ctx, tx, dc, dt)
		if err != nil {
			return err
		}
		deleted = len(gone)
		outs = e.onLeave(ctx, tx, gone)
		cur, err = liveGateways(ctx, tx, keys)
		return err
	})
	if err != nil {
		return 0, err
	}
	var changes []fanoutChange
	for _, k := range keys {
		if g := cur[k]; len(g) > 0 {
			changes = append(changes, fanoutChange{key: k, mode: fanoutMode(len(g)), gws: g})
		}
	}
	e.r.sendFanout(ctx, callerGW, changes)
	e.r.deliver(ctx, outs)
	return deleted, nil
}

func (e *sweeper) markSwept() {
	e.mu.Lock()
	e.lastSweep = e.d.Now()
	e.mu.Unlock()
}
