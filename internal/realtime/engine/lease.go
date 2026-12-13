package engine

import (
	"context"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const leaseMS = 60000

// Lease renews a gateway's lease, reconciles rows both ways and returns fanout corrections.
func (e *Engine) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	if err := realtime.CheckVersion(r.V); err != nil {
		return realtime.LeaseResp{}, err
	}
	ctx = WithHost(ctx, r.Host)
	gw := r.Gateway
	if _, err := e.execCount(ctx, sqlUpsertGateway, gw.ID, gw.Boot, gw.URL); err != nil {
		return realtime.LeaseResp{}, err
	}
	e.noteBoot(ctx, gw)

	conns := make([]string, len(r.Channels))
	topics := make([]string, len(r.Channels))
	for i, c := range r.Channels {
		conns[i], topics[i] = c[0], c[1]
	}
	unreported := reapQuery{sql: sqlUnreportedRows, rest: []any{gw.ID, gw.Boot, conns, topics}}
	if _, err := e.reap(ctx, gw.ID, unreported); err != nil {
		return realtime.LeaseResp{}, err
	}
	resp := realtime.LeaseResp{V: realtime.ContractVersion, LeaseMS: leaseMS}
	missing, err := e.query(ctx, sqlMissingRows, gw.ID, gw.Boot, conns, topics)
	if err != nil {
		return realtime.LeaseResp{}, err
	}
	for _, m := range missing {
		resp.Missing = append(resp.Missing, [2]string{str(m["conn_id"]), str(m["topic"])})
	}
	if resp.Channels, err = e.fanoutOps(ctx, gw); err != nil {
		return realtime.LeaseResp{}, err
	}
	e.markSwept()
	e.sweep(ctx, gw.ID)
	e.MaybeMaintain(ctx)
	return resp, nil
}

func (e *Engine) markSwept() {
	e.mu.Lock()
	e.lastSweep = e.d.Now()
	e.mu.Unlock()
}

// fanoutOps states the fanout mode of every topic the gateway holds, healing missed switches.
func (e *Engine) fanoutOps(ctx context.Context, gw realtime.GatewayRef) ([]realtime.ChannelOp, error) {
	rows, err := e.query(ctx, sqlGatewayTopics, gw.ID, gw.Boot)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	keys := make([]TopicKey, len(rows))
	for i, r := range rows {
		keys[i] = TopicKey{Topic: str(r["topic"]), Private: boolean(r["private"])}
	}
	var live map[TopicKey][]gateway
	err = e.withTx(ctx, serviceSession, func(tx domain.Tx) (err error) {
		live, err = liveGateways(ctx, tx, keys)
		return err
	})
	if err != nil {
		return nil, err
	}
	var ops []realtime.ChannelOp
	for _, k := range keys {
		if n := len(live[k]); n > 0 {
			ops = append(ops, realtime.ChannelOp{Op: "fanout", Topic: k.Topic, Private: k.Private, Fanout: fanoutMode(n)})
		}
	}
	return ops, nil
}
