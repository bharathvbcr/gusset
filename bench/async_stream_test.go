package bench

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkAsyncConcurrency measures scaling of non-blocking async jobs at
// 1, 16, 64, and 256 concurrent callers on a fixed 4-worker handle
// (WithPoolSize(4), WithMaxInFlight(256)).
func BenchmarkAsyncConcurrency(b *testing.B) {
	for _, conc := range []int{1, 16, 64, 256} {
		b.Run(fmt.Sprintf("conc=%d", conc), func(b *testing.B) {
			h, err := gusset.Open(
				gusset.WithPoolSize(4),
				gusset.WithMaxInFlight(256),
				gusset.WithDiagnosticEngine(),
			)
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			// DIAG_MODE_ASYNC_ECHO (mode 21): yields Poll::Pending once on the
			// async runtime, then echoes the payload without blocking workers.
			payload := []byte{21, 'o', 'k'}
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("warmup: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()

			var wg sync.WaitGroup
			perWorker := b.N / conc
			rem := b.N % conc
			for g := 0; g < conc; g++ {
				iters := perWorker
				if g < rem {
					iters++
				}
				if iters == 0 {
					continue
				}
				wg.Add(1)
				go func(n int) {
					defer wg.Done()
					for i := 0; i < n; i++ {
						if _, err := h.Call(ctx, payload); err != nil {
							b.Errorf("Call: %v", err)
							return
						}
					}
				}(iters)
			}
			wg.Wait()
		})
	}
}

// BenchmarkStreamChunksVsUnary compares pull-based streaming (Next and
// zero-copy NextBuffer) against repeated unary Call/CallBuffer pulls across
// 4 KiB, 16 KiB, and 64 KiB chunk sizes.
func BenchmarkStreamChunksVsUnary(b *testing.B) {
	const chunksPerStream = 16

	for _, size := range []int{4 * 1024, 16 * 1024, 64 * 1024} {
		label := fmt.Sprintf("%dKiB", size/1024)

		b.Run("stream_next/"+label, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer h.Close()

			req := make([]byte, 7)
			req[0] = 0
			binary.LittleEndian.PutUint16(req[1:3], chunksPerStream)
			binary.LittleEndian.PutUint32(req[3:7], uint32(size))
			ctx := context.Background()

			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()

			var st *gusset.Stream
			for i := 0; i < b.N; i++ {
				if st == nil {
					st, err = h.Stream(ctx, req)
					if err != nil {
						b.Fatalf("Stream: %v", err)
					}
				}
				chunk, err := st.Next(ctx)
				if err == io.EOF {
					_ = st.Close()
					st = nil
					i--
					continue
				}
				if err != nil {
					b.Fatalf("Next: %v", err)
				}
				if len(chunk) != size {
					b.Fatalf("chunk len %d != %d", len(chunk), size)
				}
			}
			if st != nil {
				_ = st.Close()
			}
		})

		b.Run("stream_next_buffer/"+label, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer h.Close()

			req := make([]byte, 7)
			req[0] = 0
			binary.LittleEndian.PutUint16(req[1:3], chunksPerStream)
			binary.LittleEndian.PutUint32(req[3:7], uint32(size))
			ctx := context.Background()

			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()

			var st *gusset.Stream
			for i := 0; i < b.N; i++ {
				if st == nil {
					st, err = h.Stream(ctx, req)
					if err != nil {
						b.Fatalf("Stream: %v", err)
					}
				}
				buf, err := st.NextBuffer(ctx)
				if err == io.EOF {
					_ = st.Close()
					st = nil
					i--
					continue
				}
				if err != nil {
					b.Fatalf("NextBuffer: %v", err)
				}
				if len(buf.Bytes()) != size {
					_ = buf.Free()
					b.Fatalf("chunk len %d != %d", len(buf.Bytes()), size)
				}
				_ = buf.Free()
			}
			if st != nil {
				_ = st.Close()
			}
		})

		b.Run("unary_call_buffer/"+label, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			inBuf, err := h.NewBuffer(6)
			if err != nil {
				b.Fatalf("NewBuffer: %v", err)
			}
			defer inBuf.Free()
			// DIAG_MODE_ALLOCATED (mode 16): allocates size bytes in BufferAlloc.
			inBuf.Bytes()[0] = 16
			binary.LittleEndian.PutUint32(inBuf.Bytes()[1:5], uint32(size))
			inBuf.Bytes()[5] = 0x5A

			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				out, err := h.CallBuffer(ctx, inBuf)
				if err != nil {
					b.Fatalf("CallBuffer: %v", err)
				}
				if len(out.Bytes()) != size {
					_ = out.Free()
					b.Fatalf("unary len %d != %d", len(out.Bytes()), size)
				}
				_ = out.Free()
			}
		})
	}
}
