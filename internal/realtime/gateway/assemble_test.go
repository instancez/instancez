package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

func pgMsg(data string, to ...realtime.Recipient) realtime.Outbound {
	return realtime.Outbound{Event: "postgres_changes", Data: json.RawMessage(data), To: to}
}

func mustFrame(t *testing.T, a *assembled, vsn string, r realtime.Recipient) outFrame {
	t.Helper()
	f, err := a.frame(vsn, r)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAssemblePostgresChangesPerRecipientIDs(t *testing.T) {
	data := `{"schema":"public",  "record":{"id": 1, "n":[1, 2]}}`
	a := newAssembled(pgMsg(data))
	cases := []struct {
		name string
		r    realtime.Recipient
		v2   string
		v1   string
	}{
		{"two ids", realtime.Recipient{Topic: "realtime:room", JoinRef: "1", IDs: []int{1, 2}},
			`["1",null,"realtime:room","postgres_changes",{"ids":[1,2],"data":` + data + `}]`,
			`{"join_ref":"1","ref":null,"topic":"realtime:room","event":"postgres_changes","payload":{"ids":[1,2],"data":` + data + `}}`},
		{"other id and ref", realtime.Recipient{Topic: "realtime:room", JoinRef: "7", Ref: "9", IDs: []int{31337}},
			`["7","9","realtime:room","postgres_changes",{"ids":[31337],"data":` + data + `}]`,
			`{"join_ref":"7","ref":"9","topic":"realtime:room","event":"postgres_changes","payload":{"ids":[31337],"data":` + data + `}}`},
		{"no ids", realtime.Recipient{Topic: "t", JoinRef: "1"},
			`["1",null,"t","postgres_changes",{"ids":[],"data":` + data + `}]`,
			`{"join_ref":"1","ref":null,"topic":"t","event":"postgres_changes","payload":{"ids":[],"data":` + data + `}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mustFrame(t, a, phx.V2, c.r); string(got.data) != c.v2 || got.binary {
				t.Errorf("v2 got %s", got.data)
			}
			if got := mustFrame(t, a, phx.V1, c.r); string(got.data) != c.v1 || got.binary {
				t.Errorf("v1 got %s", got.data)
			}
		})
	}
}

func TestAssembleGenericEventsAndEscaping(t *testing.T) {
	a := newAssembled(realtime.Outbound{Event: "phx_reply", Data: json.RawMessage(`{"status":"ok","response":{}}`)})
	got := mustFrame(t, a, phx.V2, realtime.Recipient{Topic: "realtime:a\"b\\c\né <&>", JoinRef: "1", Ref: "2"})
	var parts []json.RawMessage
	if err := json.Unmarshal(got.data, &parts); err != nil || len(parts) != 5 {
		t.Fatalf("invalid frame %s: %v", got.data, err)
	}
	var topic string
	_ = json.Unmarshal(parts[2], &topic)
	if topic != "realtime:a\"b\\c\né <&>" {
		t.Errorf("topic round trip: %q", topic)
	}
	if string(parts[4]) != `{"status":"ok","response":{}}` {
		t.Errorf("payload %s", parts[4])
	}

	empty := newAssembled(realtime.Outbound{Event: "phx_close"})
	got = mustFrame(t, empty, phx.V2, realtime.Recipient{Topic: "t"})
	if string(got.data) != `[null,null,"t","phx_close",{}]` {
		t.Errorf("empty data: %s", got.data)
	}
	if _, err := newAssembled(realtime.Outbound{Event: "system", Data: json.RawMessage(`{}`)}).frame("3.0.0", realtime.Recipient{Topic: "t"}); err == nil {
		t.Error("unsupported vsn must error")
	}
}

func decodeKind4(t *testing.T, b []byte) (topic, event, meta string, enc byte, payload []byte) {
	t.Helper()
	if len(b) < 5 || b[0] != 4 {
		t.Fatalf("not kind 4: %v", b)
	}
	tl, el, ml := int(b[1]), int(b[2]), int(b[3])
	off := 5
	topic = string(b[off : off+tl])
	event = string(b[off+tl : off+tl+el])
	meta = string(b[off+tl+el : off+tl+el+ml])
	return topic, event, meta, b[4], b[off+tl+el+ml:]
}

func TestAssembleBroadcastV1V2(t *testing.T) {
	jsonMsg := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{"event":"cursor","payload":{"x": 1}}`), Meta: json.RawMessage(`{"id":"m1"}`)}
	r := realtime.Recipient{Topic: "realtime:room", JoinRef: "3", Ref: "4"}

	t.Run("v2 json is kind 4", func(t *testing.T) {
		f := mustFrame(t, newAssembled(jsonMsg), phx.V2, r)
		if !f.binary {
			t.Fatal("kind 4 must be a binary frame")
		}
		topic, event, meta, enc, payload := decodeKind4(t, f.data)
		if topic != "realtime:room" || event != "cursor" || meta != `{"id":"m1"}` || enc != 1 || string(payload) != `{"x": 1}` {
			t.Errorf("%q %q %q %d %q", topic, event, meta, enc, payload)
		}
		back, err := phx.Decode(phx.V2, f.data, true)
		_ = back
		if err == nil {
			t.Error("kind 4 is server to client only")
		}
	})
	t.Run("v1 json is object", func(t *testing.T) {
		f := mustFrame(t, newAssembled(jsonMsg), phx.V1, r)
		want := `{"join_ref":"3","ref":"4","topic":"realtime:room","event":"broadcast","payload":{"type":"broadcast","event":"cursor","payload":{"x": 1},"meta":{"id":"m1"}}}`
		if f.binary || string(f.data) != want {
			t.Errorf("got %s", f.data)
		}
	})
	t.Run("v1 without meta", func(t *testing.T) {
		m := jsonMsg
		m.Meta = nil
		f := mustFrame(t, newAssembled(m), phx.V1, r)
		if strings.Contains(string(f.data), `"meta"`) {
			t.Errorf("meta must be omitted: %s", f.data)
		}
	})
	bin := []byte{0, 1, 2, 255}
	binMsg := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{"event":"blob"}`), BinaryB64: base64.StdEncoding.EncodeToString(bin)}
	t.Run("v2 binary payload", func(t *testing.T) {
		f := mustFrame(t, newAssembled(binMsg), phx.V2, r)
		_, event, meta, enc, payload := decodeKind4(t, f.data)
		if event != "blob" || meta != "" || enc != 0 || !bytes.Equal(payload, bin) {
			t.Errorf("%q %q %d %v", event, meta, enc, payload)
		}
	})
	t.Run("zero-byte binary flag", func(t *testing.T) {
		m := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{"event":"empty"}`), Binary: true}
		f := mustFrame(t, newAssembled(m), phx.V2, r)
		_, event, _, enc, payload := decodeKind4(t, f.data)
		if event != "empty" || enc != 0 || len(payload) != 0 {
			t.Errorf("%q %d %v", event, enc, payload)
		}
		if _, err := newAssembled(m).frame(phx.V1, r); !errors.Is(err, errBinaryOnV1) {
			t.Errorf("v1 must skip, got %v", err)
		}
	})
	t.Run("v1 binary is skipped", func(t *testing.T) {
		_, err := newAssembled(binMsg).frame(phx.V1, r)
		if !errors.Is(err, errBinaryOnV1) {
			t.Errorf("want errBinaryOnV1, got %v", err)
		}
	})
	t.Run("invalid inputs error", func(t *testing.T) {
		bad := []realtime.Outbound{
			{Event: "broadcast", Data: json.RawMessage(`not json`)},
			{Event: "broadcast", Data: json.RawMessage(`{"event":"x"}`), BinaryB64: "!!!"},
			{Event: "broadcast", Data: json.RawMessage(`{"payload":1}`)},
			{Event: "broadcast", Data: json.RawMessage(`{"event":"x"}`), Meta: json.RawMessage(`"` + strings.Repeat("m", 300) + `"`)},
			{Event: "broadcast"},
		}
		for i, m := range bad {
			if _, err := newAssembled(m).frame(phx.V2, r); err == nil {
				t.Errorf("case %d: want error", i)
			}
		}
	})
}

func TestAssembleSharedPayloadEncodedOncePerVsn(t *testing.T) {
	msg := func(n int) *assembled {
		m := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{"event":"cursor","payload":{"x":1,"y":[1,2,3]}}`), Meta: json.RawMessage(`{"id":"m"}`)}
		for i := 0; i < n; i++ {
			m.To = append(m.To, realtime.Recipient{Topic: "realtime:room", JoinRef: "1"})
		}
		return newAssembled(m)
	}
	run := func(vsn string, n int) float64 {
		return testing.AllocsPerRun(20, func() {
			a := msg(n)
			for _, r := range a.m.To {
				if _, err := a.frame(vsn, r); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, vsn := range []string{phx.V1, phx.V2} {
		small, large := run(vsn, 1), run(vsn, 101)
		perRecipient := (large - small) / 100
		// recipients themselves cost allocs in msg(); the encode must add at most one buffer each
		if perRecipient > 3 {
			t.Errorf("vsn %s: %.1f allocs per extra recipient (small=%.0f large=%.0f)", vsn, perRecipient, small, large)
		}
	}
	a := msg(2)
	f1 := mustFrame(t, a, phx.V2, a.m.To[0])
	f2 := mustFrame(t, a, phx.V2, a.m.To[1])
	if &f1.data[0] != &f2.data[0] {
		t.Error("v2 broadcast for the same topic must reuse one encoded frame")
	}
}

func TestAssembleBroadcastEncodeErrorCachedPerTopic(t *testing.T) {
	m := realtime.Outbound{Event: "broadcast", Data: json.RawMessage(`{"event":"x","payload":1}`), Meta: json.RawMessage(`"` + strings.Repeat("m", 300) + `"`)}
	a := newAssembled(m)
	for i := 0; i < 3; i++ {
		if _, err := a.frame(phx.V2, realtime.Recipient{Topic: "t"}); !errors.Is(err, phx.ErrFieldTooLong) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if len(a.kind4) != 1 {
		t.Errorf("error must be cached once per topic, cache has %d", len(a.kind4))
	}
}
