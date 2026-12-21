package engine

import (
	"context"
	"errors"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/instancez/instancez/internal/realtime"
)

var (
	recOnce sync.Once
	rec     = tracetest.NewSpanRecorder()
)

func recorder() *tracetest.SpanRecorder {
	recOnce.Do(func() { otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))) })
	return rec
}

func span(r *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	for _, s := range r.Ended() {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func attrs(s sdktrace.ReadOnlySpan) map[string]string {
	out := map[string]string{}
	for _, a := range s.Attributes() {
		out[string(a.Key)] = a.Value.String()
	}
	return out
}

func TestEventSpanRecordsOutcomeWithoutPayload(t *testing.T) {
	r := recorder()
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "pk")
	eng := New(Deps{})
	ev := frameEv("connect", "", "", "", "", "", nil)
	ev.Frame = nil
	res, err := eng.Event(context.Background(), ev)
	if err != nil || res.Reject == nil {
		t.Fatalf("want reject, got %+v err %v", res, err)
	}
	s := span(r, "realtime.event connect")
	if s == nil {
		t.Fatal("no realtime.event span")
	}
	a := attrs(s)
	if a["instancez.realtime.result"] != "reject" || a["messaging.system"] != "instancez.realtime" || a["rpc.method"] != "connect" {
		t.Errorf("attrs = %v", a)
	}
}

func TestSendSpanCarriesRecipientsAndHostOnly(t *testing.T) {
	r := recorder()
	snd := &fakeSender{}
	eng := New(Deps{Remote: snd})
	ctx := withHost(context.Background(), "h.example.com")
	_, err := eng.s.r.route(ctx, "", []RoutedMsg{{Event: "broadcast", Data: []byte(`{"secret":"payload"}`), To: []Target{
		{Recipient: realtime.Recipient{Conn: "c1", Topic: "realtime:r"}, GatewayID: "gw2", URL: "http://10.0.0.2:4001/realtime/v1/_send?token=x"},
		{Recipient: realtime.Recipient{Conn: "c2", Topic: "realtime:r"}, GatewayID: "gw2", URL: "http://10.0.0.2:4001/realtime/v1/_send?token=x"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	a := attrs(span(r, "realtime.send"))
	if a["server.address"] != "10.0.0.2:4001" || a["instancez.realtime.recipients"] != "2" {
		t.Errorf("attrs = %v", a)
	}
	for k, v := range a {
		if v == `{"secret":"payload"}` || k == "url.full" {
			t.Errorf("span leaks %s=%s", k, v)
		}
	}
}

func TestSendSpanRecordsError(t *testing.T) {
	r := recorder()
	eng := New(Deps{Remote: &fakeSender{err: errors.New("boom")}})
	ctx := withHost(context.Background(), "h.example.com")
	_, _ = eng.s.r.route(ctx, "", []RoutedMsg{{Event: "broadcast", To: []Target{{Recipient: realtime.Recipient{Conn: "c1"}, GatewayID: "gw9", URL: "http://gw9:1"}}}})
	var failed bool
	for _, s := range r.Ended() {
		if s.Name() == "realtime.send" && s.Status().Code != 0 && attrs(s)["server.address"] == "gw9:1" {
			failed = true
		}
	}
	if !failed {
		t.Error("failed send must mark the span as error")
	}
}

func TestErrorSpanKeepsTypeNotText(t *testing.T) {
	r := recorder()
	eng := New(Deps{Remote: &fakeSender{err: errors.New("leaky-error-text")}})
	ctx := withHost(context.Background(), "h.example.com")
	_, _ = eng.s.r.route(ctx, "", []RoutedMsg{{Event: "broadcast", To: []Target{{Recipient: realtime.Recipient{Conn: "c1"}, GatewayID: "gw8", URL: "http://gw8:1"}}}})
	for _, s := range r.Ended() {
		if s.Name() != "realtime.send" || attrs(s)["server.address"] != "gw8:1" {
			continue
		}
		if len(s.Events()) != 0 || s.Status().Description == "leaky-error-text" || attrs(s)["error.type"] != "*errors.errorString" {
			t.Errorf("span leaks error text: events=%v status=%v attrs=%v", s.Events(), s.Status(), attrs(s))
		}
		return
	}
	t.Fatal("no send span")
}

func TestUnknownClientEventIsBoundedInSpanName(t *testing.T) {
	r := recorder()
	f := newFix(t)
	_, _ = f.e.Event(context.Background(), frameEv("frame", testPK, "evil_event_8f3a", "realtime:r", "1", "2", nil))
	if span(r, "realtime.event evil_event_8f3a") != nil {
		t.Fatal("client event name leaked into span name")
	}
	s := span(r, "realtime.event other")
	if s == nil || attrs(s)["rpc.method"] != "other" {
		t.Fatalf("want bounded span, got %v", s)
	}
}
