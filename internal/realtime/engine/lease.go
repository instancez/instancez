package engine

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

// Lease renews a gateway's lease, reconciles rows both ways and returns fanout corrections.
func (e *sessions) Lease(ctx context.Context, r realtime.LeaseReq) (realtime.LeaseResp, error) {
	if err := realtime.CheckVersion(r.V); err != nil {
		return realtime.LeaseResp{}, err
	}
	ctx, span := realtime.StartSpan(withHost(ctx, r.Host), "realtime.lease", trace.SpanKindServer)
	swept, resp, err := e.lease(ctx, r)
	span.SetAttributes(attribute.Int("instancez.realtime.swept", swept))
	realtime.EndSpan(span, err)
	return resp, err
}

func (e *sessions) lease(ctx context.Context, r realtime.LeaseReq) (int, realtime.LeaseResp, error) {
	gw := r.Gateway
	swept := 0
	if _, err := e.execCount(ctx, sqlUpsertGateway, gw.ID, gw.Boot, gw.URL, e.d.LeaseTTL.Milliseconds()); err != nil {
		return swept, realtime.LeaseResp{}, err
	}
	e.noteBoot(ctx, gw)

	conns := make([]string, len(r.Channels))
	topics := make([]string, len(r.Channels))
	joinRefs := make([]string, len(r.Channels))
	for i, c := range r.Channels {
		conns[i], topics[i], joinRefs[i] = c[0], c[1], c[2]
	}
	unreported := reapQuery{sql: sqlUnreportedRows, rest: []any{gw.ID, gw.Boot, conns, topics, r.Host}}
	var err error
	swept, err = e.reap(ctx, gw.ID, unreported)
	if err != nil {
		return swept, realtime.LeaseResp{}, err
	}
	resp := realtime.LeaseResp{V: realtime.ContractVersion, LeaseMS: int(e.d.LeaseTTL.Milliseconds())}
	missing, err := e.query(ctx, sqlMissingRows, gw.ID, gw.Boot, conns, topics, joinRefs)
	if err != nil {
		return swept, realtime.LeaseResp{}, err
	}
	for _, m := range missing {
		resp.Missing = append(resp.Missing, [3]string{str(m["conn_id"]), str(m["topic"]), str(m["join_ref"])})
	}
	if resp.Channels, err = e.fanoutOps(ctx, gw, r.Host); err != nil {
		return swept, realtime.LeaseResp{}, err
	}
	e.markSwept()
	swept += e.sweep(ctx, gw.ID)
	e.MaybeMaintain(ctx)
	return swept, resp, nil
}

func (e *sessions) markSwept() {
	e.mu.Lock()
	e.lastSweep = e.d.Now()
	e.mu.Unlock()
}

// fanoutOps states the fanout mode of every topic the gateway holds, healing missed switches.
func (e *sessions) fanoutOps(ctx context.Context, gw realtime.GatewayRef, host string) ([]realtime.ChannelOp, error) {
	rows, err := e.query(ctx, sqlGatewayTopics, gw.ID, gw.Boot, host)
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
