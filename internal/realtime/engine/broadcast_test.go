package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func TestPersistTTLParse(t *testing.T) {
	cases := []struct {
		name, meta string
		ttl        int
		set, bad   bool
	}{
		{"nil meta", ``, 0, false, false},
		{"null meta", `null`, 0, false, false},
		{"no persist key", `{"other":1}`, 0, false, false},
		{"persist false", `{"persist":false}`, 0, false, false},
		{"persist null", `{"persist":null}`, 0, false, false},
		{"true", `{"persist":true}`, 259200, true, false},
		{"empty object", `{"persist":{}}`, 259200, true, false},
		{"ttl null", `{"persist":{"ttl":null}}`, 259200, true, false},
		{"ttl 1", `{"persist":{"ttl":1}}`, 1, true, false},
		{"ttl max", `{"persist":{"ttl":259200}}`, 259200, true, false},
		{"ttl max+1", `{"persist":{"ttl":259201}}`, 0, true, true},
		{"ttl 0", `{"persist":{"ttl":0}}`, 0, true, true},
		{"ttl negative", `{"persist":{"ttl":-1}}`, 0, true, true},
		{"ttl float", `{"persist":{"ttl":1.5}}`, 0, true, true},
		{"ttl float integral", `{"persist":{"ttl":60.0}}`, 0, true, true},
		{"ttl exponent", `{"persist":{"ttl":6e1}}`, 0, true, true},
		{"ttl string", `{"persist":{"ttl":"60"}}`, 0, true, true},
		{"ttl NaN token", `{"persist":{"ttl":NaN}}`, 0, true, true},
		{"ttl huge", `{"persist":{"ttl":99999999999999999999}}`, 0, true, true},
		{"persist zero", `{"persist":0}`, 0, true, true},
		{"persist string", `{"persist":"yes"}`, 0, true, true},
		{"persist array", `{"persist":[]}`, 0, true, true},
		{"garbage meta", `[1`, 0, true, true},
		{"meta array", `[]`, 0, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ttl, set, err := ParsePersist(json.RawMessage(c.meta))
			if (err != nil) != c.bad || (!c.bad && (ttl != c.ttl || set != c.set)) {
				t.Fatalf("ParsePersist(%s) = %d, %v, %v", c.meta, ttl, set, err)
			}
			if c.bad && !errors.Is(err, ErrInvalidTTL) {
				t.Fatalf("err = %v, want ErrInvalidTTL", err)
			}
		})
	}
}

type bcFix struct {
	*fix
	recips   []map[string]any
	recipErr error
	insertID string
	insertEr error
	inserts  [][]any
	recipArg [][]any
}

func newBcFix(t testing.TB, private bool) *bcFix {
	f := &bcFix{fix: newFix(t), insertID: "00000000-0000-0000-0000-0000000000aa"}
	base := f.db.handler
	f.db.handler = func(sql string, args []any) ([]map[string]any, error) {
		switch sql {
		case sqlRecipients:
			f.recipArg = append(f.recipArg, args)
			return f.recips, f.recipErr
		case sqlInsertMessage:
			f.inserts = append(f.inserts, args)
			if f.insertEr != nil {
				return nil, f.insertEr
			}
			return []map[string]any{{"id": f.insertID}}, nil
		}
		return base(sql, args)
	}
	f.sub = subRowFor("realtime:room", "1", "authenticated", testUA, private, nil)
	f.sub["can_write"], f.sub["can_persist"] = true, private
	f.recips = []map[string]any{
		{"topic": "realtime:room", "private": private, "conn_id": "c2", "join_ref": "9", "gateway_id": "gw1", "url": "http://gw1"},
		{"topic": "realtime:room", "private": private, "conn_id": "c3", "join_ref": "4", "gateway_id": "gw2", "url": "http://gw2"},
	}
	return f
}

func bcEv(payload any) realtime.Event {
	return frameEv("frame", testPK, "broadcast", "realtime:room", "1", "7", payload)
}

func bcast(event string, payload any, meta any) map[string]any {
	m := map[string]any{"type": "broadcast", "event": event, "payload": payload}
	if meta != nil {
		m["meta"] = meta
	}
	return m
}

func (f *bcFix) send(ev realtime.Event) realtime.Result { return f.event(ev) }

func ackErr(t testing.TB, res realtime.Result) string {
	t.Helper()
	status, resp := replyOf(t, res)
	if status != "error" {
		t.Fatalf("ack status %q, want error", status)
	}
	s, _ := resp["error"].(string)
	return s
}

func broadcastsTo(res realtime.Result) []realtime.Outbound {
	var out []realtime.Outbound
	for _, m := range res.Messages {
		if m.Event == "broadcast" {
			out = append(out, m)
		}
	}
	return out
}

func (f *bcFix) remote(url string) []realtime.Outbound {
	var out []realtime.Outbound
	for _, b := range f.sender.batches[url] {
		out = append(out, b.Messages...)
	}
	return out
}

func TestServePathWriteDeniedUnit(t *testing.T) {
	f := newBcFix(t, true)
	f.sub["can_write"], f.sub["ack"] = false, true
	res := f.send(bcEv(bcast("x", 1, nil)))
	if got := ackErr(t, res); got != "unauthorized" {
		t.Fatalf("ack = %q", got)
	}
	if len(f.recipArg)+len(f.inserts) != 0 || len(f.sender.batches) != 0 {
		t.Fatal("denied write must not query recipients, insert or send")
	}
}

func TestServePathDeliversLocalAndRemoteVerbatim(t *testing.T) {
	f := newBcFix(t, false)
	f.sub["ack"] = true
	raw := `{"type":"broadcast","event":"cursor","payload":{ "a" : "<&>", "n":1e2 }}`
	ev := bcEv(nil)
	ev.Frame.Payload = json.RawMessage(raw)
	res := f.send(ev)
	local := broadcastsTo(res)
	if len(local) != 1 || local[0].To[0].Conn != "c2" || local[0].To[0].JoinRef != "9" {
		t.Fatalf("local share = %+v", local)
	}
	want := `{"event":"cursor","payload":{ "a" : "<&>", "n":1e2 }}`
	if string(local[0].Data) != want {
		t.Fatalf("data = %s, want %s", local[0].Data, want)
	}
	remote := f.remote("http://gw2")
	if len(remote) != 1 || string(remote[0].Data) != want || remote[0].To[0].Conn != "c3" {
		t.Fatalf("remote share = %+v", remote)
	}
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("ack = %s", status)
	}
	if string(local[0].Meta) != "" {
		t.Fatalf("non-persisted message carries meta %s", local[0].Meta)
	}
}

func TestServePathSelfAndTopicArgs(t *testing.T) {
	for _, self := range []bool{false, true} {
		f := newBcFix(t, true)
		f.sub["self"] = self
		f.send(bcEv(bcast("x", nil, nil)))
		if len(f.recipArg) != 1 {
			t.Fatalf("recipient queries = %d, want 1", len(f.recipArg))
		}
		a := f.recipArg[0]
		if a[0].([]string)[0] != "realtime:room" || a[1].([]bool)[0] != true || a[2] != self || a[3] != "c1" {
			t.Fatalf("self=%v args = %v", self, a)
		}
	}
}

func TestServePathNoAckNoReply(t *testing.T) {
	f := newBcFix(t, false)
	res := f.send(bcEv(bcast("x", "p", nil)))
	for _, m := range res.Messages {
		if m.Event == "phx_reply" {
			t.Fatal("reply sent without ack")
		}
	}
}

func TestServePathNoRecipientsNoSend(t *testing.T) {
	f := newBcFix(t, false)
	f.recips = nil
	f.sub["ack"] = true
	res := f.send(bcEv(bcast("x", nil, nil)))
	if status, _ := replyOf(t, res); status != "ok" || len(f.sender.batches) != 0 || len(broadcastsTo(res)) != 0 {
		t.Fatalf("status=%s batches=%d", status, len(f.sender.batches))
	}
}

func TestServePathValidation(t *testing.T) {
	f := newBcFix(t, false)
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr("16")}}
	f.sub["ack"] = true
	cases := []struct {
		name, event string
		payload     any
		want        string
	}{
		{"empty event", "", 1, "invalid_event"},
		{"event 256 bytes", strings.Repeat("a", 256), 1, "invalid_event"},
		{"event 128 two-byte runes", strings.Repeat("é", 128), 1, "invalid_event"},
		{"payload over limit", "x", strings.Repeat("a", 20), "payload_size_exceeded"},
		{"event 255 ok", strings.Repeat("a", 255), 1, ""},
		{"payload at limit ok", "x", strings.Repeat("a", 14), ""},
		{"null payload ok", "x", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := f.send(bcEv(bcast(c.event, c.payload, nil)))
			if c.want == "" {
				if status, _ := replyOf(t, res); status != "ok" {
					t.Fatalf("status %s", status)
				}
				return
			}
			if got := ackErr(t, res); got != c.want {
				t.Fatalf("ack = %q, want %q", got, c.want)
			}
		})
	}
}

func TestServePathPayloadLimitCountsMetric(t *testing.T) {
	f := newBcFix(t, false)
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr("4")}}
	f.send(bcEv(bcast("x", "toolong", nil)))
	if len(f.sender.batches) != 0 {
		t.Fatal("oversize message was sent")
	}
}

func TestServePathBinary(t *testing.T) {
	f := newBcFix(t, false)
	ev := bcEv(nil)
	ev.Frame.Payload = json.RawMessage(`{"type":"broadcast","event":"bin"}`)
	ev.Frame.Binary, ev.Frame.PayloadB64 = true, base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 0xff})
	res := f.send(ev)
	local := broadcastsTo(res)
	if len(local) != 1 || local[0].BinaryB64 != ev.Frame.PayloadB64 || string(local[0].Data) != `{"event":"bin"}` {
		t.Fatalf("binary local = %+v", local)
	}
}

func TestServePathExpiredTokenUnauthorized(t *testing.T) {
	f := newBcFix(t, false)
	f.sub["ack"], f.sub["token_exp"] = true, time.Now().Add(-time.Second).Unix()
	if got := ackErr(t, f.send(bcEv(bcast("x", 1, nil)))); got != "unauthorized" {
		t.Fatalf("ack = %q", got)
	}
}

func TestServePathUnmatchedTopic(t *testing.T) {
	f := newBcFix(t, false)
	f.sub = nil
	res := f.send(bcEv(bcast("x", 1, nil)))
	if status, resp := replyOf(t, res); status != "error" || resp["reason"] != "unmatched topic" {
		t.Fatalf("got %s %v", status, resp)
	}
}

func TestServePathRecipientQueryFailsAcks(t *testing.T) {
	f := newBcFix(t, false)
	f.sub["ack"] = true
	f.recipErr = errors.New("db down")
	if got := ackErr(t, f.send(bcEv(bcast("x", 1, nil)))); got != "unable_to_connect_to_project" {
		t.Fatalf("ack = %q", got)
	}
}

func TestPersistedStoredAndMetaID(t *testing.T) {
	f := newBcFix(t, true)
	f.sub["ack"] = true
	res := f.send(bcEv(bcast("x", map[string]any{"k": 1}, map[string]any{"persist": map[string]any{"ttl": 60}})))
	if status, _ := replyOf(t, res); status != "ok" {
		t.Fatalf("status %s", status)
	}
	if len(f.inserts) != 1 {
		t.Fatalf("inserts = %d", len(f.inserts))
	}
	a := f.inserts[0]
	if a[0] != "room" || a[3] != "x" || a[4] != true || a[5] != 60 || a[1] != `{"k":1}` || a[2] != nil {
		t.Fatalf("insert args = %#v", a)
	}
	local := broadcastsTo(res)
	if len(local) != 1 || string(local[0].Meta) != `{"id":"`+f.insertID+`"}` {
		t.Fatalf("meta = %+v", local)
	}
	if f.db.ran(sqlEnsurePartition) != 1 {
		t.Fatal("insert path must ensure the partition first")
	}
}

func TestPersistDefaultTTL(t *testing.T) {
	f := newBcFix(t, true)
	f.send(bcEv(bcast("x", 1, map[string]any{"persist": true})))
	if f.inserts[0][5] != 259200 {
		t.Fatalf("ttl = %v", f.inserts[0][5])
	}
}

func TestPersistPublicDeliveredNotStored(t *testing.T) {
	f := newBcFix(t, false)
	f.sub["ack"] = true
	res := f.send(bcEv(bcast("x", 1, map[string]any{"persist": true})))
	if got := ackErr(t, res); got != "persistence_unauthorized" {
		t.Fatalf("ack = %q", got)
	}
	if len(f.inserts) != 0 || len(broadcastsTo(res)) != 1 || len(f.remote("http://gw2")) != 1 {
		t.Fatalf("inserts=%d delivered=%d", len(f.inserts), len(broadcastsTo(res)))
	}
	if broadcastsTo(res)[0].Meta != nil {
		t.Fatal("unstored message must not carry an id")
	}
}

func TestPersistWithoutPersistencePolicy(t *testing.T) {
	f := newBcFix(t, true)
	f.sub["ack"], f.sub["can_persist"] = true, false
	res := f.send(bcEv(bcast("x", 1, map[string]any{"persist": true})))
	if got := ackErr(t, res); got != "persistence_unauthorized" || len(f.inserts) != 0 || len(broadcastsTo(res)) != 1 {
		t.Fatalf("ack=%q inserts=%d", got, len(f.inserts))
	}
}

func TestPersistWithoutAckIsSilent(t *testing.T) {
	f := newBcFix(t, false)
	res := f.send(bcEv(bcast("x", 1, map[string]any{"persist": true})))
	for _, m := range res.Messages {
		if m.Event == "phx_reply" {
			t.Fatal("reply without ack")
		}
	}
	if len(broadcastsTo(res)) != 1 {
		t.Fatal("not delivered")
	}
}

func TestPersistInvalidTTLNotSent(t *testing.T) {
	for _, ttl := range []any{0, -1, 1.5, "60", 259201} {
		f := newBcFix(t, true)
		f.sub["ack"] = true
		res := f.send(bcEv(bcast("x", 1, map[string]any{"persist": map[string]any{"ttl": ttl}})))
		if got := ackErr(t, res); got != "persistence_invalid_ttl" {
			t.Fatalf("ttl %v: ack = %q", ttl, got)
		}
		if len(f.inserts)+len(f.recipArg) != 0 || len(broadcastsTo(res)) != 0 || len(f.sender.batches) != 0 {
			t.Fatalf("ttl %v: message was sent or stored", ttl)
		}
	}
}

func TestPersistInsertFailureStillDelivered(t *testing.T) {
	f := newBcFix(t, true)
	f.sub["ack"] = true
	f.insertEr = errors.New("disk full")
	res := f.send(bcEv(bcast("x", 1, map[string]any{"persist": true})))
	if got := ackErr(t, res); got != "persistence_failed" || len(broadcastsTo(res)) != 1 {
		t.Fatalf("ack=%q delivered=%d", got, len(broadcastsTo(res)))
	}
	if broadcastsTo(res)[0].Meta != nil {
		t.Fatal("failed insert must not carry an id")
	}
}

func TestPersistBinary(t *testing.T) {
	f := newBcFix(t, true)
	ev := bcEv(nil)
	ev.Frame.Payload = json.RawMessage(`{"type":"broadcast","event":"b","meta":{"persist":true}}`)
	ev.Frame.Binary, ev.Frame.PayloadB64 = true, base64.StdEncoding.EncodeToString([]byte{9, 8})
	f.send(ev)
	if b, _ := f.inserts[0][2].([]byte); len(f.inserts) != 1 || string(b) != "\x09\x08" || f.inserts[0][1] != nil {
		t.Fatalf("insert args = %#v", f.inserts)
	}
}

func TestBroadcastRESTSenderNilOrReadOnlyDenied(t *testing.T) {
	f := newBcFix(t, true)
	ctx := withHost(context.Background(), "h")
	if _, ack, err := broadcastOne(f.e.disp, ctx, nil, "room", true, "x", json.RawMessage(`1`), nil, 0); err != nil || ack != "unauthorized" {
		t.Fatalf("nil sender: ack=%q err=%v", ack, err)
	}
	if _, ack, err := broadcastOne(f.e.disp, ctx, &Sub{}, "room", true, "x", json.RawMessage(`1`), nil, 0); err != nil || ack != "unauthorized" {
		t.Fatalf("read-only sender: ack=%q err=%v", ack, err)
	}
}

func TestBroadcastRESTRoutesEverythingThroughSender(t *testing.T) {
	f := newBcFix(t, true)
	ctx := withHost(context.Background(), "h")
	from := &Sub{CanWrite: true, CanPersist: true, Private: true}
	id, ack, err := broadcastOne(f.e.disp, ctx, from, "room", true, "x", json.RawMessage(`{"a":1}`), nil, 30)
	if err != nil || ack != "" || id != f.insertID {
		t.Fatalf("id=%q ack=%q err=%v", id, ack, err)
	}
	if len(f.remote("http://gw1")) != 1 || len(f.remote("http://gw2")) != 1 {
		t.Fatal("REST send must reach both gateways via the sender")
	}
}

func TestBroadcastRESTDBErrorReturned(t *testing.T) {
	f := newBcFix(t, true)
	f.recipErr = errors.New("down")
	from := &Sub{CanWrite: true}
	if _, _, err := broadcastOne(f.e.disp, context.Background(), from, "room", true, "x", json.RawMessage(`1`), nil, 0); err == nil {
		t.Fatal("want error")
	}
}

func TestGrantFromAuthorize(t *testing.T) {
	cases := []struct {
		name                   string
		write                  []any
		wantWrite, wantPersist bool
	}{
		{"all", []any{true, true, true}, true, true},
		{"write only", []any{true, true, false}, true, false},
		{"persist without broadcast write", []any{false, true, true}, false, true},
		{"none", []any{false, false, false}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			f.authRead, f.authWrite = []any{true}, c.write
			res := f.event(joinEv(testPK, "realtime:room", map[string]any{"access_token": f.userToken(testUA, time.Hour), "config": map[string]any{"private": true}}))
			g := opsOf(res, "set")[0].Grant
			if g.Write != c.wantWrite || f.joins[0].CanWrite != c.wantWrite || f.joins[0].CanPersist != c.wantPersist {
				t.Fatalf("grant.Write=%v can_write=%v can_persist=%v", g.Write, f.joins[0].CanWrite, f.joins[0].CanPersist)
			}
		})
	}
}

func TestDispatchMessagesBatchesRecipientsOnce(t *testing.T) {
	f := newBcFix(t, true)
	f.recips = []map[string]any{
		{"topic": "realtime:a", "private": true, "conn_id": "c2", "join_ref": "1", "gateway_id": "gw1", "url": "http://gw1"},
		{"topic": "realtime:b", "private": true, "conn_id": "c3", "join_ref": "2", "gateway_id": "gw2", "url": "http://gw2"},
	}
	row := func(id, topic, event string, private bool, payload string) domain.Captured {
		return domain.Captured{Kind: 'B', Schema: "realtime", Table: "messages", New: json.RawMessage(
			`{"id":"` + id + `","topic":"` + topic + `","event":"` + event + `","private":` + map[bool]string{true: "true", false: "false"}[private] + `,"payload":` + payload + `,"binary_payload":null}`)}
	}
	f.e.Dispatch(context.Background(), "h", []domain.Captured{
		row("i1", "a", "e1", true, `{"v":1}`), row("i2", "a", "e2", true, `2`), row("i3", "b", "e3", true, `null`),
		row("i4", "nobody", "e4", true, `1`),
	}, nil)
	if len(f.recipArg) != 1 {
		t.Fatalf("recipient queries = %d, want 1 for all rows", len(f.recipArg))
	}
	a := f.recipArg[0]
	if a[2] != true || a[3] != "" || len(a[0].([]string)) != 3 {
		t.Fatalf("args = %v", a)
	}
	var got []string
	for _, url := range []string{"http://gw1", "http://gw2"} {
		for _, m := range f.remote(url) {
			got = append(got, string(m.Meta)+string(m.Data))
		}
	}
	if len(got) != 3 {
		t.Fatalf("delivered %v", got)
	}
	if !strings.Contains(strings.Join(got, "|"), `{"id":"i1"}{"event":"e1","payload":{"v":1}}`) {
		t.Fatalf("delivered %v", got)
	}
}

func TestDispatchMessagesBinaryOversizeAndBadRows(t *testing.T) {
	f := newBcFix(t, true)
	f.cfg.Realtime = &domain.Realtime{Limits: domain.RealtimeLimits{MaxPayload: ptr("8")}}
	f.recips = []map[string]any{{"topic": "realtime:a", "private": true, "conn_id": "c2", "join_ref": "1", "gateway_id": "gw2", "url": "http://gw2"}}
	mk := func(s string) domain.Captured { return domain.Captured{Kind: 'B', New: json.RawMessage(s)} }
	f.e.Dispatch(context.Background(), "h", []domain.Captured{
		mk(`{"id":"ok","topic":"a","event":"bin","private":true,"payload":null,"binary_payload":"AQID"}`),
		mk(`{"id":"big","topic":"a","event":"e","private":true,"payload":"0123456789","binary_payload":null}`),
		mk(`{"id":"bigbin","topic":"a","event":"e","private":true,"payload":null,"binary_payload":"AAECAwQFBgcICQ=="}`),
		mk(`not json`),
		mk(`{"id":"noev","topic":"a","event":"","private":true,"payload":1}`),
		mk(`{"id":"badb64","topic":"a","event":"e","private":true,"payload":null,"binary_payload":"!!"}`),
		mk(`{"id":"notopic","topic":"","event":"e","private":true,"payload":1}`),
	}, nil)
	msgs := f.remote("http://gw2")
	if len(msgs) != 1 || msgs[0].BinaryB64 != "AQID" || string(msgs[0].Meta) != `{"id":"ok"}` {
		t.Fatalf("delivered %+v", msgs)
	}
}

func TestDispatchMessagesQueryFailureNoPanic(t *testing.T) {
	f := newBcFix(t, true)
	f.recipErr = errors.New("down")
	f.e.Dispatch(context.Background(), "h", []domain.Captured{{Kind: 'B', New: json.RawMessage(`{"id":"x","topic":"a","event":"e","private":true,"payload":1}`)}}, nil)
	if len(f.sender.batches) != 0 {
		t.Fatal("sent despite failed recipient query")
	}
}

func TestDispatchMessagesPublicAndPrivateKeysDiffer(t *testing.T) {
	f := newBcFix(t, true)
	f.recips = []map[string]any{{"topic": "realtime:a", "private": false, "conn_id": "c2", "join_ref": "1", "gateway_id": "gw2", "url": "http://gw2"}}
	f.e.Dispatch(context.Background(), "h", []domain.Captured{
		{Kind: 'B', New: json.RawMessage(`{"id":"x","topic":"a","event":"e","private":true,"payload":1}`)},
		{Kind: 'B', New: json.RawMessage(`{"id":"y","topic":"a","event":"e","private":false,"payload":1}`)},
	}, nil)
	msgs := f.remote("http://gw2")
	if len(msgs) != 1 || string(msgs[0].Meta) != `{"id":"y"}` {
		t.Fatalf("a private message reached a public subscriber: %+v", msgs)
	}
}

func TestServePathZeroByteBinary(t *testing.T) {
	f := newBcFix(t, false)
	ev := bcEv(nil)
	ev.Frame.Payload = json.RawMessage(`{"type":"broadcast","event":"empty"}`)
	ev.Frame.Binary, ev.Frame.PayloadB64 = true, ""
	local := broadcastsTo(f.send(ev))
	if len(local) != 1 || !local[0].Binary || local[0].BinaryB64 != "" || string(local[0].Data) != `{"event":"empty"}` {
		t.Fatalf("local = %+v", local)
	}
	if r := f.remote("http://gw2"); len(r) != 1 || !r[0].Binary {
		t.Fatalf("remote = %+v", r)
	}
}

func TestDispatchMessagesZeroByteBinary(t *testing.T) {
	f := newBcFix(t, true)
	f.recips = []map[string]any{{"topic": "realtime:a", "private": true, "conn_id": "c2", "join_ref": "1", "gateway_id": "gw2", "url": "http://gw2"}}
	f.e.Dispatch(context.Background(), "h", []domain.Captured{
		{Kind: 'B', New: json.RawMessage(`{"id":"z","topic":"a","event":"e","private":true,"payload":null,"binary_payload":""}`)},
	}, nil)
	if m := f.remote("http://gw2"); len(m) != 1 || !m[0].Binary || string(m[0].Data) != `{"event":"e"}` {
		t.Fatalf("delivered %+v", m)
	}
}

func TestBroadcastRejectsInvalidJSON(t *testing.T) {
	f := newBcFix(t, true)
	from := &Sub{CanWrite: true}
	for _, bad := range []string{`{"a":`, `NaN`, `1 2`} {
		if _, ack, err := broadcastOne(f.e.disp, context.Background(), from, "room", true, "x", json.RawMessage(bad), nil, 0); err != nil || ack != "invalid_payload" {
			t.Fatalf("%s: ack=%q err=%v", bad, ack, err)
		}
	}
	if len(f.recipArg) != 0 {
		t.Fatal("invalid payload reached the database")
	}
}

func TestParsePersistTTL(t *testing.T) {
	n := func(v int) *int { return &v }
	ok := []struct {
		persist bool
		ttl     *int
		want    int
	}{{false, nil, 0}, {false, n(5), 0}, {true, nil, 259200}, {true, n(1), 1}, {true, n(259200), 259200}}
	for _, c := range ok {
		if got, err := ParsePersistTTL(c.persist, c.ttl); err != nil || got != c.want {
			t.Errorf("(%v,%v) = %d, %v; want %d", c.persist, c.ttl, got, err, c.want)
		}
	}
	for _, v := range []int{0, 259201, -5} {
		if _, err := ParsePersistTTL(true, n(v)); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("ttl %d: err = %v", v, err)
		}
	}
}

func TestBroadcastManyOneRecipientsQueryAndVerbatim(t *testing.T) {
	f := newBcFix(t, true)
	ok := &Sub{CanWrite: true, CanPersist: true, Self: true, Private: true}
	denied := &Sub{CanWrite: false}
	sends := []send{
		{From: ok, Topic: "room", Private: true, Event: "a", Data: json.RawMessage(`{ "x" : 1 }`)},
		{From: ok, Topic: "room", Private: true, Event: "b", Bin: []byte{1, 2}},
		{From: denied, Topic: "room", Private: true, Event: "c", Data: json.RawMessage(`{}`)},
		{From: ok, Topic: "room", Private: true, Event: "", Data: json.RawMessage(`{}`)},
		{From: ok, Topic: "room", Private: true, Event: "p", Data: json.RawMessage(`{}`), TTL: 60},
	}
	res, err := f.e.disp.broadcastMany(context.Background(), sends)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"", "", "unauthorized", "invalid_event", ""}
	for i, w := range want {
		if res[i].AckErr != w {
			t.Errorf("result %d ackErr = %q, want %q", i, res[i].AckErr, w)
		}
	}
	if res[4].ID != f.insertID || res[0].ID != "" {
		t.Errorf("ids = %q / %q", res[4].ID, res[0].ID)
	}
	if len(f.recipArg) != 1 || !f.recipArg[0][2].(bool) {
		t.Fatalf("recipient queries = %v, want 1 with self=true", f.recipArg)
	}
	got := f.remote("http://gw2")
	var datas []string
	for _, b := range got {
		datas = append(datas, string(b.Data))
	}
	if len(datas) != 3 || !strings.Contains(datas[0], `{ "x" : 1 }`) {
		t.Fatalf("delivered = %v", datas)
	}
}

func TestBroadcastManyAllRejectedSkipsRecipients(t *testing.T) {
	f := newBcFix(t, true)
	res, err := f.e.disp.broadcastMany(context.Background(), []send{{From: &Sub{}, Topic: "room", Event: "a", Data: json.RawMessage(`{}`)}})
	if err != nil || res[0].AckErr != "unauthorized" || len(f.recipArg) != 0 {
		t.Fatalf("res %v err %v recip %d", res, err, len(f.recipArg))
	}
	if res, err := f.e.disp.broadcastMany(context.Background(), nil); err != nil || len(res) != 0 {
		t.Fatalf("empty: %v %v", res, err)
	}
}

func TestBroadcastManyRecipientsErrorSurfaces(t *testing.T) {
	f := newBcFix(t, false)
	f.recipErr = errors.New("db down")
	_, err := f.e.disp.broadcastMany(context.Background(), []send{{From: &Sub{CanWrite: true}, Topic: "room", Event: "a", Data: json.RawMessage(`{}`)}})
	if err == nil {
		t.Fatal("want error")
	}
}

func broadcastOne(d *dispatcher, ctx context.Context, from *Sub, topic string, private bool, event string, data json.RawMessage, bin []byte, persistTTL int) (string, string, error) {
	id, ack, _, err := d.broadcast(ctx, "", from, topic, private, event, data, bin, persistTTL)
	return id, ack, err
}
