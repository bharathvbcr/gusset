package bench_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// BenchmarkArea1_ErrorPath compares the three error/envelope delivery shapes:
//
//   - FfiErrString: a >48-byte UTF-8 error message that falls back to
//     gusset_take + FfiStatus + gusset_status_free.
//   - InlineOkEnvelope32B: a 32-byte Ok response carried inline in the ring.
//   - InlineBinaryPayload32B: a 32-byte structured binary error payload carried
//     inline in the ring without gusset_take or gusset_status_free.
func BenchmarkArea1_ErrorPath(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = h.Close() })
	ctx := context.Background()

	b.Run("FfiErrString", func(b *testing.B) {
		// 64-byte UTF-8 error message (> INLINE_RESULT_MAX = 48) forces the
		// gusset_take + FfiStatus + gusset_status_free path.
		req := make([]byte, 5+64)
		req[0] = 19 // DIAG_MODE_ERR_MESSAGE
		binary.LittleEndian.PutUint32(req[1:5], 7)
		for i := 5; i < len(req); i++ {
			req[i] = 'e'
		}
		if _, err := h.Call(ctx, req); !errors.Is(err, gusset.ErrGeneric) {
			b.Fatalf("warmup: got %v, want ErrGeneric", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, req)
			if err == nil {
				b.Fatal("expected error")
			}
		}
	})

	b.Run("InlineOkEnvelope32B", func(b *testing.B) {
		// Diagnostic mode 0 echoes the 32-byte request inline in the ring.
		req := make([]byte, 32)
		for i := 1; i < len(req); i++ {
			req[i] = byte(i)
		}
		if out, err := h.Call(ctx, req); err != nil || len(out) != 32 {
			b.Fatalf("warmup: len=%d err=%v", len(out), err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := h.Call(ctx, req)
			if err != nil || len(out) != 32 {
				b.Fatalf("len=%d err=%v", len(out), err)
			}
		}
	})

	b.Run("InlineBinaryPayload32B", func(b *testing.B) {
		// 32-byte binary error payload (<= INLINE_RESULT_MAX = 48) travels
		// inline in the ring with zero gusset_take / gusset_status_free calls.
		req := make([]byte, 5+32)
		req[0] = 20 // DIAG_MODE_ERR_PAYLOAD
		binary.LittleEndian.PutUint32(req[1:5], 42)
		for i := 5; i < len(req); i++ {
			req[i] = byte(i)
		}
		var ffiErr *ffi.Error
		if _, err := h.Call(ctx, req); !errors.As(err, &ffiErr) || ffiErr.Code != ffi.FFI_ERR_PAYLOAD || len(ffiErr.Payload) != 32 {
			b.Fatalf("warmup: err=%v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, req)
			if err == nil {
				b.Fatal("expected error")
			}
		}
	})
}
