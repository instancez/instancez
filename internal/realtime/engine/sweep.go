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
func (sw *sweeper) due(last *time.Time, every time.Duration) bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	now := sw.d.Now()
	if !last.IsZero() && now.Sub(*last) < every {
		return false
	}
	*last = now
	return true
}

func (sw *sweeper) maybeSweep(ctx context.Context, host string) {
	if sw.due(&sw.lastSweep, sw.d.SweepEvery) {
		sw.sweep(withHost(ctx, host), "")
	}
}

func (sw *sweeper) runSweeper(ctx context.Context) {
	t := time.NewTicker(sw.d.SweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sw.sweep(ctx, "")
			sw.maybeMaintain(ctx)
		}
	}
}

func (sw *sweeper) maybeMaintain(ctx context.Context) {
	if !sw.due(&sw.lastMaintain, maintainEvery) {
		return
	}
	err := sw.withTx(ctx, serviceSession, func(tx domain.Tx) error {
		_, err := tx.Exec(ctx, sqlMaintain)
		return err
	})
	if err != nil {
		sw.d.Logger.Warn("realtime maintain failed", "host", hostOf(ctx), "err", err)
	}
}

// sweep returns how many rows it reaped.
func (sw *sweeper) sweep(ctx context.Context, callerGW string) int {
	n, err := sw.reap(ctx, callerGW, reapQuery{sql: sqlDeadRows, rest: []any{""}})
	if err != nil {
		sw.d.Logger.Warn("realtime sweep failed", "host", hostOf(ctx), "err", err)
	}
	rows, err := sw.query(ctx, sqlExpireGateways)
	if err != nil {
		sw.d.Logger.Warn("realtime gateway expiry failed", "host", hostOf(ctx), "err", err)
		return n
	}
	if len(rows) == 0 {
		return n
	}
	sw.d.Metrics.Add("instancez_realtime_gateway_leases_expired_total", int64(len(rows)))
	sw.mu.Lock()
	for _, r := range rows {
		delete(sw.boots, str(r["id"]))
	}
	sw.mu.Unlock()
	return n
}

// noteBoot sweeps a gateway's older-boot rows the first time this process sees a newer boot.
func (sw *sweeper) noteBoot(ctx context.Context, gw realtime.GatewayRef) {
	sw.mu.Lock()
	prev, seen := sw.boots[gw.ID]
	if gw.ID == "" || (seen && prev >= gw.Boot) {
		sw.mu.Unlock()
		return
	}
	sw.boots[gw.ID] = gw.Boot
	sw.mu.Unlock()
	if _, err := sw.reap(ctx, gw.ID, reapQuery{sql: sqlDeadRows, rest: []any{gw.ID}}); err != nil {
		sw.d.Logger.Warn("boot change sweep failed", "host", hostOf(ctx), "gateway", gw.ID, "err", err)
	}
}

// reap deletes rows the query selects, in batches, until none are left or the budget is used.
func (sw *sweeper) reap(ctx context.Context, callerGW string, q reapQuery) (int, error) {
	deadline := sw.d.Now().Add(sweepBudget)
	total := 0
	for {
		cand, err := sw.query(ctx, q.sql, q.args([]string{}, []string{})...)
		if err != nil || len(cand) == 0 {
			return total, err
		}
		n, err := sw.reapBatch(ctx, callerGW, q, cand)
		total += n
		if err != nil || n == 0 || !sw.d.Now().Before(deadline) {
			return total, err
		}
	}
}

func (q reapQuery) args(conns, topics []string) []any {
	return append([]any{conns, topics}, q.rest...)
}

func (sw *sweeper) reapBatch(ctx context.Context, callerGW string, q reapQuery, cand []map[string]any) (int, error) {
	conns := make([]string, len(cand))
	topics := make([]string, len(cand))
	seen := map[topicKey]bool{}
	var keys []topicKey
	for i, r := range cand {
		conns[i], topics[i] = str(r["conn_id"]), str(r["topic"])
		k := topicKey{Topic: topics[i], Private: boolean(r["private"])}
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
		cur     map[topicKey][]gateway
	)
	err := sw.withTopicLock(ctx, keys, func(tx domain.Tx) error {
		rows, err := tx.Query(ctx, q.sql, q.args(conns, topics)...)
		if err != nil {
			return err
		}
		dc, dt := make([]string, len(rows)), make([]string, len(rows))
		for i, r := range rows {
			dc[i], dt[i] = str(r["conn_id"]), str(r["topic"])
		}
		gone, err := sw.deletePairs(ctx, tx, dc, dt)
		if err != nil {
			return err
		}
		deleted = len(gone)
		outs = sw.onLeave(ctx, tx, gone)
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
	sw.r.sendFanout(ctx, callerGW, changes)
	sw.r.deliver(ctx, outs)
	return deleted, nil
}

func (sw *sweeper) markSwept() {
	sw.mu.Lock()
	sw.lastSweep = sw.d.Now()
	sw.mu.Unlock()
}
