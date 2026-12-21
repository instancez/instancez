package engine

import (
	"context"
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

// reapQuery selects candidate rows; $1 and $2 are reserved for the (conn, topic) re-check filter.
type reapQuery struct {
	sql  string
	rest []any
}

// due reports whether last is older than every, and stamps it.
func (e *Engine) due(last *time.Time, every time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.d.Now()
	if !last.IsZero() && now.Sub(*last) < every {
		return false
	}
	*last = now
	return true
}

// MaybeSweep sweeps dead gateways' rows at most every SweepEvery per process, inside the caller's request.
func (e *Engine) MaybeSweep(ctx context.Context, host string) {
	if e.due(&e.lastSweep, e.d.SweepEvery) {
		e.sweep(withHost(ctx, host), "")
	}
}

// RunSweeper sweeps dead gateways' rows and maintains the tables every SweepEvery until ctx ends.
func (e *Engine) RunSweeper(ctx context.Context) {
	t := time.NewTicker(e.d.SweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.sweep(ctx, "")
			e.MaybeMaintain(ctx)
		}
	}
}

// MaybeMaintain runs realtime.maintain() at most hourly per process.
func (e *Engine) MaybeMaintain(ctx context.Context) {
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
func (e *Engine) sweep(ctx context.Context, callerGW string) int {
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

func (e *Engine) execCount(ctx context.Context, sql string, args ...any) (n int64, err error) {
	err = e.withTx(ctx, serviceSession, func(tx domain.Tx) (err error) {
		n, err = tx.Exec(ctx, sql, args...)
		return err
	})
	return n, err
}

// noteBoot sweeps a gateway's older-boot rows the first time this process sees a newer boot.
func (e *Engine) noteBoot(ctx context.Context, gw realtime.GatewayRef) {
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
func (e *Engine) reap(ctx context.Context, callerGW string, q reapQuery) (int, error) {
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

func (e *Engine) reapBatch(ctx context.Context, callerGW string, q reapQuery, cand []map[string]any) (int, error) {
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
	e.sendFanout(ctx, callerGW, changes)
	e.deliver(ctx, outs)
	return deleted, nil
}

// deliver finds the live gateway of every recipient and sends each its share.
func (e *Engine) deliver(ctx context.Context, outs []realtime.Outbound) { e.deliverFrom(ctx, "", outs) }

// deliverFrom is deliver for a request from callerGW, whose own share is returned; outs without recipients pass through.
func (e *Engine) deliverFrom(ctx context.Context, callerGW string, outs []realtime.Outbound) []realtime.Outbound {
	var mine []realtime.Outbound
	var conns, topics []string
	for _, o := range outs {
		if len(o.To) == 0 {
			mine = append(mine, o)
		}
		for _, r := range o.To {
			conns, topics = append(conns, r.Conn), append(topics, r.Topic)
		}
	}
	if len(conns) == 0 {
		return mine
	}
	rows, err := e.query(ctx, sqlRecipientGateways, conns, topics)
	if err != nil {
		e.d.Logger.Warn("realtime deliver lookup failed", "host", hostOf(ctx), "err", err)
		return mine
	}
	where := make(map[[2]string]gateway, len(rows))
	for _, r := range rows {
		where[[2]string{str(r["conn_id"]), str(r["topic"])}] = gateway{ID: str(r["gateway_id"]), URL: str(r["url"]), Hosts: []string{str(r["host"])}}
	}
	msgs := make([]RoutedMsg, 0, len(outs))
	for _, o := range outs {
		m := RoutedMsg{Event: o.Event, Data: o.Data, BinaryB64: o.BinaryB64, Binary: o.Binary, Meta: o.Meta}
		for _, r := range o.To {
			if g, ok := where[[2]string{r.Conn, r.Topic}]; ok {
				m.To = append(m.To, Target{Recipient: r, GatewayID: g.ID, URL: g.URL, Host: g.Hosts[0]})
			}
		}
		if len(m.To) > 0 {
			msgs = append(msgs, m)
		}
	}
	routed, _ := e.Route(ctx, callerGW, msgs)
	return append(mine, routed...)
}
