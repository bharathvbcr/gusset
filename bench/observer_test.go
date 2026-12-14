package bench_test

import (
	"context"
	"testing"

	"github.com/bharathvbcr/gusset"
)

type noopObserver struct{}

func (noopObserver) OnCall(gusset.CallEvent) {}

func BenchmarkGussetCallNoopObserver(b *testing.B) {
	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithDiagnosticEngine(),
		gusset.WithObserver(noopObserver{}),
	)
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	payload := []byte{0}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		res, err := h.Call(ctx, payload)
		if err != nil {
			b.Fatalf("Call failed: %v", err)
		}
		_ = res
	}
}

func BenchmarkGussetCallParallelObserver(b *testing.B) {
	h, err := gusset.Open(
		gusset.WithPoolSize(8),
		gusset.WithDiagnosticEngine(),
		gusset.WithObserver(noopObserver{}),
	)
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	payload := []byte{0}

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, err := h.Call(ctx, payload)
			if err != nil {
				b.Errorf("Call failed: %v", err)
				return
			}
			_ = res
		}
	})
}
