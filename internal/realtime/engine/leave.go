package engine

import (
	"context"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (e *Engine) leave(ctx context.Context, ev realtime.Event, sub *subRow) (realtime.Result, error) {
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
func (e *Engine) dropSub(ctx context.Context, ev realtime.Event, sub Sub) (realtime.Result, error) {
	key := TopicKey{sub.Topic, sub.Private}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err := e.WithTopicLock(ctx, []TopicKey{key}, func(tx domain.Tx) error {
		var err error
		outs, changes, err = e.dropTx(ctx, tx, sub.Conn, []TopicKey{key})
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	e.sendFanout(ctx, ev.Gateway.ID, changes)
	chans := []realtime.ChannelOp{{Op: "del", Conn: sub.Conn, Topic: sub.Topic, JoinRef: sub.JoinRef}}
	chans = append(chans, callerFanoutOps(ev.Gateway.ID, changes)...)
	return realtime.Result{Messages: outs, Channels: chans}, nil
}

// dropTx deletes a conn's rows for keys inside a topic-locked tx and reports fanout flips.
func (e *Engine) dropTx(ctx context.Context, tx domain.Tx, conn string, keys []TopicKey) ([]realtime.Outbound, []fanoutChange, error) {
	prev, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	deleted, err := e.deleteSubs(ctx, tx, conn, topicsOf(keys))
	if err != nil {
		return nil, nil, err
	}
	outs := e.runLeaveHooks(ctx, tx, deleted)
	cur, err := liveGateways(ctx, tx, keys)
	if err != nil {
		return nil, nil, err
	}
	return outs, diffFanout(prev, cur, keys), nil
}

func (e *Engine) disconnect(ctx context.Context, ev realtime.Event) (realtime.Result, error) {
	return e.dropConn(ctx, ev.Gateway.ID, ev.Conn, ev.Host, ev.Reason)
}

// dropConn deletes every row of a conn, taking topic locks in one sorted batch.
func (e *Engine) dropConn(ctx context.Context, callerGW, conn, host, reason string) (realtime.Result, error) {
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
	err = e.WithTopicLock(ctx, keys, func(tx domain.Tx) error {
		var err error
		outs, changes, err = e.dropTx(ctx, tx, conn, keys)
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	e.sendFanout(ctx, callerGW, changes)
	e.d.Logger.Info("disconnect", "host", host, "conn_id", conn, "reason", reason, "channels", len(keys))
	return realtime.Result{Messages: outs, Channels: callerFanoutOps(callerGW, changes)}, nil
}
