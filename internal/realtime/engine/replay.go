package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

const (
	defaultReplayLimit = 25
	maxReplayLimit     = 100
	replayFutureSlack  = time.Minute
)

const sqlReplay = `SELECT id::text AS id, event, payload::text AS payload, binary_payload FROM (
  SELECT id, event, payload, binary_payload, inserted_at FROM realtime.messages
  WHERE topic = $1 AND private AND extension = 'broadcast'
    AND inserted_at >= to_timestamp($2::bigint / 1000.0) AT TIME ZONE 'utc'
    AND inserted_at < timezone('utc', now()) + interval '1 minute'
    AND COALESCE(expires_at, 'infinity') > timezone('utc', now())
  ORDER BY inserted_at DESC LIMIT $3::int) r
ORDER BY inserted_at ASC`

// ErrInvalidReplay is a replay config that is not an object of non-negative integers.
var ErrInvalidReplay = errors.New("replay params are not valid")

// ParseReplay reads config.broadcast.replay; limit defaults to 25 and clamps to 1..100.
func ParseReplay(raw json.RawMessage) (since int64, limit int, err error) {
	limit = defaultReplayLimit
	if r := bytes.TrimSpace(raw); len(r) == 0 || string(r) == "null" {
		return 0, limit, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return 0, 0, ErrInvalidReplay
	}
	if since, _, err = replayInt(m["since"], 0); err != nil {
		return 0, 0, err
	}
	n, set, err := replayInt(m["limit"], defaultReplayLimit)
	if err != nil {
		return 0, 0, err
	}
	if set {
		limit = int(min(max(n, 1), maxReplayLimit))
	}
	return since, limit, nil
}

func replayInt(raw json.RawMessage, def int64) (n int64, set bool, err error) {
	if s := string(raw); s == "" || s == "null" {
		return def, false, nil
	}
	n, err = strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 {
		return 0, false, ErrInvalidReplay
	}
	return n, true, nil
}

// RegisterReplay installs the broadcast replay join hook.
func RegisterReplay(e *Engine) { e.OnJoin(e.joinReplay) }

func (e *Engine) joinReplay(ctx context.Context, tx domain.Tx, j *Join) error {
	if r := bytes.TrimSpace(j.Cfg.Broadcast.Replay); len(r) == 0 || string(r) == "null" {
		return nil
	}
	fail := func(reason string, permanent bool) error {
		j.Fail = &JoinFail{Reason: reason, Permanent: permanent}
		return nil
	}
	if !j.Sub.Private {
		return fail("UnableToReplayMessages: Replay is not allowed for public channels", true)
	}
	since, limit, err := ParseReplay(j.Cfg.Broadcast.Replay)
	if err != nil {
		return fail("UnableToReplayMessages: Replay params are not valid", true)
	}
	if !j.Grant.Read {
		return fail("Unauthorized: You do not have permissions to read from this Channel topic: "+j.Sub.SubTopic, true)
	}
	if since > e.d.Now().Add(replayFutureSlack).UnixMilli() {
		return nil
	}
	rows, err := tx.Query(ctx, sqlReplay, j.Sub.SubTopic, since, limit)
	if err != nil {
		e.d.Logger.Warn("realtime replay failed", "host", hostOf(ctx), "topic", j.Sub.Topic, "err", err)
		return fail("UnableToReplayMessages: Realtime was unable to replay messages", false)
	}
	for _, r := range rows {
		m, ok := replayMessage(r)
		if !ok {
			e.d.Logger.Warn("realtime replay row is unusable", "host", hostOf(ctx), "id", str(r["id"]))
			continue
		}
		rm := m.routed(nil)
		j.After = append(j.After, realtime.Outbound{
			Event: rm.Event, Data: rm.Data, Binary: rm.Binary, BinaryB64: rm.BinaryB64,
			Meta: mustJSON(map[string]any{"replayed": true, "id": m.id}),
		})
	}
	return nil
}

func replayMessage(r map[string]any) (message, bool) {
	m := message{id: str(r["id"]), event: str(r["event"])}
	if !validEvent(m.event) {
		return m, false
	}
	if b, ok := r["binary_payload"].([]byte); ok {
		m.bin = append([]byte{}, b...)
		return m, true
	}
	p := str(r["payload"])
	if p == "" {
		p = "null"
	}
	if !json.Valid([]byte(p)) {
		return m, false
	}
	m.data = json.RawMessage(p)
	return m, true
}
