package engine

import (
	"context"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func (s *sessions) leave(ctx context.Context, ev realtime.Event, sub *subRow) (realtime.Result, error) {
	res, err := s.dropSub(ctx, ev, sub.Sub)
	if err != nil {
		return realtime.Result{}, err
	}
	c := chanOf(ev)
	res.Messages = append([]realtime.Outbound{reply(c, "ok", map[string]any{}), closeMsg(c)}, res.Messages...)
	s.d.Logger.Info("leave", "host", ev.Host, "conn_id", ev.Conn, "topic", c.topic)
	return res, nil
}

// dropSub deletes one subscription and returns its del op, fanout ops and leave-hook pushes.
func (s *sessions) dropSub(ctx context.Context, ev realtime.Event, sub Sub) (realtime.Result, error) {
	key := topicKey{sub.Topic, sub.Private}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err := s.withTopicLock(ctx, []topicKey{key}, func(tx domain.Tx) error {
		var err error
		outs, changes, err = s.dropTx(ctx, tx, sub.Conn, []topicKey{key})
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	s.r.sendFanout(ctx, ev.Gateway.ID, changes)
	outs = s.r.deliverFrom(ctx, ev.Gateway.ID, outs)
	chans := []realtime.ChannelOp{{Op: "del", Conn: sub.Conn, Topic: sub.Topic, JoinRef: sub.JoinRef}}
	chans = append(chans, callerFanoutOps(ev.Gateway.ID, changes)...)
	return realtime.Result{Messages: outs, Channels: chans}, nil
}

// dropTx deletes a conn's rows for keys inside a topic-locked tx and reports fanout flips.
func (s *sessions) dropTx(ctx context.Context, tx domain.Tx, conn string, keys []topicKey) ([]realtime.Outbound, []fanoutChange, error) {
	return s.r.dropPairsTx(ctx, tx, repeat(conn, len(keys)), topicsOf(keys), keys)
}

// dropConn deletes every row of a conn, taking topic locks in one sorted batch.
func (s *sessions) dropConn(ctx context.Context, callerGW, conn, host, reason string) (realtime.Result, error) {
	rows, err := s.query(ctx, sqlConnTopics, conn)
	if err != nil || len(rows) == 0 {
		return realtime.Result{}, err
	}
	keys := make([]topicKey, len(rows))
	for i, r := range rows {
		keys[i] = topicKey{Topic: str(r["topic"]), Private: boolean(r["private"])}
	}
	var (
		outs    []realtime.Outbound
		changes []fanoutChange
	)
	err = s.withTopicLock(ctx, keys, func(tx domain.Tx) error {
		var err error
		outs, changes, err = s.dropTx(ctx, tx, conn, keys)
		return err
	})
	if err != nil {
		return realtime.Result{}, err
	}
	s.r.sendFanout(ctx, callerGW, changes)
	outs = s.r.deliverFrom(ctx, callerGW, outs)
	s.d.Logger.Info("disconnect", "host", host, "conn_id", conn, "reason", reason, "channels", len(keys))
	return realtime.Result{Messages: outs, Channels: callerFanoutOps(callerGW, changes)}, nil
}
