package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func restMsg(topic string, private bool, event string) RESTSend {
	return RESTSend{Topic: topic, Private: private, Event: event, Data: json.RawMessage(`{}`)}
}

func TestBroadcastRESTAuthorizesEachTopicOnce(t *testing.T) {
	f := newBcFix(t, true)
	f.recips = nil
	for _, topic := range []string{"realtime:a", "realtime:b"} {
		f.recips = append(f.recips, map[string]any{"topic": topic, "private": true, "conn_id": "c9", "join_ref": "1", "gateway_id": "gw2", "url": "http://gw2"})
	}
	res, err := f.e.BroadcastREST(context.Background(), "h", domain.Session{Role: "authenticated"}, nil,
		[]RESTSend{restMsg("a", true, "e1"), restMsg("b", true, "e2"), restMsg("a", true, "e3")})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.db.ran(sqlAuthorize); n != 2 {
		t.Fatalf("authorize ran %d times, want 2", n)
	}
	if len(res) != 3 || res[0].AckErr+res[1].AckErr+res[2].AckErr != "" {
		t.Fatalf("results %v", res)
	}
	var order []string
	for _, o := range f.remote("http://gw2") {
		var d struct{ Event string }
		_ = json.Unmarshal(o.Data, &d)
		order = append(order, d.Event)
	}
	if fmt.Sprint(order) != "[e1 e2 e3]" {
		t.Fatalf("delivery order %v", order)
	}
}

func TestBroadcastRESTDeniedSendsNothing(t *testing.T) {
	f := newBcFix(t, true)
	f.authWrite = []any{false, false}
	res, err := f.e.BroadcastREST(context.Background(), "h", domain.Session{}, nil, []RESTSend{restMsg("a", true, "e"), restMsg("a", true, "f")})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range res {
		if r.AckErr != "unauthorized" {
			t.Errorf("result %d ackErr = %q", i, r.AckErr)
		}
	}
	if f.db.ran(sqlRecipients) != 0 {
		t.Fatal("denied messages reached the recipients query")
	}
}

func TestBroadcastRESTPrefixesTopic(t *testing.T) {
	f := newBcFix(t, false)
	if _, err := f.e.BroadcastREST(context.Background(), "h", domain.Session{}, nil, []RESTSend{restMsg("room", false, "e")}); err != nil {
		t.Fatal(err)
	}
	if len(f.recipArg) != 1 {
		t.Fatalf("recipient queries = %d", len(f.recipArg))
	}
	if got := f.recipArg[0][0].([]string); len(got) != 1 || got[0] != "realtime:room" {
		t.Fatalf("topics = %v", got)
	}
	if self, _ := f.recipArg[0][2].(bool); !self {
		t.Fatal("sender must get self delivery")
	}
	if f.db.ran(sqlAuthorize) != 0 {
		t.Fatal("public topic must not run authorize")
	}
}

func TestBroadcastRESTEmptyAndErrors(t *testing.T) {
	f := newBcFix(t, true)
	if res, err := f.e.BroadcastREST(context.Background(), "h", domain.Session{}, nil, nil); err != nil || len(res) != 0 {
		t.Fatalf("empty: %v %v", res, err)
	}
	f.recipErr = errors.New("db down")
	if _, err := f.e.BroadcastREST(context.Background(), "h", domain.Session{}, nil, []RESTSend{restMsg("a", true, "e")}); err == nil {
		t.Fatal("recipients failure must surface")
	}
}
