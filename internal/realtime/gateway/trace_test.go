package gateway

import (
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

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

func attrOf(s sdktrace.ReadOnlySpan, key string) string {
	for _, a := range s.Attributes() {
		if string(a.Key) == key {
			return a.Value.AsString()
		}
	}
	return ""
}

func forwardMethods(r *tracetest.SpanRecorder) map[string]string {
	out := map[string]string{}
	for _, s := range r.Ended() {
		if s.Name() == "realtime.forward" && s.SpanKind() == trace.SpanKindClient &&
			attrOf(s, "messaging.system") == "instancez.realtime" && attrOf(s, "messaging.operation.type") == "send" {
			out[attrOf(s, "rpc.method")] = attrOf(s, "messaging.destination.name")
		}
	}
	return out
}

func TestForwardSpansCoverConnectFrameDisconnectAndLease(t *testing.T) {
	r := recorder()
	e := newEnv(t)
	e.up.setHandler(joinHandler(realtime.Grant{}))
	c := e.dial("p1.example.com")
	c.join("realtime:room", "1")
	e.hub.leaseOnce(t.Context())
	_ = c.ws.Close(1000, "")
	e.up.waitKind(t, "disconnect", 1)
	eventually(t, "disconnect span ended", func() bool { _, ok := forwardMethods(r)["disconnect"]; return ok })

	got := forwardMethods(r)
	for method, topic := range map[string]string{"connect": "", "phx_join": "realtime:room", "disconnect": "", "lease": ""} {
		if gotTopic, ok := got[method]; !ok || gotTopic != topic {
			t.Errorf("forward span for %q: present=%v topic=%q, want topic %q (all: %v)", method, ok, gotTopic, topic, got)
		}
	}
	for _, s := range r.Ended() {
		for _, a := range s.Attributes() {
			if v := a.Value.String(); len(v) > 200 {
				t.Errorf("span %s attribute %s looks like a payload (%d bytes)", s.Name(), a.Key, len(v))
			}
		}
	}
}
