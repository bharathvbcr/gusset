package bench_test

import (
	"context"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkArea1 compares GoSree's previous NewBuffer + CallBuffer + bufferMem
// copy wrapper against Handle.CallBytes and a sealed read-only reused *Buffer
// with Handle.CallBuffer.
func BenchmarkArea1(b *testing.B) {
	ctx := context.Background()

	makePayload := func(n int) []byte {
		p := make([]byte, n)
		for i := range p {
			p[i] = byte(i)
		}
		if n > 0 {
			p[0] = 0 // diagnostic mode 0: echo
		}
		return p
	}

	b.Run("GoSreeRoundTrip/4097B", func(b *testing.B) {
		benchGoSreeRoundTrip(b, ctx, makePayload(4097))
	})
	b.Run("GoSreeRoundTrip/64KiB", func(b *testing.B) {
		benchGoSreeRoundTrip(b, ctx, makePayload(64*1024))
	})
	b.Run("CallBytes/4097B", func(b *testing.B) {
		benchCallBytes(b, ctx, makePayload(4097))
	})
	b.Run("CallBytes/64KiB", func(b *testing.B) {
		benchCallBytes(b, ctx, makePayload(64*1024))
	})
	b.Run("ReusedBufCallBuffer/64KiB", func(b *testing.B) {
		benchReusedBufCallBuffer(b, ctx, makePayload(64*1024))
	})
}

func benchGoSreeRoundTrip(b *testing.B, ctx context.Context, frame []byte) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	var bufferMem sync.RWMutex
	withBuffer := func(buf *gusset.Buffer, fn func([]byte) bool) bool {
		bufferMem.RLock()
		defer bufferMem.RUnlock()
		//lint:ignore SA1019 baseline comparison against deprecated Buffer.Bytes
		return fn(buf.Bytes())
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		in, err := h.NewBuffer(len(frame))
		if err != nil {
			b.Fatalf("NewBuffer failed: %v", err)
		}
		if !withBuffer(in, func(dst []byte) bool {
			if len(dst) != len(frame) {
				return false
			}
			copy(dst, frame)
			return true
		}) {
			_ = in.Free()
			b.Fatal("input buffer unavailable")
		}
		out, err := h.CallBuffer(ctx, in)
		_ = in.Free()
		if err != nil {
			b.Fatalf("CallBuffer failed: %v", err)
		}
		var result []byte
		if !withBuffer(out, func(src []byte) bool {
			if src == nil {
				return false
			}
			result = append([]byte(nil), src...)
			return true
		}) {
			_ = out.Free()
			b.Fatal("output buffer unavailable")
		}
		_ = out.Free()
		_ = result
	}
}

func benchCallBytes(b *testing.B, ctx context.Context, frame []byte) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		res, err := h.CallBytes(ctx, frame)
		if err != nil {
			b.Fatalf("CallBytes failed: %v", err)
		}
		_ = res
	}
}

func benchReusedBufCallBuffer(b *testing.B, ctx context.Context, frame []byte) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(len(frame))
	if err != nil {
		b.Fatalf("NewBuffer failed: %v", err)
	}
	defer in.Free()

	if err := in.View(func(dst []byte) error {
		copy(dst, frame)
		return nil
	}); err != nil {
		b.Fatalf("View failed: %v", err)
	}
	in.Seal()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		out, err := h.CallBuffer(ctx, in)
		if err != nil {
			b.Fatalf("CallBuffer failed: %v", err)
		}
		var outLen int
		if err := out.View(func(src []byte) error {
			outLen = len(src)
			return nil
		}); err != nil {
			_ = out.Free()
			b.Fatalf("out.View failed: %v", err)
		}
		if outLen != len(frame) {
			_ = out.Free()
			b.Fatalf("unexpected output length %d, want %d", outLen, len(frame))
		}
		_ = out.Free()
	}
}
