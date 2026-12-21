package engine

import (
	"context"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (e *sessions) leave(ctx context.Context, ev realtime.Event, sub *subRow) (realtime.Result, error) {
	res, err := e.dropSub(ctx, ev, sub.Sub)
	if err != nil {
		return realtime.Result{}, err
	}
	c := chanOf(ev)
	res.Messages = append([]realtime.Outbound{reply(c, "ok", map[string]any{}), closeMsg(c)}, res.Messages...)
	e.d.Logger.Info("leave", "host", ev.Host, "conn_id", ev.Conn, "topic", c.topic)
	return res, nil
}

// dropSub deletes one subscription and returns its del op, fanout ops and leave-hook pushes.
func (e *sessions) dropSub(ctx context.Context, ev realtime.Event, sub Sub) (realtime.Result, error) {
	key := TopicKey{sub.Topic, sub.Private}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err := e.withTopicLock(ctx, []TopicKey{key}, func(tx domain.Tx) error {
		var err error
		outs, changes, err = e.dropTx(ctx, tx, sub.Conn, []TopicKey{key})
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	e.r.sendFanout(ctx, ev.Gateway.ID, changes)
	outs = e.r.deliverFrom(ctx, ev.Gateway.ID, outs)
	chans := []realtime.ChannelOp{{Op: "del", Conn: sub.Conn, Topic: sub.Topic, JoinRef: sub.JoinRef}}
	chans = append(chans, callerFanoutOps(ev.Gateway.ID, changes)...)
	return realtime.Result{Messages: outs, Channels: chans}, nil
}

// dropTx deletes a conn's rows for keys inside a topic-locked tx and reports fanout flips.
func (e *sessions) dropTx(ctx context.Context, tx domain.Tx, conn string, keys []TopicKey) ([]realtime.Outbound, []fanoutChange, error) {
	return e.dropPairsTx(ctx, tx, repeat(conn, len(keys)), topicsOf(keys), keys)
}

// dropPairsTx deletes the (conns[i], topics[i]) rows; keys are the distinct topics among them.
func (e *sessions) dropPairsTx(ctx context.Context, tx domain.Tx, conns, topics []string, keys []TopicKey) ([]realtime.Outbound, []fanoutChange, error) {
	prev, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	deleted, err := e.deletePairs(ctx, tx, conns, topics)
	if err != nil {
		return nil, nil, err
	}
	outs := e.onLeave(ctx, tx, deleted)
	cur, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	return outs, diffFanout(prev, cur, keys), nil
}

// dropConn deletes every row of a conn, taking topic locks in one sorted batch.
func (e *sessions) dropConn(ctx context.Context, callerGW, conn, host, reason string) (realtime.Result, error) {
	rows, err := e.query(ctx, sqlConnTopics, conn)
	if err != nil || len(rows) == 0 {
		return realtime.Result{}, err
	}
	keys := make([]TopicKey, len(rows))
	for i, r := range rows {
		keys[i] = TopicKey{Topic: str(r["topic"]), Private: boolean(r["private"])}
	}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err = e.withTopicLock(ctx, keys, func(tx domain.Tx) error {
		var err error
		outs, changes, err = e.dropTx(ctx, tx, conn, keys)
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	e.r.sendFanout(ctx, callerGW, changes)
	outs = e.r.deliverFrom(ctx, callerGW, outs)
	e.d.Logger.Info("disconnect", "host", host, "conn_id", conn, "reason", reason, "channels", len(keys))
	return realtime.Result{Messages: outs, Channels: callerFanoutOps(callerGW, changes)}, nil
}

// dropConns deletes every row of the given conns in one topic-locked tx and tells their peers.
// The tx has dropBudget; the leaves get their own budget so a slow tx cannot cut delivery short.
func (e *sessions) dropConns(ctx context.Context, conns []string) error {
	if len(conns) == 0 {
		return nil
	}
	txCtx, cancel := context.WithTimeout(ctx, dropBudget)
	defer cancel()
	rows, err := e.query(txCtx, sqlConnsTopics, conns)
	if err != nil || len(rows) == 0 {
		return err
	}
	pc, pt := make([]string, len(rows)), make([]string, len(rows))
	seen := map[TopicKey]bool{}
	var keys []TopicKey
	for i, r := range rows {
		pc[i], pt[i] = str(r["conn_id"]), str(r["topic"])
		if k := (TopicKey{Topic: pt[i], Private: boolean(r["private"])}); !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err = e.withTopicLock(txCtx, keys, func(tx domain.Tx) error {
		var err error
		outs, changes, err = e.dropPairsTx(txCtx, tx, pc, pt, keys)
		return err
	})
	if err != nil {
		return err
	}
	sendCtx, cancelSend := context.WithTimeout(ctx, dropDeliverBudget)
	defer cancelSend()
	e.r.sendFanout(sendCtx, "", changes)
	e.r.deliver(sendCtx, outs)
	e.d.Logger.Info("disconnect", "host", hostOf(ctx), "reason", "unknown_conn", "conns", len(conns), "channels", len(pc))
	return nil
}
