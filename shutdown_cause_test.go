package gusset

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestShutdownCause_RequiresRealCanceledSentinel(t *testing.T) {
	prev := shutdownStarted.Swap(true)
	defer shutdownStarted.Store(prev)

	ctx := context.Background()

	// Real runtime explicit cancel during shutdown must surface as ErrShutdown.
	realCancel := ffi.NewError(ffi.FFI_ERR, "cancelled: Explicit", "", 0, context.Canceled)
	got := shutdownCause(ctx, realCancel)
	if !errors.Is(got, ErrShutdown) {
		t.Fatalf("real runtime cancel during shutdown must match ErrShutdown, got %v", got)
	}

	// Spoofed engine error with matching text must NOT trigger shutdownCause.
	spoofEngine := &Error{Code: ffi.FFI_ERR, Msg: "cancelled: Explicit"}
	got = shutdownCause(ctx, spoofEngine)
	if errors.Is(got, ErrShutdown) || errors.Is(got, context.Canceled) {
		t.Fatalf("spoofed engine error must not match ErrShutdown or context.Canceled, got %v", got)
	}
	if !errors.Is(got, ErrGeneric) {
		t.Fatalf("spoofed engine error must still match ErrGeneric, got %v", got)
	}

	// FFI_PANIC carrying matching text must NOT trigger shutdownCause.
	spoofPanic := &Error{Code: ffi.FFI_PANIC, Msg: "cancelled: Explicit"}
	got = shutdownCause(ctx, spoofPanic)
	if errors.Is(got, ErrShutdown) || errors.Is(got, context.Canceled) {
		t.Fatalf("spoofed panic must not match ErrShutdown or context.Canceled, got %v", got)
	}
	if !errors.Is(got, ErrPanic) {
		t.Fatalf("spoofed panic must match ErrPanic, got %v", got)
	}
}
