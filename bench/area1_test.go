package bench_test

import (
	"context"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkArea1 compares the GoSree-style per-call NewBuffer + global RWMutex
// round trip against Handle.CallPooled and pre-allocated ReusedBufCallBuffer
// at 4,097 bytes (just above the 4 KiB inline threshold) and 64 KiB.
func BenchmarkArea1(b *testing.B) {
	ctx := context.Background()

	b.Run("GoSreeRoundTrip/4097B", func(b *testing.B) {
		benchGoSreeRoundTrip(b, ctx, 4097)
	})
	b.Run("GoSreeRoundTrip/64KiB", func(b *testing.B) {
		benchGoSreeRoundTrip(b, ctx, 64*1024)
	})
	b.Run("CallPooled/4097B", func(b *testing.B) {
		benchCallPooled(b, ctx, 4097)
	})
	b.Run("CallPooled/64KiB", func(b *testing.B) {
		benchCallPooled(b, ctx, 64*1024)
	})
	b.Run("ReusedBufCallBuffer/64KiB", func(b *testing.B) {
		benchReusedBufCallBuffer(b, ctx, 64*1024)
	})
}

func makeEchoPayload(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i)
	}
	p[0] = 0 // diagnostic mode 0: echo
	return p
}

func benchGoSreeRoundTrip(b *testing.B, ctx context.Context, size int) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	var bufferMem sync.RWMutex
	payload := makeEchoPayload(size)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		inBuf, err := h.NewBuffer(size)
		if err != nil {
			b.Fatalf("NewBuffer failed: %v", err)
		}
		bufferMem.RLock()
		copy(inBuf.Bytes(), payload)
		bufferMem.RUnlock()

		outBuf, err := h.CallBuffer(ctx, inBuf)
		_ = inBuf.Free()
		if err != nil {
			b.Fatalf("CallBuffer failed: %v", err)
		}

		bufferMem.RLock()
		raw := outBuf.Bytes()
		out := make([]byte, len(raw))
		copy(out, raw)
		bufferMem.RUnlock()
		_ = outBuf.Free()
		_ = out
	}
}

func benchCallPooled(b *testing.B, ctx context.Context, size int) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	payload := makeEchoPayload(size)

	// Warm one call so the scratch buffer is in the pool before measurement.
	if _, err := h.CallPooled(ctx, payload); err != nil {
		b.Fatalf("warmup CallPooled failed: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		out, err := h.CallPooled(ctx, payload)
		if err != nil {
			b.Fatalf("CallPooled failed: %v", err)
		}
		_ = out
	}
}

func benchReusedBufCallBuffer(b *testing.B, ctx context.Context, size int) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	inBuf, err := h.NewBuffer(size)
	if err != nil {
		b.Fatalf("NewBuffer failed: %v", err)
	}
	defer inBuf.Free()
	if err := inBuf.WriteFrom(makeEchoPayload(size)); err != nil {
		b.Fatalf("WriteFrom failed: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		outBuf, err := h.CallBuffer(ctx, inBuf)
		if err != nil {
			b.Fatalf("CallBuffer failed: %v", err)
		}
		_ = outBuf.Free()
	}
}
