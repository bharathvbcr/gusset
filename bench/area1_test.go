//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.
package bench_test

import (
	"context"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkArea1 compares the pre-existing GoSree manual split + bufferMem
// roundTrip wrapper against auto-spilling Handle.Call, inline Handle.Call at
// 4096 bytes, and reused-buffer CallBuffer at 64 KiB.
func BenchmarkArea1(b *testing.B) {
	b.Run("Inline4096B", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		req := make([]byte, 4096)
		for i := range req {
			req[i] = byte(i)
		}
		req[0] = 0

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := h.Call(ctx, req)
			if err != nil {
				b.Fatalf("Call failed: %v", err)
			}
			if len(res) != len(req) {
				b.Fatalf("got %d bytes, want %d", len(res), len(req))
			}
		}
	})

	for _, tc := range []struct {
		name string
		size int
	}{
		{"4097B", 4097},
		{"64KiB", 64 * 1024},
	} {
		b.Run("GoSreeRoundTrip/"+tc.name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			req := make([]byte, tc.size)
			for i := range req {
				req[i] = byte(i)
			}
			req[0] = 0

			var bufferMem sync.RWMutex

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				staging, err := h.NewStagingBuffer(len(req))
				if err != nil {
					b.Fatalf("NewStagingBuffer failed: %v", err)
				}
				bufferMem.RLock()
				werr := staging.Write(func(dst []byte) error {
					copy(dst, req)
					return nil
				})
				bufferMem.RUnlock()
				if werr != nil {
					_ = staging.Free()
					b.Fatalf("Write failed: %v", werr)
				}
				in, err := staging.Seal()
				if err != nil {
					_ = staging.Free()
					b.Fatalf("Seal failed: %v", err)
				}

				out, err := h.CallBuffer(ctx, in)
				_ = in.Free()
				if err != nil {
					b.Fatalf("CallBuffer failed: %v", err)
				}
				var res []byte
				bufferMem.RLock()
				rerr := out.Read(func(src []byte) error {
					res = append([]byte(nil), src...)
					return nil
				})
				bufferMem.RUnlock()
				_ = out.Free()
				if rerr != nil {
					b.Fatalf("Read failed: %v", rerr)
				}

				if len(res) != len(req) {
					b.Fatalf("got %d bytes, want %d", len(res), len(req))
				}
			}
		})

		b.Run("AutoSpillCall/"+tc.name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			req := make([]byte, tc.size)
			for i := range req {
				req[i] = byte(i)
			}
			req[0] = 0

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := h.Call(ctx, req)
				if err != nil {
					b.Fatalf("Call failed: %v", err)
				}
				if len(res) != len(req) {
					b.Fatalf("got %d bytes, want %d", len(res), len(req))
				}
			}
		})
	}

	b.Run("ReusedBufCallBuffer/64KiB", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		const size = 64 * 1024
		staging, err := h.NewStagingBuffer(size)
		if err != nil {
			b.Fatalf("NewStagingBuffer failed: %v", err)
		}
		if err := staging.Write(func(dst []byte) error {
			for i := range dst {
				dst[i] = byte(i)
			}
			dst[0] = 0
			return nil
		}); err != nil {
			_ = staging.Free()
			b.Fatalf("Write failed: %v", err)
		}
		in, err := staging.Seal()
		if err != nil {
			_ = staging.Free()
			b.Fatalf("Seal failed: %v", err)
		}
		defer in.Free()

		ctx := context.Background()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := h.CallBuffer(ctx, in)
			if err != nil {
				b.Fatalf("CallBuffer failed: %v", err)
			}
			var gotLen int
			if err := out.Read(func(src []byte) error {
				gotLen = len(src)
				return nil
			}); err != nil {
				_ = out.Free()
				b.Fatalf("Read failed: %v", err)
			}
			_ = out.Free()
			if gotLen != size {
				b.Fatalf("got %d bytes, want %d", gotLen, size)
			}
		}
	})
}
