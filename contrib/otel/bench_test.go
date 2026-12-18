package otel_test

import (
	"context"
	"testing"

	"github.com/bharathvbcr/gusset"
	gussetotel "github.com/bharathvbcr/gusset/contrib/otel"
	"go.opentelemetry.io/otel/trace"
)

type benchSpanCarrier struct{ trace [16]byte }

func (s benchSpanCarrier) TraceID() [16]byte { return s.trace }
func (s benchSpanCarrier) SpanID() [8]byte   { return [8]byte{s.trace[0]} }

var benchOutSink []byte

func benchmarkCallNoopWithOpts(b *testing.B, ctx context.Context, opts ...gusset.Option) {
	allOpts := append([]gusset.Option{gusset.WithDiagnosticEngine()}, opts...)
	h, err := gusset.Open(allOpts...)
	if err != nil {
		b.Fatal(err)
	}
	defer h.Close()

	in := []byte{0, 1}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := h.Call(ctx, in)
		if err != nil {
			b.Fatal(err)
		}
		benchOutSink = out
	}
}

func BenchmarkCallNoopBare(b *testing.B) {
	benchmarkCallNoopWithOpts(b, context.Background())
}

func BenchmarkCallNoopTraced(b *testing.B) {
	ctx := context.WithValue(context.Background(), gusset.SpanContextKey, benchSpanCarrier{trace: [16]byte{1}})
	benchmarkCallNoopWithOpts(b, ctx)
}

func BenchmarkCallNoopOTel(b *testing.B) {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	benchmarkCallNoopWithOpts(b, ctx, gussetotel.WithTracing())
}
