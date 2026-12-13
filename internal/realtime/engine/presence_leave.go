package engine

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const sqlDeleteConnPresence = `DELETE FROM realtime.presence WHERE conn_id = $1 AND topic = $2
RETURNING conn_id, topic, key, phx_ref, meta::text AS meta`

// groupLeaves builds one presence_diff with every leave per topic.
func groupLeaves(deleted []DeletedSub) map[TopicKey]json.RawMessage {
	leaves := map[TopicKey]map[string][]Meta{}
	for _, d := range deleted {
		if d.Presence == nil {
			continue
		}
		k := TopicKey{d.Topic, d.Private}
		if leaves[k] == nil {
			leaves[k] = map[string][]Meta{}
		}
		leaves[k][d.Presence.Key] = append(leaves[k][d.Presence.Key], Meta{PhxRef: d.Presence.PhxRef, Fields: d.Presence.Meta})
	}
	out := make(map[TopicKey]json.RawMessage, len(leaves))
	for k, l := range leaves {
		out[k] = encodeDiff(nil, l)
	}
	return out
}

// leavePresence sends one presence_diff per topic with every leave in it.
func (e *Engine) leavePresence(ctx context.Context, tx domain.Tx, deleted []DeletedSub) []realtime.Outbound {
	diffs := groupLeaves(deleted)
	if len(diffs) == 0 {
		return nil
	}
	keys := make([]TopicKey, 0, len(diffs))
	for k := range diffs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b TopicKey) int {
		if c := strings.Compare(a.Topic, b.Topic); c != 0 {
			return c
		}
		if a.Private == b.Private {
			return 0
		}
		if !a.Private {
			return -1
		}
		return 1
	})
	topics, priv := make([]string, len(keys)), make([]bool, len(keys))
	for i, k := range keys {
		topics[i], priv[i] = k.Topic, k.Private
	}
	rows, err := tx.Query(ctx, sqlPresenceLeaveRecipients, topics, priv)
	if err != nil {
		e.d.Logger.Warn("realtime presence leave recipients failed", "host", hostOf(ctx), "err", err)
		return nil
	}
	to := map[TopicKey][]realtime.Recipient{}
	for _, r := range rows {
		k := TopicKey{str(r["topic"]), boolean(r["private"])}
		to[k] = append(to[k], realtime.Recipient{Conn: str(r["conn_id"]), Topic: k.Topic, JoinRef: str(r["join_ref"])})
	}
	var out []realtime.Outbound
	for _, k := range keys {
		if len(to[k]) > 0 {
			out = append(out, realtime.Outbound{Event: "presence_diff", Data: diffs[k], To: to[k]})
		}
	}
	return out
}

// dropPresenceTx deletes a conn's presence row and returns the leave diff for its peers.
func (e *Engine) dropPresenceTx(ctx context.Context, tx domain.Tx, sub Sub) ([]realtime.Outbound, error) {
	rows, err := tx.Query(ctx, sqlDeleteConnPresence, sub.Conn, sub.Topic)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := rows[0]
	row := &PresenceRow{Key: str(r["key"]), PhxRef: str(r["phx_ref"]), Meta: json.RawMessage(str(r["meta"]))}
	return e.leavePresence(ctx, tx, []DeletedSub{{Topic: sub.Topic, Private: sub.Private, Conn: sub.Conn, JoinRef: sub.JoinRef, Presence: row}}), nil
}
