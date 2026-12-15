package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestReplayParams(t *testing.T) {
	cases := []struct {
		name, raw string
		since     int64
		limit     int
		bad       bool
	}{
		{"empty object", `{}`, 0, 25, false},
		{"null", `null`, 0, 25, false},
		{"since and limit", `{"since":1700000000000,"limit":10}`, 1700000000000, 10, false},
		{"since zero", `{"since":0}`, 0, 25, false},
		{"null fields", `{"since":null,"limit":null}`, 0, 25, false},
		{"limit zero clamps to 1", `{"limit":0}`, 0, 1, false},
		{"limit 1000 clamps to 100", `{"limit":1000}`, 0, 100, false},
		{"limit 100", `{"limit":100}`, 0, 100, false},
		{"unknown key ignored", `{"foo":1}`, 0, 25, false},
		{"since string", `{"since":"5"}`, 0, 0, true},
		{"limit string", `{"limit":"5"}`, 0, 0, true},
		{"since float", `{"since":1.5}`, 0, 0, true},
		{"since float zero fraction", `{"since":5.0}`, 0, 0, true},
		{"limit float", `{"limit":2.5}`, 0, 0, true},
		{"since exponent", `{"since":1e3}`, 0, 0, true},
		{"NaN string", `{"since":"NaN"}`, 0, 0, true},
		{"since negative", `{"since":-1}`, 0, 0, true},
		{"limit negative", `{"limit":-1}`, 0, 0, true},
		{"since bool", `{"since":true}`, 0, 0, true},
		{"since overflow", `{"since":99999999999999999999}`, 0, 0, true},
		{"limit overflow", `{"limit":99999999999999999999}`, 0, 0, true},
		{"not an object", `[1]`, 0, 0, true},
		{"number", `5`, 0, 0, true},
		{"string", `"x"`, 0, 0, true},
		{"bool", `true`, 0, 0, true},
		{"malformed", `{"since":`, 0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			since, limit, err := ParseReplay(json.RawMessage(c.raw))
			if c.bad {
				if !errors.Is(err, ErrInvalidReplay) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || since != c.since || limit != c.limit {
				t.Fatalf("got %d %d %v", since, limit, err)
			}
		})
	}
	if _, _, err := ParseReplay(nil); err != nil {
		t.Fatalf("nil raw: %v", err)
	}
}

func replayJoin(f *fix, replay any, private bool) map[string]any {
	cfg := map[string]any{"private": private, "broadcast": map[string]any{"replay": replay}}
	return map[string]any{"config": cfg, "access_token": f.userToken(testUA, time.Hour)}
}

func replayRowsFix(f *fix, rows []map[string]any, err error) *[][]any {
	var calls [][]any
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlReplay {
			calls = append(calls, args)
			return rows, err
		}
		return prev(sql, args)
	}
	return &calls
}

func TestReplayPublicRejected(t *testing.T) {
	f := newFix(t)
	calls := replayRowsFix(f, nil, nil)
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{}, false)))
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "UnableToReplayMessages: Replay is not allowed for public channels" {
		t.Fatalf("got %s %v", status, resp)
	}
	if got := events(res); len(got) != 2 || got[1] != "phx_close" {
		t.Fatalf("must be permanent: %v", got)
	}
	if len(*calls) != 0 {
		t.Fatal("must not query")
	}
}

func TestReplayInvalidParamsRejected(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	calls := replayRowsFix(f, nil, nil)
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{"limit": "5"}, true)))
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "UnableToReplayMessages: Replay params are not valid" || len(opsOf(res, "set")) != 0 {
		t.Fatalf("got %s %v", status, resp)
	}
	if len(*calls) != 0 {
		t.Fatal("must not query")
	}
}

func TestReplayWithoutReadRejected(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{false, true}
	calls := replayRowsFix(f, nil, nil)
	p := replayJoin(f, map[string]any{}, true)
	p["config"].(map[string]any)["presence"] = map[string]any{"enabled": true}
	res := f.event(joinEv(testPK, "realtime:r", p))
	status, resp := replyOf(t, res)
	if status != "error" || len(opsOf(res, "set")) != 0 {
		t.Fatalf("got %s %v", status, resp)
	}
	if reason, _ := resp["reason"].(string); reason != "Unauthorized: You do not have permissions to read from this Channel topic: r" {
		t.Fatalf("reason %q", reason)
	}
	if len(*calls) != 0 {
		t.Fatal("must not query")
	}
}

func TestReplayNotRequestedNoQuery(t *testing.T) {
	for _, replay := range []any{nil, map[string]any(nil)} {
		f := newFix(t)
		f.authRead = []any{true}
		calls := replayRowsFix(f, nil, nil)
		cfg := map[string]any{"private": true, "broadcast": map[string]any{"replay": replay}}
		f.event(joinEv(testPK, "realtime:r", map[string]any{"config": cfg, "access_token": f.userToken(testUA, time.Hour)}))
		if len(*calls) != 0 {
			t.Fatalf("replay %v queried", replay)
		}
	}
	f := newFix(t)
	f.authRead = []any{true}
	calls := replayRowsFix(f, nil, nil)
	f.event(joinEv(testPK, "realtime:r", map[string]any{"config": map[string]any{"private": true}}))
	if len(*calls) != 0 {
		t.Fatal("no broadcast config queried")
	}
}

func TestReplayPushesAscendingWithMeta(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	rows := []map[string]any{
		{"id": "id-1", "event": "a", "payload": `{"n":1}`},
		{"id": "id-2", "event": "b", "payload": nil},
		{"id": "id-3", "event": "c", "binary_payload": []byte{0, 1, 2}},
		{"id": "id-4", "event": "d", "binary_payload": []byte{}},
		{"id": "id-5", "event": "e", "payload": `"é\u0000 x"`},
	}
	calls := replayRowsFix(f, rows, nil)
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{"since": 1000, "limit": 500}, true)))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("status %s", status)
	}
	if len(*calls) != 1 {
		t.Fatalf("want one query, got %d", len(*calls))
	}
	args := (*calls)[0]
	if args[0] != "r" || args[1] != int64(1000) || args[2] != 100 {
		t.Fatalf("args %v", args)
	}
	got := res.Messages[1:]
	if len(got) != 5 {
		t.Fatalf("messages %v", events(res))
	}
	wantData := []string{`{"event":"a","payload":{"n":1}}`, `{"event":"b","payload":null}`, `{"event":"c"}`, `{"event":"d"}`, `{"event":"e","payload":"é\u0000 x"}`}
	for i, m := range got {
		if m.Event != "broadcast" || string(m.Data) != wantData[i] {
			t.Errorf("msg %d = %s %s", i, m.Event, m.Data)
		}
		if want := fmt.Sprintf(`{"id":"id-%d","replayed":true}`, i+1); string(m.Meta) != want {
			t.Errorf("meta %d = %s", i, m.Meta)
		}
		if len(m.To) != 1 || m.To[0].Conn != "c1" || m.To[0].Ref != "" {
			t.Errorf("recipient %d = %+v", i, m.To)
		}
	}
	if !got[2].Binary || got[2].BinaryB64 != "AAEC" || !got[3].Binary || got[3].BinaryB64 != "" || got[0].Binary {
		t.Fatalf("binary flags %+v %+v", got[2], got[3])
	}
}

func TestReplaySinceFutureSkipsQuery(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	calls := replayRowsFix(f, []map[string]any{{"id": "x", "event": "e"}}, nil)
	future := time.Now().Add(time.Hour).UnixMilli()
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{"since": future}, true)))
	if status, _ := replyOf(t, res); status != "ok" || len(*calls) != 0 || len(res.Messages) != 1 {
		t.Fatalf("status=%s calls=%d msgs=%v", status, len(*calls), events(res))
	}
	res = f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{"since": int64(9223372036854775807)}, true)))
	if status, _ := replyOf(t, res); status != "ok" || len(*calls) != 0 {
		t.Fatalf("max int64 since: %s", status)
	}
}

func TestReplayQueryFailureFailsJoin(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	replayRowsFix(f, nil, errors.New("boom"))
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{}, true)))
	status, resp := replyOf(t, res)
	if status != "error" || resp["reason"] != "UnableToReplayMessages: Realtime was unable to replay messages" || len(opsOf(res, "set")) != 0 {
		t.Fatalf("got %s %v", status, resp)
	}
	if got := events(res); len(got) != 1 {
		t.Fatalf("retryable, no close: %v", got)
	}
}

func TestReplayBadRowSkipped(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	replayRowsFix(f, []map[string]any{
		{"id": "a", "event": "", "payload": `1`},
		{"id": "b", "event": "ok", "payload": `{broken`},
		{"id": "c", "event": "fine", "payload": `2`},
	}, nil)
	res := f.event(joinEv(testPK, "realtime:r", replayJoin(f, map[string]any{}, true)))
	if got := res.Messages[1:]; len(got) != 1 || string(got[0].Data) != `{"event":"fine","payload":2}` {
		t.Fatalf("got %+v", got)
	}
}

func TestRegressionReplayOrderAscending(t *testing.T) {
	f := newFix(t)
	f.authRead = []any{true}
	replayRowsFix(f, []map[string]any{{"id": "1", "event": "old", "payload": `1`}, {"id": "2", "event": "new", "payload": `2`}}, nil)
	p := replayJoin(f, map[string]any{}, true)
	p["config"].(map[string]any)["presence"] = map[string]any{"enabled": true}
	f.authRead = []any{true, true}
	res := f.event(joinEv(testPK, "realtime:r", p))
	got := events(res)
	if fmt.Sprint(got) != "[phx_reply presence_state broadcast broadcast]" {
		t.Fatalf("order %v", got)
	}
	if data(t, res.Messages[2])["event"] != "old" || data(t, res.Messages[3])["event"] != "new" {
		t.Fatal("replay must keep oldest first")
	}
}
