package realtime

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestContractVersionCheck(t *testing.T) {
	for _, v := range []int{0, 2, -1} {
		if err := CheckVersion(v); !errors.Is(err, ErrContractVersion) {
			t.Errorf("v=%d: %v", v, err)
		}
	}
	if err := CheckVersion(1); err != nil {
		t.Error(err)
	}
}

func TestWireJSONGolden(t *testing.T) {
	res := Result{V: 1,
		Messages: []Outbound{{Event: "postgres_changes", Data: json.RawMessage(`{"a":1}`),
			To: []Recipient{{Conn: "c1", Topic: "realtime:room", JoinRef: "1", IDs: []int{31337}}}}},
		Channels: []ChannelOp{
			{Op: "set", Conn: "c1", Topic: "realtime:room", JoinRef: "1", Grant: &Grant{Private: true, Read: true, Exp: 5, Vsn: "2.0.0", Fanout: "local", Limits: Limits{MessagesPerSecond: 100, MaxPayload: 3072000}}},
			{Op: "fanout", Topic: "realtime:room", Private: true, Fanout: "serve"}},
		Reject: &Reject{Status: 401, Error: "API key is missing"},
		Limits: &Limits{MaxConnections: 200, MessagesPerSecond: 100, MaxPayload: 3072000, ChannelsPerConnection: 100},
	}
	wantRes := `{"v":1,"messages":[{"event":"postgres_changes","data":{"a":1},"to":[{"c":"c1","t":"realtime:room","j":"1","i":[31337]}]}],` +
		`"channels":[{"op":"set","conn":"c1","topic":"realtime:room","join_ref":"1","grant":{"private":true,"read":true,"write":false,"presence":false,"self":false,"ack":false,"exp":5,"vsn":"2.0.0","fanout":"local","limits":{"messages_per_second":100,"max_payload":3072000}}},` +
		`{"op":"fanout","topic":"realtime:room","private":true,"fanout":"serve"}],` +
		`"reject":{"status":401,"error":"API key is missing"},` +
		`"limits":{"max_connections":200,"messages_per_second":100,"max_payload":3072000,"channels_per_connection":100}}`
	assertJSON(t, res, wantRes)

	b := Batch{V: 1, Host: "p.example.com", Messages: []Outbound{{Event: "broadcast", Data: json.RawMessage(`{}`), BinaryB64: "AA==", Meta: json.RawMessage(`{"id":"x"}`),
		To: []Recipient{{Conn: "c", Topic: "t", JoinRef: "j", Ref: "r"}}}}}
	assertJSON(t, b, `{"v":1,"host":"p.example.com","messages":[{"event":"broadcast","data":{},"binary_b64":"AA==","meta":{"id":"x"},"to":[{"c":"c","t":"t","j":"j","r":"r"}]}]}`)
	assertJSON(t, SendResp{V: 1, Unknown: []string{"a"}}, `{"v":1,"unknown":["a"]}`)
	assertJSON(t, LeaseResp{V: 1, LeaseMS: 60000, Missing: [][3]string{{"c", "t", "1"}}}, `{"v":1,"lease_ms":60000,"missing":[["c","t","1"]]}`)
}

func TestEventJSON(t *testing.T) {
	ref := "3"
	ev := Event{V: 1, Gateway: GatewayRef{ID: "gw", Boot: "b", URL: "http://x"}, Host: "h", Conn: "c", APIKey: "k", Vsn: "2.0.0", Kind: "frame",
		Frame: &Frame{Ref: &ref, Topic: "realtime:r", Event: "broadcast", Payload: json.RawMessage(`{"x":1}`)}}
	assertJSON(t, ev, `{"v":1,"gateway":{"id":"gw","boot":"b","url":"http://x"},"host":"h","conn":"c","apikey":"k","vsn":"2.0.0","kind":"frame","frame":{"join_ref":null,"ref":"3","topic":"realtime:r","event":"broadcast","payload":{"x":1}}}`)
	var back Event
	if err := json.Unmarshal([]byte(`{"v":1,"kind":"disconnect","reason":"idle","unknown_field":1}`), &back); err != nil || back.Reason != "idle" {
		t.Fatal(back, err)
	}
}

func assertJSON(t *testing.T, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("json mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestFrameBinaryFieldsAdditive(t *testing.T) {
	ref := "3"
	f := Frame{Ref: &ref, Topic: "realtime:r", Event: "broadcast", Payload: json.RawMessage(`{"type":"broadcast","event":"bin"}`), PayloadB64: "AAEC", Binary: true}
	assertJSON(t, f, `{"join_ref":null,"ref":"3","topic":"realtime:r","event":"broadcast","payload":{"type":"broadcast","event":"bin"},"payload_b64":"AAEC","binary":true}`)
	plain := Frame{Topic: "t", Event: "e", Payload: json.RawMessage(`{}`)}
	assertJSON(t, plain, `{"join_ref":null,"ref":null,"topic":"t","event":"e","payload":{}}`)
	var back Frame
	if err := json.Unmarshal([]byte(`{"topic":"t","event":"broadcast","payload":{},"payload_b64":"AA==","binary":true}`), &back); err != nil || !back.Binary || back.PayloadB64 != "AA==" {
		t.Fatal(back, err)
	}
}
