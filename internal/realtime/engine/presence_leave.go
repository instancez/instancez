package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const sqlDeleteConnPresence = `DELETE FROM realtime.presence WHERE conn_id = $1 AND topic = $2
RETURNING conn_id, topic, key, phx_ref, meta::text AS meta`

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

// sortedKeys orders topics so outbound order is deterministic.
func sortedKeys(m map[TopicKey]json.RawMessage) []TopicKey {
	return slices.SortedFunc(maps.Keys(m), func(a, b TopicKey) int {
		return cmp.Or(strings.Compare(a.Topic, b.Topic), cmp.Compare(btoi(a.Private), btoi(b.Private)))
	})
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// leavePresence sends one presence_diff per topic with every leave in it.
func (e *sessions) leavePresence(ctx context.Context, tx domain.Tx, deleted []DeletedSub) []realtime.Outbound {
	diffs := groupLeaves(deleted)
	if len(diffs) == 0 {
		return nil
	}
	topics, priv := make([]string, 0, len(diffs)), make([]bool, 0, len(diffs))
	for _, k := range sortedKeys(diffs) {
		topics, priv = append(topics, k.Topic), append(priv, k.Private)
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
	for _, k := range sortedKeys(diffs) {
		if len(to[k]) > 0 {
			out = append(out, realtime.Outbound{Event: "presence_diff", Data: diffs[k], To: to[k]})
		}
	}
	return out
}

// dropPresenceTx deletes a conn's presence row and returns the leave diff for its peers.
func (e *sessions) dropPresenceTx(ctx context.Context, tx domain.Tx, sub Sub) ([]realtime.Outbound, error) {
	rows, err := tx.Query(ctx, sqlDeleteConnPresence, sub.Conn, sub.Topic)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := rows[0]
	row := &PresenceRow{Key: str(r["key"]), PhxRef: str(r["phx_ref"]), Meta: json.RawMessage(str(r["meta"]))}
	return e.leavePresence(ctx, tx, []DeletedSub{{Topic: sub.Topic, Private: sub.Private, Conn: sub.Conn, JoinRef: sub.JoinRef, Presence: row}}), nil
}
