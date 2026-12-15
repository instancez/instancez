package realtime

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("github.com/instancez/instancez/realtime")

// StartSpan opens a realtime span; attrs must never carry payloads, tokens or keys.
func StartSpan(ctx context.Context, name string, kind trace.SpanKind, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return tracer.Start(ctx, name, trace.WithSpanKind(kind), trace.WithAttributes(attrs...))
}

// EndSpan marks the span failed with the error type only, since error text can carry data.
func EndSpan(span trace.Span, err error) {
	if err != nil {
		span.SetAttributes(attribute.String("error.type", fmt.Sprintf("%T", err)))
		span.SetStatus(codes.Error, "error")
	}
	span.End()
}

var knownEvents = map[string]bool{
	"connect": true, "disconnect": true, "lease": true, "phx_join": true, "phx_leave": true,
	"broadcast": true, "presence": true, "access_token": true,
}

// BoundedEvent keeps client-chosen event names out of span names and attributes.
func BoundedEvent(event string) string {
	if knownEvents[event] {
		return event
	}
	return "other"
}

// MessagingAttrs are the shared forward and event span attributes.
func MessagingAttrs(method, topic string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("messaging.system", "instancez.realtime"),
		attribute.String("messaging.operation.type", "send"),
		attribute.String("rpc.method", BoundedEvent(method)),
	}
	if topic != "" {
		attrs = append(attrs, attribute.String("messaging.destination.name", topic))
	}
	return attrs
}
