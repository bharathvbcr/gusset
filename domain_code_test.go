package gusset_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func buildDiagTypedError(domainCode uint32, msg string) []byte {
	payload := make([]byte, 5+len(msg))
	payload[0] = 20 // DIAG_MODE_TYPED_ERROR
	binary.LittleEndian.PutUint32(payload[1:5], domainCode)
	copy(payload[5:], msg)
	return payload
}

func TestErrorDomainCode_PreservesArbitraryU32(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	cases := []struct {
		name string
		code uint32
		msg  string
	}{
		{"zero", 0, "zero domain code"},
		{"one", 1, "division by zero"},
		{"forty_two", 42, "custom domain error"},
		{"hex_marker", 0xDEADBEEF, "high bit set"},
		{"max_u32", math.MaxUint32, "max uint32"},
		{"empty_msg", 7, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.Call(ctx, buildDiagTypedError(tc.code, tc.msg))
			if err == nil {
				t.Fatalf("expected error for domain_code=%d", tc.code)
			}
			if !errors.Is(err, gusset.ErrGeneric) {
				t.Fatalf("expected errors.Is(err, gusset.ErrGeneric), got: %v", err)
			}
			var ge *gusset.Error
			if !errors.As(err, &ge) {
				t.Fatalf("expected *gusset.Error, got %T: %v", err, err)
			}
			if ge.DomainCode != tc.code {
				t.Errorf("DomainCode = %d (0x%x), want %d (0x%x)", ge.DomainCode, ge.DomainCode, tc.code, tc.code)
			}
			if ge.Msg != tc.msg {
				t.Errorf("Msg = %q, want %q", ge.Msg, tc.msg)
			}
		})
	}
}

func TestErrorDomainCode_ZeroForUntypedAndRuntimeErrors(t *testing.T) {
	t.Run("string_error", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		// Mode 16 with <5 bytes returns a plain String error from diagnostic_dispatch.
		_, err = h.Call(context.Background(), []byte{16})
		var ge *gusset.Error
		if !errors.As(err, &ge) {
			t.Fatalf("expected *gusset.Error, got %T: %v", err, err)
		}
		if !errors.Is(err, gusset.ErrGeneric) {
			t.Fatalf("expected ErrGeneric, got %v", err)
		}
		if ge.DomainCode != 0 {
			t.Errorf("string error DomainCode = %d, want 0", ge.DomainCode)
		}
	})

	t.Run("runtime_unregistered_handler", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		_, err = h.Call(context.Background(), []byte("hello"))
		var ge *gusset.Error
		if !errors.As(err, &ge) {
			t.Fatalf("expected *gusset.Error, got %T: %v", err, err)
		}
		if ge.DomainCode != 0 {
			t.Errorf("runtime error DomainCode = %d, want 0", ge.DomainCode)
		}
	})

	t.Run("bad_arg", func(t *testing.T) {
		_, err := gusset.Open(gusset.WithPoolSize(0))
		var ge *gusset.Error
		if errors.As(err, &ge) && ge.DomainCode != 0 {
			t.Errorf("bad_arg DomainCode = %d, want 0", ge.DomainCode)
		}
	})

	t.Run("panic_and_poisoned", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		// Mode 3 triggers a Rust panic.
		_, err = h.Call(context.Background(), []byte{3})
		var ge *gusset.Error
		if !errors.As(err, &ge) {
			t.Fatalf("expected *gusset.Error for panic, got %T: %v", err, err)
		}
		if !errors.Is(err, gusset.ErrPanic) {
			t.Fatalf("expected ErrPanic, got %v", err)
		}
		if ge.DomainCode != 0 {
			t.Errorf("panic DomainCode = %d, want 0", ge.DomainCode)
		}

		// Subsequent call on poisoned handle -> FFI_POISONED with DomainCode == 0.
		_, err = h.Call(context.Background(), []byte{0})
		ge = nil
		if !errors.As(err, &ge) {
			t.Fatalf("expected *gusset.Error for poisoned, got %T: %v", err, err)
		}
		if !errors.Is(err, gusset.ErrPoisoned) {
			t.Fatalf("expected ErrPoisoned, got %v", err)
		}
		if ge.DomainCode != 0 {
			t.Errorf("poisoned DomainCode = %d, want 0", ge.DomainCode)
		}
	})

	t.Run("deadline_exceeded", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		// Mode 2 sleeps until cancelled.
		_, err = h.Call(ctx, []byte{2})
		if err == nil {
			t.Fatal("expected deadline error")
		}
		var ge *gusset.Error
		if errors.As(err, &ge) && ge.DomainCode != 0 {
			t.Errorf("deadline DomainCode = %d, want 0", ge.DomainCode)
		}
	})
}
