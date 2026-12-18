package bench_test

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func diagTypedErrPayload(domainCode uint32, msg string) []byte {
	buf := make([]byte, 5+len(msg))
	buf[0] = 19 // DIAG_MODE_TYPED_ERROR
	binary.LittleEndian.PutUint32(buf[1:5], domainCode)
	copy(buf[5:], msg)
	return buf
}

// BenchmarkArea1_ErrorPath compares Gusset's error delivery paths:
//   - FfiErrString: >48-byte error falling back to bare ticket + gusset_take + gusset_status_free
//   - InlineOkEnvelope32B: 32-byte Ok payload delivered inline (baseline for happy-path framing)
//   - InlineTypedError32B: typed JobError with 32-byte message delivered inline
//   - InlineTypedErrorCodeOnly: typed JobError with 0-byte message delivered inline (no msg alloc)
func BenchmarkArea1_ErrorPath(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()

	b.Run("FfiErrString", func(b *testing.B) {
		// 64-byte message exceeds INLINE_RESULT_MAX (48B), exercising bare-ticket gusset_take.
		payload := diagTypedErrPayload(0, strings.Repeat("e", 64))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, payload)
			if err == nil {
				b.Fatal("expected error")
			}
		}
	})

	b.Run("InlineOkEnvelope32B", func(b *testing.B) {
		// Mode 0 echoes its input (32 bytes total), delivered inline.
		payload := make([]byte, 32)
		payload[0] = 0
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := h.Call(ctx, payload)
			if err != nil || len(res) != 32 {
				b.Fatalf("unexpected result: len=%d err=%v", len(res), err)
			}
		}
	})

	b.Run("InlineTypedError32B", func(b *testing.B) {
		payload := diagTypedErrPayload(7, strings.Repeat("m", 32))
		var ge *gusset.Error
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, payload)
			if !errors.As(err, &ge) || ge.DomainCode != 7 {
				b.Fatalf("unexpected err: %v", err)
			}
		}
	})

	b.Run("InlineTypedErrorCodeOnly", func(b *testing.B) {
		payload := diagTypedErrPayload(7, "")
		var ge *gusset.Error
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, payload)
			if !errors.As(err, &ge) || ge.DomainCode != 7 || ge.Msg != "" {
				b.Fatalf("unexpected err: %v", err)
			}
		}
	})
}
