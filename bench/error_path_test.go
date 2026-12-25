package bench_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkArea1_ErrorPath compares the three ways an engine can return a
// 32-byte error across the FFI boundary:
//   - FfiErrString: diagnostic mode 20 with domain_code=0 (baseline FFI_ERR).
//   - FfiTypedErrStatus: diagnostic mode 20 with domain_code=42 (typed FFI_ERR
//     carrying domain_code in FfiStatus's former 4-byte tail padding).
//   - InlineOkEnvelope32B: diagnostic mode 0 echoing a 32-byte payload (the
//     status-byte + payload framing pattern that typed FfiStatus replaces).
func BenchmarkArea1_ErrorPath(b *testing.B) {
	const errMsg32 = "domain error: invalid input code" // 32 bytes

	makeTypedErrPayload := func(domainCode uint32) []byte {
		buf := make([]byte, 5+len(errMsg32))
		buf[0] = 20 // DIAG_MODE_TYPED_ERROR
		binary.LittleEndian.PutUint32(buf[1:5], domainCode)
		copy(buf[5:], errMsg32)
		return buf
	}

	b.Run("FfiErrString", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		payload := makeTypedErrPayload(0)

		b.ReportAllocs()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, payload)
			var ge *gusset.Error
			if !errors.As(err, &ge) || ge.DomainCode != 0 {
				b.Fatalf("unexpected error: %v", err)
			}
		}
	})

	b.Run("FfiTypedErrStatus", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		payload := makeTypedErrPayload(42)

		b.ReportAllocs()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			_, err := h.Call(ctx, payload)
			var ge *gusset.Error
			if !errors.As(err, &ge) || ge.DomainCode != 42 {
				b.Fatalf("unexpected error: %v", err)
			}
		}
	})

	b.Run("InlineOkEnvelope32B", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		payload := make([]byte, 32)
		payload[0] = 0 // DIAG_MODE_ECHO
		copy(payload[1:], errMsg32[:31])

		b.ReportAllocs()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			res, err := h.Call(ctx, payload)
			if err != nil || len(res) != 32 {
				b.Fatalf("unexpected result len=%d err=%v", len(res), err)
			}
		}
	})
}
