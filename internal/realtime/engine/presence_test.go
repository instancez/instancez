package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func TestPresenceKeyResolution(t *testing.T) {
	big := func(n int) string { return `"` + strings.Repeat("a", n) + `"` }
	cases := []struct {
		name    string
		raw     string
		want    string // "" means a generated uuid
		wantErr string
	}{
		{name: "missing", raw: ""},
		{name: "empty string", raw: `""`},
		{name: "null", raw: `null`},
		{name: "string", raw: `"ada@x"`, want: "ada@x"},
		{name: "unicode", raw: `"héllo-日本"`, want: "héllo-日本"},
		{name: "number", raw: `42`, want: "42"},
		{name: "float", raw: `1.5`, want: "1.5"},
		{name: "true", raw: `true`, want: "true"},
		{name: "false", raw: `false`, want: "false"},
		{name: "object", raw: `{}`, wantErr: "PresenceKeyInvalid: presence key must be a string"},
		{name: "array", raw: `[]`, wantErr: "PresenceKeyInvalid: presence key must be a string"},
		{name: "garbage", raw: `nope`, wantErr: "PresenceKeyInvalid: presence key must be a string"},
		{name: "1024 bytes", raw: big(1024), want: strings.Repeat("a", 1024)},
		{name: "1025 bytes", raw: big(1025), wantErr: "PresenceKeyTooLarge: Presence key is 1025 bytes, the maximum is 1024 bytes"},
		{name: "multibyte counted in bytes", raw: `"` + strings.Repeat("é", 513) + `"`, wantErr: "PresenceKeyTooLarge: Presence key is 1026 bytes, the maximum is 1024 bytes"},
		{name: "multibyte at limit", raw: `"` + strings.Repeat("é", 512) + `"`, want: strings.Repeat("é", 512)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := PresenceKey(json.RawMessage(c.raw))
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if u, perr := uuid.Parse(got); perr != nil || u.Version() != 7 {
					t.Fatalf("want uuid v7, got %q", got)
				}
				return
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	a, _ := PresenceKey(nil)
	b, _ := PresenceKey(nil)
	if a == b {
		t.Fatal("generated keys must differ")
	}
}

func TestPresenceMetaValidation(t *testing.T) {
	ok := []struct{ name, raw, want string }{
		{"empty object", `{}`, `{}`},
		{"fields kept", `{"name":"Ada","n":[1,2]}`, `{"n":[1,2],"name":"Ada"}`},
		{"phx_ref overwritten", `{"phx_ref":"evil","a":1}`, `{"a":1}`},
		{"phx_ref_prev overwritten", `{"phx_ref_prev":"evil","phx_ref":"x"}`, `{}`},
		{"unicode", `{"s":"😀"}`, `{"s":"😀"}`},
		{"nested null field", `{"a":null}`, `{"a":null}`},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseMetaFields(json.RawMessage(c.raw))
			if err != nil || string(got) != c.want {
				t.Fatalf("got %s, %v, want %s", got, err, c.want)
			}
		})
	}
	for _, raw := range []string{``, `null`, `[]`, `[1]`, `"s"`, `5`, `true`, ` null `} {
		if _, err := parseMetaFields(json.RawMessage(raw)); err == nil {
			t.Errorf("%q must be rejected", raw)
		}
	}
}

func TestPresenceStateEncoding(t *testing.T) {
	cases := []struct {
		name string
		rows []PresenceRow
		want string
	}{
		{"empty", nil, `{}`},
		{"one", []PresenceRow{{Key: "ada@x", PhxRef: "r1", Meta: json.RawMessage(`{"name": "Ada"}`)}},
			`{"ada@x":{"metas":[{"phx_ref":"r1","name": "Ada"}]}}`},
		{"empty meta", []PresenceRow{{Key: "k", PhxRef: "r1", Meta: json.RawMessage(`{}`)}},
			`{"k":{"metas":[{"phx_ref":"r1"}]}}`},
		{"nil meta", []PresenceRow{{Key: "k", PhxRef: "r1"}},
			`{"k":{"metas":[{"phx_ref":"r1"}]}}`},
		{"multi meta per key keeps order", []PresenceRow{
			{Key: "u", PhxRef: "r1", Meta: json.RawMessage(`{"d":1}`)},
			{Key: "v", PhxRef: "r2", Meta: json.RawMessage(`{}`)},
			{Key: "u", PhxRef: "r3", Meta: json.RawMessage(`{"d":2}`)},
		}, `{"u":{"metas":[{"phx_ref":"r1","d":1},{"phx_ref":"r3","d":2}]},"v":{"metas":[{"phx_ref":"r2"}]}}`},
		{"key needing escapes", []PresenceRow{{Key: `a"b\`, PhxRef: "r", Meta: json.RawMessage(`{}`)}},
			`{"a\"b\\":{"metas":[{"phx_ref":"r"}]}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := encodeState(c.rows)
			if string(got) != c.want || !json.Valid(got) {
				t.Fatalf("got %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestPresenceDiffEncoding(t *testing.T) {
	m := func(ref, prev, fields string) Meta {
		return Meta{PhxRef: ref, PhxRefPrev: prev, Fields: json.RawMessage(fields)}
	}
	cases := []struct {
		name          string
		joins, leaves map[string][]Meta
		want          string
	}{
		{"nothing", nil, nil, `{"joins":{},"leaves":{}}`},
		{"join only", map[string][]Meta{"a": {m("r1", "", `{"x":1}`)}}, nil,
			`{"joins":{"a":{"metas":[{"phx_ref":"r1","x":1}]}},"leaves":{}}`},
		{"leave only", nil, map[string][]Meta{"a": {m("r1", "", `{}`)}},
			`{"joins":{},"leaves":{"a":{"metas":[{"phx_ref":"r1"}]}}}`},
		{"update carries phx_ref_prev", map[string][]Meta{"a": {m("r2", "r1", `{"s":"away"}`)}}, map[string][]Meta{"a": {m("r1", "", `{"s":"on"}`)}},
			`{"joins":{"a":{"metas":[{"phx_ref":"r2","phx_ref_prev":"r1","s":"away"}]}},"leaves":{"a":{"metas":[{"phx_ref":"r1","s":"on"}]}}}`},
		{"keys sorted", map[string][]Meta{"b": {m("r", "", `{}`)}, "a": {m("q", "", `{}`)}}, nil,
			`{"joins":{"a":{"metas":[{"phx_ref":"q"}]},"b":{"metas":[{"phx_ref":"r"}]}},"leaves":{}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := encodeDiff(c.joins, c.leaves)
			if string(got) != c.want || !json.Valid(got) {
				t.Fatalf("got %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestPhxRefUnique(t *testing.T) {
	seen := make(map[string]struct{}, 100000)
	for range 100000 {
		r := NewPhxRef()
		if len(r) != 22 || strings.ContainsAny(r, "+/=") {
			t.Fatalf("bad ref %q", r)
		}
		if _, dup := seen[r]; dup {
			t.Fatalf("collision on %q", r)
		}
		seen[r] = struct{}{}
	}
}

func presenceFix(t *testing.T, track map[string]any, rows ...map[string]any) *fix {
	t.Helper()
	f := newFix(t)
	f.sub = subRowFor("realtime:r", "1", "anon", "", false, nil)
	prev := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql != sqlPresence {
			return prev(sql, args)
		}
		if err := f.failExec[sql]; err != nil {
			return nil, err
		}
		var a presenceArgs
		if err := json.Unmarshal([]byte(args[0].(string)), &a); err != nil {
			return nil, err
		}
		res := map[string]any{"matched": false}
		if f.sub != nil && f.sub["join_ref"] == a.JoinRef {
			res = map[string]any{"matched": true, "gateway_id": "gw1", "private": false, "calls": 1, "key": "k1", "was_enabled": true, "to": []any{}}
			for k, v := range track {
				res[k] = v
			}
			if len(rows) > 0 {
				res["tracker_in_targets"] = true
				res["to"] = rows
			}
		}
		b, err := json.Marshal(res)
		return []map[string]any{{"r": string(b)}}, err
	}
	return f
}

func presenceEv(payload any) realtime.Event {
	return frameEv("frame", testPK, "presence", "realtime:r", "1", "9", payload)
}

func trackEv(meta any) realtime.Event {
	return presenceEv(map[string]any{"type": "presence", "event": "track", "payload": meta})
}

func TestTrackReplyAndDiffShape(t *testing.T) {
	f := presenceFix(t, map[string]any{"old_ref": "OLD", "old_meta": map[string]any{"s": "on"}},
		map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	res := f.event(trackEv(map[string]any{"s": "away"}))
	if got := events(res); len(got) != 2 || got[0] != "phx_reply" || got[1] != "presence_diff" {
		t.Fatalf("events %v", got)
	}
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatal("track must reply ok")
	}
	d := data(t, res.Messages[1])
	joins := d["joins"].(map[string]any)["k1"].(map[string]any)["metas"].([]any)[0].(map[string]any)
	leaves := d["leaves"].(map[string]any)["k1"].(map[string]any)["metas"].([]any)[0].(map[string]any)
	if joins["s"] != "away" || joins["phx_ref_prev"] != "OLD" || joins["phx_ref"] == "OLD" || leaves["phx_ref"] != "OLD" || leaves["s"] != "on" {
		t.Fatalf("diff %s", res.Messages[1].Data)
	}
	if to := res.Messages[1].To; len(to) != 1 || to[0].Conn != "c1" {
		t.Fatalf("recipients %+v", to)
	}
}

func TestTrackFirstJoinHasNoLeavesOrPrev(t *testing.T) {
	f := presenceFix(t, nil, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	res := f.event(trackEv(map[string]any{}))
	if string(res.Messages[1].Data) == "" || strings.Contains(string(res.Messages[1].Data), "phx_ref_prev") || !strings.Contains(string(res.Messages[1].Data), `"leaves":{}`) {
		t.Fatalf("diff %s", res.Messages[1].Data)
	}
}

func TestTrackRejectsNonObjectPayloads(t *testing.T) {
	for _, p := range []any{nil, []any{1}, "str", 5.0, true} {
		f := presenceFix(t, nil)
		res := f.event(trackEv(p))
		status, resp := replyOf(t, res)
		if status != "error" || resp["reason"] != "Presence track payload must be a map" || f.db.ran(sqlPresence) != 0 {
			t.Errorf("%v: %s %v ran=%d", p, status, resp, f.db.ran(sqlPresence))
		}
	}
}

func TestTrackOversizedClosesChannel(t *testing.T) {
	f := presenceFix(t, nil)
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr("64")}}
	res := f.event(trackEv(map[string]any{"blob": strings.Repeat("x", 200)}))
	got := events(res)
	if len(got) < 2 || got[0] != "system" || got[1] != "phx_close" || f.db.ran(sqlPresence) != 0 || f.db.ran(sqlDeleteSubs) != 1 {
		t.Fatalf("events %v track=%d delete=%d", got, f.db.ran(sqlPresence), f.db.ran(sqlDeleteSubs))
	}
	if d := data(t, res.Messages[0]); d["message"] != "Track message size exceeded" || d["status"] != "error" {
		t.Fatalf("system %v", d)
	}
}

func TestTrackAtPayloadLimitIsAccepted(t *testing.T) {
	f := presenceFix(t, nil, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	meta := `{"a":"` + strings.Repeat("x", 20) + `"}`
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr(strconv.Itoa(len(meta)))}}
	res := f.event(trackEv(json.RawMessage(meta)))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("events %v", events(res))
	}
}

func TestTrackWithoutWritePermissionGetsEmptyError(t *testing.T) {
	f := presenceFix(t, map[string]any{"calls": nil, "key": nil})
	status, resp := replyOf(t, f.event(trackEv(map[string]any{})))
	if status != "error" || len(resp) != 0 {
		t.Fatalf("%s %v", status, resp)
	}
}

func TestTrackRateLimitClosesChannel(t *testing.T) {
	f := presenceFix(t, map[string]any{"calls": int64(6)})
	res := f.event(trackEv(map[string]any{}))
	got := events(res)
	if len(got) < 2 || got[0] != "system" || got[1] != "phx_close" {
		t.Fatalf("events %v", got)
	}
	if d := data(t, res.Messages[0]); d["message"] != "Client presence rate limit exceeded" {
		t.Fatalf("system %v", d)
	}
	f = presenceFix(t, map[string]any{"calls": int64(5)}, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	if status, _ := replyOf(t, f.event(trackEv(map[string]any{}))); status != "ok" {
		t.Fatal("the fifth call is allowed")
	}
}

func TestPresenceUnknownOrMalformedEvent(t *testing.T) {
	for _, p := range []any{
		map[string]any{"type": "presence", "event": "dance"},
		map[string]any{"type": "presence"},
		"junk",
		nil,
	} {
		f := presenceFix(t, nil)
		status, resp := replyOf(t, f.event(presenceEv(p)))
		if status != "error" || len(resp) != 0 || f.db.ran(sqlPresence) != 0 {
			t.Errorf("%v: %s %v", p, status, resp)
		}
	}
}

func TestTrackWithoutRefSendsNoReply(t *testing.T) {
	f := presenceFix(t, nil, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	ev := trackEv(map[string]any{})
	ev.Frame.Ref = nil
	if got := events(f.event(ev)); len(got) != 1 || got[0] != "presence_diff" {
		t.Fatalf("events %v", got)
	}
}

func TestTrackDatabaseFailureRepliesError(t *testing.T) {
	f := presenceFix(t, nil)
	f.failExec[sqlPresence] = errors.New("db down")
	status, resp := replyOf(t, f.event(trackEv(map[string]any{})))
	if status != "error" || resp["reason"] != "UnableToConnectToProject" {
		t.Fatalf("%s %v", status, resp)
	}
}

func TestTrackEnablingPresenceSendsState(t *testing.T) {
	f := presenceFix(t, map[string]any{"was_enabled": false, "state": []map[string]any{{"key": "k1", "phx_ref": "r", "meta": map[string]any{}}}},
		map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	res := f.event(trackEv(map[string]any{}))
	if got := events(res); len(got) != 3 || got[1] != "presence_state" || got[2] != "presence_diff" {
		t.Fatalf("events %v", got)
	}
	if string(res.Messages[1].Data) != `{"k1":{"metas":[{"phx_ref":"r"}]}}` {
		t.Fatalf("state %s", res.Messages[1].Data)
	}
}

func TestUntrackUnmatchedRepliesUnmatchedTopic(t *testing.T) {
	f := presenceFix(t, nil)
	f.sub = subRowFor("realtime:r", "OTHER", "anon", "", false, nil)
	status, resp := replyOf(t, f.event(presenceEv(map[string]any{"type": "presence", "event": "untrack"})))
	if status != "error" || resp["reason"] != "unmatched topic" {
		t.Fatalf("%s %v", status, resp)
	}
}

func TestUntrackNothingTrackedRepliesOkWithoutDiff(t *testing.T) {
	f := presenceFix(t, nil, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	res := f.event(presenceEv(map[string]any{"type": "presence", "event": "untrack"}))
	if got := events(res); len(got) != 1 || got[0] != "phx_reply" {
		t.Fatalf("events %v", got)
	}
}

func TestUntrackSendsLeaveDiff(t *testing.T) {
	f := presenceFix(t, map[string]any{"old_ref": "R", "old_meta": map[string]any{"a": 1}},
		map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	res := f.event(presenceEv(map[string]any{"type": "presence", "event": "untrack"}))
	if got := events(res); len(got) != 2 || got[1] != "presence_diff" {
		t.Fatalf("events %v", got)
	}
	want := `{"joins":{},"leaves":{"k1":{"metas":[{"phx_ref":"R","a":1}]}}}`
	if string(res.Messages[1].Data) != want {
		t.Fatalf("got %s", res.Messages[1].Data)
	}
}

func TestLeavesGroupedPerTopic(t *testing.T) {
	f := newFix(t)
	prev := f.db.handler
	queries := 0
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		if sql == sqlPresenceLeaveRecipients {
			queries++
			return []map[string]any{
				{"topic": "realtime:r", "private": false, "conn_id": "x1", "join_ref": "1"},
				{"topic": "realtime:r", "private": false, "conn_id": "x2", "join_ref": "2"},
				{"topic": "realtime:r", "private": true, "conn_id": "x3", "join_ref": "3"},
			}, nil
		}
		return prev(sql, args)
	}
	p := func(key, ref string) *PresenceRow {
		return &PresenceRow{Key: key, PhxRef: ref, Meta: json.RawMessage(`{}`)}
	}
	deleted := []DeletedSub{
		{Topic: "realtime:r", Conn: "a", Presence: p("u", "r1")},
		{Topic: "realtime:r", Conn: "b", Presence: p("v", "r2")},
		{Topic: "realtime:r", Conn: "c"},
		{Topic: "realtime:r", Private: true, Conn: "d", Presence: p("u", "r3")},
	}
	outs := f.e.s.leavePresence(context.Background(), &fakeTx{f: f.db}, deleted)
	if queries != 1 || len(outs) != 2 {
		t.Fatalf("queries=%d outs=%d", queries, len(outs))
	}
	pub, priv := outs[0], outs[1]
	if len(pub.To) != 2 || len(priv.To) != 1 || priv.To[0].Conn != "x3" {
		t.Fatalf("recipients pub=%+v priv=%+v", pub.To, priv.To)
	}
	for _, k := range []string{`"u":`, `"v":`} {
		if !strings.Contains(string(pub.Data), k) {
			t.Fatalf("public diff %s misses %s", pub.Data, k)
		}
	}
	if strings.Contains(string(priv.Data), `"v":`) {
		t.Fatalf("private diff leaked public key: %s", priv.Data)
	}
}

func TestLeaveWithoutPresenceDoesNoQuery(t *testing.T) {
	f := newFix(t)
	outs := f.e.s.leavePresence(context.Background(), &fakeTx{f: f.db}, []DeletedSub{{Topic: "realtime:r", Conn: "a"}})
	if outs != nil || f.db.ran(sqlPresenceLeaveRecipients) != 0 {
		t.Fatal("nothing tracked, nothing to send")
	}
}

func TestLeaveWithNoRecipientsSendsNothing(t *testing.T) {
	f := newFix(t)
	deleted := []DeletedSub{{Topic: "realtime:r", Conn: "a", Presence: &PresenceRow{Key: "u", PhxRef: "r", Meta: json.RawMessage(`{}`)}}}
	if outs := f.e.s.leavePresence(context.Background(), &fakeTx{f: f.db}, deleted); len(outs) != 0 {
		t.Fatalf("outs %+v", outs)
	}
}

func TestJoinWithPresenceEnabledSendsStateFirst(t *testing.T) {
	f := newFix(t)
	f.joinState = []map[string]any{{"key": "ada", "phx_ref": "r1", "meta": json.RawMessage(`{"n":1}`)}}
	cfg := map[string]any{"presence": map[string]any{"enabled": true}}
	res := f.event(joinEv(testPK, "realtime:r", map[string]any{"config": cfg}))
	if got := events(res); len(got) != 2 || got[0] != "phx_reply" || got[1] != "presence_state" || !f.joins[0].WantState {
		t.Fatalf("events %v", got)
	}
	if want := `{"ada":{"metas":[{"phx_ref":"r1","n":1}]}}`; string(res.Messages[1].Data) != want {
		t.Fatalf("state %s, want %s", res.Messages[1].Data, want)
	}
	f = newFix(t)
	if got := events(f.event(joinEv(testPK, "realtime:r", map[string]any{}))); len(got) != 1 || f.joins[0].WantState {
		t.Fatalf("presence disabled: events %v", got)
	}
}

func TestJoinInvalidPresenceKeyFailsPermanently(t *testing.T) {
	for raw, want := range map[string]string{
		`{"a":1}`:                             "PresenceKeyInvalid: presence key must be a string",
		`"` + strings.Repeat("k", 1025) + `"`: "PresenceKeyTooLarge: Presence key is 1025 bytes, the maximum is 1024 bytes",
	} {
		f := newFix(t)
		var cfg map[string]any
		_ = json.Unmarshal([]byte(`{"config":{"presence":{"enabled":true,"key":`+raw+`}}}`), &cfg)
		res := f.event(joinEv(testPK, "realtime:r", cfg))
		status, resp := replyOf(t, res)
		got := events(res)
		if status != "error" || resp["reason"] != want || got[len(got)-1] != "phx_close" || len(f.joins) != 0 {
			t.Errorf("%s: %s %v %v", raw, status, resp, got)
		}
	}
}

func TestJoinStoresResolvedPresenceKey(t *testing.T) {
	cases := []struct {
		raw      string
		wantUUID bool
		want     string
	}{{`"ada"`, false, "ada"}, {`42`, false, "42"}, {`null`, true, ""}, {`""`, true, ""}}
	for _, c := range cases {
		f := newFix(t)
		var cfg map[string]any
		_ = json.Unmarshal([]byte(`{"config":{"presence":{"key":`+c.raw+`}}}`), &cfg)
		f.event(joinEv(testPK, "realtime:r", cfg))
		if len(f.joins) != 1 {
			t.Fatalf("%s: joins %v", c.raw, f.joins)
		}
		got := f.joins[0].PresenceKey
		if c.wantUUID {
			if _, err := uuid.Parse(got); err != nil {
				t.Errorf("%s: key %q is not a uuid", c.raw, got)
			}
		} else if got != c.want {
			t.Errorf("%s: key %q, want %q", c.raw, got, c.want)
		}
	}
}

func BenchmarkPresenceDiffFanout(b *testing.B) {
	f := newFix(b)
	var to []Target
	for i := range 1000 {
		gw := i % 10
		to = append(to, Target{
			Recipient: realtime.Recipient{Conn: fmt.Sprintf("c%d", i), Topic: "realtime:r", JoinRef: "1"},
			GatewayID: fmt.Sprintf("gw%d", gw+2), URL: fmt.Sprintf("http://gw%d", gw+2),
		})
	}
	diff := encodeDiff(map[string][]Meta{"k": {{PhxRef: "r", Fields: json.RawMessage(`{"name":"Ada"}`)}}}, nil)
	ctx := withHost(context.Background(), "h")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := f.e.s.r.Route(ctx, "gw1", []RoutedMsg{{Event: "presence_diff", Data: diff, To: to}}); err != nil {
			b.Fatal(err)
		}
		f.sender.mu.Lock()
		f.sender.batches = nil
		f.sender.mu.Unlock()
	}
}

func TestJoinBadPresenceKeyIgnoredWhenPresenceDisabled(t *testing.T) {
	f := newFix(t)
	var cfg map[string]any
	_ = json.Unmarshal([]byte(`{"config":{"presence":{"key":{"a":1}}}}`), &cfg)
	if status, _ := replyOf(t, f.event(joinEv(testPK, "realtime:r", cfg))); status != "ok" || len(f.joins) != 1 {
		t.Fatalf("join must succeed, status=%s", status)
	}
}

func TestPresenceLoadsSubInsideLockedTx(t *testing.T) {
	f := presenceFix(t, nil, map[string]any{"conn_id": "c1", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"})
	f.event(trackEv(map[string]any{}))
	if f.db.begins != 1 || f.db.ran(sqlGetSub) != 0 || f.db.ran(sqlPresence) != 1 {
		t.Fatalf("begins=%d getSub=%d presence=%d, want one tx and one statement", f.db.begins, f.db.ran(sqlGetSub), f.db.ran(sqlPresence))
	}
}

func TestTrackWithStaleJoinRefIsUnmatched(t *testing.T) {
	f := presenceFix(t, nil)
	f.sub = subRowFor("realtime:r", "OTHER", "anon", "", false, nil)
	status, resp := replyOf(t, f.event(trackEv(map[string]any{})))
	if status != "error" || resp["reason"] != "unmatched topic" {
		t.Fatalf("%s %v", status, resp)
	}
}

func TestTrackErrorBuildsNoDiff(t *testing.T) {
	f := presenceFix(t, nil)
	f.failExec[sqlPresence] = errors.New("db down")
	if got := events(f.event(trackEv(map[string]any{}))); len(got) != 1 || got[0] != "phx_reply" {
		t.Fatalf("events %v", got)
	}
}
