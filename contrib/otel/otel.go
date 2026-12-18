// Package otel provides an optional OpenTelemetry bridge for Gusset.
//
// It lives in its own Go module (github.com/bharathvbcr/gusset/contrib/otel) so
// the core github.com/bharathvbcr/gusset module stays free of third-party
// dependencies.
//
// Use [WithTracing] to automatically extract the active OpenTelemetry
// [trace.SpanContext] from Go contexts into Gusset's 40-byte CallHeader on
// every Call/Submit. Use [NewLogBridge] to drain binary-framed diagnostic log
// records from Gusset's Rust log ring and emit them to an OpenTelemetry
// [log.LoggerProvider] with full trace/span correlation and structured
// attributes.
package otel

import (
	"context"

	"github.com/bharathvbcr/gusset"
	"go.opentelemetry.io/otel/trace"
)

// ExtractTrace extracts the active OpenTelemetry trace ID and span ID from ctx.
//
// It returns (traceID, spanID, true) when ctx carries a valid OpenTelemetry
// [trace.SpanContext], and zero values with false otherwise. This function is
// allocation-free and suitable for passing to [gusset.WithTraceExtractor] or
// isolate.WithTraceExtractor.
func ExtractTrace(ctx context.Context) ([16]byte, [8]byte, bool) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return [16]byte{}, [8]byte{}, false
	}
	return [16]byte(sc.TraceID()), [8]byte(sc.SpanID()), true
}

// WithTracing returns a [gusset.Option] that bridges the active OpenTelemetry
// [trace.SpanContext] on each call's context into Gusset's CallHeader via
// [gusset.WithTraceExtractor].
//
// Explicit [gusset.SpanContextKey] values attached to a call context continue
// to take precedence over the OpenTelemetry span context.
func WithTracing() gusset.Option {
	return gusset.WithTraceExtractor(ExtractTrace)
}
