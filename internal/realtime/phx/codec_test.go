package phx

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

type vector struct {
	Name      string `json:"name"`
	JoinRef   string `json:"join_ref"`
	Ref       string `json:"ref"`
	Topic     string `json:"topic"`
	UserEvent string `json:"user_event"`
	JSON      bool   `json:"json"`
	Meta      string `json:"meta"`
	PayloadHx string `json:"payload_hex"`
	FrameHx   string `json:"frame_hex"`
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadVectors(t *testing.T) map[string]vector {
	t.Helper()
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var list []vector
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	m := map[string]vector{}
	for _, v := range list {
		m[v.Name] = v
	}
	return m
}

func assertBinaryVector(t *testing.T, v vector) {
	t.Helper()
	m, err := Decode(V2, unhex(t, v.FrameHx), true)
	if err != nil {
		t.Fatalf("%s: %v", v.Name, err)
	}
	if m.JoinRef == nil || *m.JoinRef != v.JoinRef || m.Ref == nil || *m.Ref != v.Ref {
		t.Errorf("%s: refs = %v %v", v.Name, m.JoinRef, m.Ref)
	}
	if m.Topic != v.Topic || m.Event != "broadcast" {
		t.Errorf("%s: topic/event = %q %q", v.Name, m.Topic, m.Event)
	}
	if m.Payload != nil || m.Bin == nil {
		t.Fatalf("%s: payload/bin = %v %v", v.Name, m.Payload, m.Bin)
	}
	if m.Bin.UserEvent != v.UserEvent || m.Bin.JSON != v.JSON || string(m.Bin.Meta) != v.Meta {
		t.Errorf("%s: bin = %+v", v.Name, m.Bin)
	}
	if !bytes.Equal(m.Bin.Payload, unhex(t, v.PayloadHx)) {
		t.Errorf("%s: payload = %x", v.Name, m.Bin.Payload)
	}
}

func TestDecodeV1Object(t *testing.T) {
	m, err := Decode(V1, []byte(`{"join_ref":"1","ref":"2","topic":"realtime:a","event":"phx_join","payload":{"x":1}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if *m.JoinRef != "1" || *m.Ref != "2" || m.Topic != "realtime:a" || m.Event != "phx_join" || string(m.Payload) != `{"x":1}` {
		t.Fatalf("got %+v", m)
	}
}

func TestDecodeV1NullRefsAndMissingPayload(t *testing.T) {
	m, err := Decode(V1, []byte(`{"join_ref":null,"topic":"phoenix","event":"heartbeat"}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if m.JoinRef != nil || m.Ref != nil || m.Payload != nil {
		t.Fatalf("got %+v", m)
	}
}

func TestDecodeV2Array(t *testing.T) {
	m, err := Decode(V2, []byte(`["1","2","realtime:a","phx_join",{}]`), false)
	if err != nil {
		t.Fatal(err)
	}
	if *m.JoinRef != "1" || *m.Ref != "2" || m.Topic != "realtime:a" || m.Event != "phx_join" || string(m.Payload) != "{}" {
		t.Fatalf("got %+v", m)
	}
}

func TestDecodeV2NullRefs(t *testing.T) {
	m, err := Decode(V2, []byte(`[null,null,"phoenix","heartbeat",{}]`), false)
	if err != nil {
		t.Fatal(err)
	}
	if m.JoinRef != nil || m.Ref != nil {
		t.Fatalf("refs not nil: %+v", m)
	}
}

func TestDecodeV2NullPayload(t *testing.T) {
	m, err := Decode(V2, []byte(`[null,null,"t","e",null]`), false)
	if err != nil {
		t.Fatal(err)
	}
	if string(m.Payload) != "null" {
		t.Fatalf("payload = %q", m.Payload)
	}
}

func TestDecodeTextMalformed(t *testing.T) {
	cases := map[string]struct{ vsn, in string }{
		"empty":            {V2, ``},
		"not json":         {V2, `nope`},
		"v2 object":        {V2, `{"topic":"a"}`},
		"v1 array":         {V1, `["1","2","a","e",{}]`},
		"arity 4":          {V2, `["1","2","a","e"]`},
		"arity 6":          {V2, `["1","2","a","e",{},1]`},
		"numeric ref":      {V2, `["1",2,"a","e",{}]`},
		"numeric topic":    {V2, `["1","2",5,"e",{}]`},
		"null event":       {V2, `["1","2","a",null,{}]`},
		"v1 numeric ref":   {V1, `{"ref":2,"topic":"a","event":"e"}`},
		"v1 missing topic": {V1, `{"event":"e"}`},
		"trailing junk":    {V2, `["1","2","a","e",{}] x`},
	}
	for name, c := range cases {
		if _, err := Decode(c.vsn, []byte(c.in), false); err != ErrMalformed {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestDecodeUnknownVsn(t *testing.T) {
	if _, err := Decode("3.0.0", []byte(`[]`), false); err != ErrMalformed {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeBinaryKind3JSON(t *testing.T) { assertBinaryVector(t, loadVectors(t)["json"]) }
func TestDecodeBinaryKind3Raw(t *testing.T)  { assertBinaryVector(t, loadVectors(t)["raw"]) }
func TestDecodeBinaryEmptyPayload(t *testing.T) {
	v := loadVectors(t)["empty"]
	assertBinaryVector(t, v)
	m, _ := Decode(V2, unhex(t, v.FrameHx), true)
	if len(m.Bin.Payload) != 0 {
		t.Fatalf("payload = %x", m.Bin.Payload)
	}
}

func TestDecodeBinaryMeta(t *testing.T) {
	vs := loadVectors(t)
	assertBinaryVector(t, vs["persist_true"])
	assertBinaryVector(t, vs["persist_ttl"])
}

func TestDecodeBinaryUnicode(t *testing.T) {
	vs := loadVectors(t)
	assertBinaryVector(t, vs["unicode_topic"])
	assertBinaryVector(t, vs["unicode_event"])
	if len(vs["unicode_topic"].Topic) == len([]rune(vs["unicode_topic"].Topic)) {
		t.Fatal("vector should be multi-byte")
	}
}

func TestDecodeBinaryTruncated(t *testing.T) {
	for name, v := range loadVectors(t) {
		frame := unhex(t, v.FrameHx)
		hdrEnd := 7 + len(v.JoinRef) + len(v.Ref) + len(v.Topic) + len(v.UserEvent) + len(v.Meta)
		for n := 0; n < hdrEnd; n++ {
			if _, err := Decode(V2, frame[:n], true); err != ErrMalformed {
				t.Fatalf("%s prefix %d: err = %v", name, n, err)
			}
		}
		if _, err := Decode(V2, frame[:hdrEnd], true); (err != nil) == !v.JSON {
			t.Fatalf("%s header-only: raw decodes, empty json is malformed; json=%v err=%v", name, v.JSON, err)
		}
	}
}

func TestDecodeBinarySizeOverrun(t *testing.T) {
	frame := unhex(t, loadVectors(t)["json"].FrameHx)
	for idx := 1; idx <= 5; idx++ {
		bad := append([]byte(nil), frame...)
		bad[idx] = 255
		if _, err := Decode(V2, bad, true); err != ErrMalformed {
			t.Errorf("size byte %d: err = %v", idx, err)
		}
	}
}

func TestDecodeBinaryBadEncodingByte(t *testing.T) {
	bad := unhex(t, loadVectors(t)["json"].FrameHx)
	bad[6] = 2
	if _, err := Decode(V2, bad, true); err != ErrMalformed {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeBinaryOnV1(t *testing.T) {
	if _, err := Decode(V1, unhex(t, loadVectors(t)["json"].FrameHx), true); err != ErrMalformed {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeUnknownKind(t *testing.T) {
	for _, k := range []byte{0, 1, 2, 4, 9, 255} {
		if _, err := Decode(V2, []byte{k, 0, 0, 0, 0, 0, 1}, true); err != ErrMalformed {
			t.Errorf("kind %d: err = %v", k, err)
		}
	}
}

func TestDecodeInvalidUTF8(t *testing.T) {
	for _, field := range []string{"topic", "event", "ref"} {
		frame := []byte{3, 0, 0, 0, 0, 0, 1}
		switch field {
		case "topic":
			frame[3] = 1
		case "event":
			frame[4] = 1
		case "ref":
			frame[2] = 1
		}
		frame = append(frame, 0xff)
		if _, err := Decode(V2, frame, true); err != ErrMalformed {
			t.Errorf("%s: err = %v", field, err)
		}
	}
}

func TestDecodeBinaryZeroLengthRefs(t *testing.T) {
	m, err := Decode(V2, []byte{3, 0, 0, 1, 1, 0, 1, 't', 'e', '{', '}'}, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.JoinRef != nil || m.Ref != nil || m.Topic != "t" || m.Bin.UserEvent != "e" || m.Bin.Meta != nil || string(m.Bin.Payload) != "{}" {
		t.Fatalf("got %+v %+v", m, m.Bin)
	}
}

func TestDecodeBinaryPayloadIsCopy(t *testing.T) {
	frame := unhex(t, loadVectors(t)["raw"].FrameHx)
	m, _ := Decode(V2, frame, true)
	frame[len(frame)-1] = 0x42
	if m.Bin.Payload[len(m.Bin.Payload)-1] == 0x42 {
		t.Fatal("payload aliases input buffer")
	}
}

// decodeUserBroadcastRef ports realtime-js _decodeUserBroadcast.
func decodeUserBroadcastRef(b []byte) (topic, event, meta string, jsonEnc bool, payload []byte) {
	ts, es, ms, enc := int(b[1]), int(b[2]), int(b[3]), b[4]
	off := 5
	topic = string(b[off : off+ts])
	off += ts
	event = string(b[off : off+es])
	off += es
	meta = string(b[off : off+ms])
	off += ms
	return topic, event, meta, enc == 1, b[off:]
}

func TestEncodeKind4RoundTripWithRealtimeJSVectors(t *testing.T) {
	for name, v := range loadVectors(t) {
		meta := json.RawMessage(nil)
		if v.Meta != "" {
			meta = json.RawMessage(v.Meta)
		}
		out, err := EncodeUserBroadcast(v.Topic, v.UserEvent, meta, unhex(t, v.PayloadHx), v.JSON)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if out[0] != 4 {
			t.Fatalf("%s: kind = %d", name, out[0])
		}
		topic, event, gotMeta, isJSON, payload := decodeUserBroadcastRef(out)
		if topic != v.Topic || event != v.UserEvent || gotMeta != v.Meta || isJSON != v.JSON || !bytes.Equal(payload, unhex(t, v.PayloadHx)) {
			t.Errorf("%s: %q %q %q %v %x", name, topic, event, gotMeta, isJSON, payload)
		}
	}
}

func TestEncodeKind4Golden(t *testing.T) {
	out, err := EncodeUserBroadcast("t", "e", json.RawMessage(`{"a":1}`), []byte(`{}`), true)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte{4, 1, 1, 7, 1}, []byte(`te{"a":1}{}`)...)
	if !bytes.Equal(out, want) {
		t.Fatalf("got %x want %x", out, want)
	}
}

func TestEncodeKind4EmptyAndNilPayload(t *testing.T) {
	out, err := EncodeUserBroadcast("t", "e", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, []byte{4, 1, 1, 0, 0, 't', 'e'}) {
		t.Fatalf("got %x", out)
	}
}

func TestEncodeKind4Over255(t *testing.T) {
	long := strings.Repeat("a", 256)
	ok := strings.Repeat("a", 255)
	if _, err := EncodeUserBroadcast(ok, ok, json.RawMessage(strings.Repeat(" ", 255)), nil, false); err != nil {
		t.Fatalf("255 should pass: %v", err)
	}
	if _, err := EncodeUserBroadcast(long, "e", nil, nil, false); !errors.Is(err, ErrFieldTooLong) {
		t.Error("topic 256 accepted")
	}
	if _, err := EncodeUserBroadcast("t", long, nil, nil, false); err == nil {
		t.Error("event 256 accepted")
	}
	if _, err := EncodeUserBroadcast("t", "e", json.RawMessage(long), nil, false); err == nil {
		t.Error("meta 256 accepted")
	}
	if _, err := EncodeUserBroadcast(strings.Repeat("é", 128), "e", nil, nil, false); err == nil {
		t.Error("128 two-byte runes (256 bytes) accepted")
	}
}

func TestEncodeTextV1V2Golden(t *testing.T) {
	m := Msg{JoinRef: ptr("1"), Ref: ptr("2"), Topic: "realtime:a", Event: "phx_reply", Payload: json.RawMessage(`{"status":"ok"}`)}
	v2, err := EncodeText(V2, m)
	if err != nil || string(v2) != `["1","2","realtime:a","phx_reply",{"status":"ok"}]` {
		t.Fatalf("v2 = %s %v", v2, err)
	}
	v1, err := EncodeText(V1, m)
	if err != nil || string(v1) != `{"join_ref":"1","ref":"2","topic":"realtime:a","event":"phx_reply","payload":{"status":"ok"}}` {
		t.Fatalf("v1 = %s %v", v1, err)
	}
}

func TestEncodeTextNilRefsAndPayload(t *testing.T) {
	m := Msg{Topic: "phoenix", Event: "phx_reply"}
	v2, _ := EncodeText(V2, m)
	if string(v2) != `[null,null,"phoenix","phx_reply",{}]` {
		t.Fatalf("v2 = %s", v2)
	}
	v1, _ := EncodeText(V1, m)
	if string(v1) != `{"join_ref":null,"ref":null,"topic":"phoenix","event":"phx_reply","payload":{}}` {
		t.Fatalf("v1 = %s", v1)
	}
}

func TestEncodeTextEscapesAndUnicode(t *testing.T) {
	m := Msg{Topic: "realtime:café\"☕", Event: "😀\n", Payload: json.RawMessage(`{}`)}
	for _, vsn := range []string{V1, V2} {
		out, err := EncodeText(vsn, m)
		if err != nil {
			t.Fatal(err)
		}
		back, err := Decode(vsn, out, false)
		if err != nil || back.Topic != m.Topic || back.Event != m.Event {
			t.Fatalf("%s round trip: %+v %v", vsn, back, err)
		}
	}
}

func TestEncodeTextInvalidPayloadAndVsn(t *testing.T) {
	if _, err := EncodeText(V2, Msg{Topic: "t", Event: "e", Payload: json.RawMessage(`{bad`)}); err == nil {
		t.Error("invalid payload accepted")
	}
	if _, err := EncodeText("9.9.9", Msg{Topic: "t", Event: "e"}); err == nil {
		t.Error("bad vsn accepted")
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(V2, []byte(`["1","2","t","e",{}]`), false)
	f.Add(V1, []byte(`{"topic":"t","event":"e"}`), false)
	if raw, err := os.ReadFile("testdata/vectors.json"); err == nil {
		var list []vector
		if json.Unmarshal(raw, &list) == nil {
			for _, v := range list {
				if b, err := hex.DecodeString(v.FrameHx); err == nil {
					f.Add(V2, b, true)
				}
			}
		}
	}
	f.Fuzz(func(t *testing.T, vsn string, data []byte, binary bool) {
		m, err := Decode(vsn, data, binary)
		if err == nil && m.Bin != nil && len(m.Bin.Payload) > len(data) {
			t.Fatal("payload longer than input")
		}
	})
}

func TestDecodeBinaryInvalidJSON(t *testing.T) {
	good := loadVectors(t)["persist_true"]
	frame := unhex(t, good.FrameHx)
	bad := append(bytes.Clone(frame[:len(frame)-len(unhex(t, good.PayloadHx))]), "notjson"...)
	if _, err := Decode(V2, bad, true); err != ErrMalformed {
		t.Errorf("invalid json payload: err = %v", err)
	}
	empty := frame[:len(frame)-len(unhex(t, good.PayloadHx))]
	if _, err := Decode(V2, empty, true); err != ErrMalformed {
		t.Errorf("empty json payload: err = %v", err)
	}
	badMeta := []byte{3, 0, 0, 1, 1, 4, 1, 't', 'e', 'n', 'o', 'p', 'e', '{', '}'}
	if _, err := Decode(V2, badMeta, true); err != ErrMalformed {
		t.Errorf("invalid meta: err = %v", err)
	}
	rawOK := []byte{3, 0, 0, 1, 1, 0, 0, 't', 'e', 'n', 'o', 't', 'j', 's', 'o', 'n'}
	if _, err := Decode(V2, rawOK, true); err != nil {
		t.Errorf("raw payload must not be json-validated: %v", err)
	}
}

func TestEncodeKind4InvalidJSONPayload(t *testing.T) {
	for _, p := range [][]byte{nil, {}, []byte("notjson")} {
		if _, err := EncodeUserBroadcast("t", "e", nil, p, true); err == nil {
			t.Errorf("payload %q accepted", p)
		}
	}
}
