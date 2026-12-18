package gusset

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// shutdownCause must wrap only genuine context.Canceled outcomes (FFI_CANCELLED)
// during shutdown; an engine error (FFI_ERR) or caught panic (FFI_PANIC)
// carrying cancellation text must pass through untouched.
func TestShutdownCause_WrapsOnlyGenuineCancelDuringShutdown(t *testing.T) {
	prev := shutdownStarted.Swap(true)
	t.Cleanup(func() { shutdownStarted.Store(prev) })

	liveCtx := context.Background()

	genuine := &ffi.Error{Code: ffi.FFI_CANCELLED, Msg: "cancelled: Explicit"}
	got := shutdownCause(liveCtx, genuine)
	if !errors.Is(got, ErrShutdown) {
		t.Fatalf("genuine FFI_CANCELLED during shutdown must wrap ErrShutdown, got %v", got)
	}
	if errors.Is(got, context.Canceled) {
		t.Fatalf("shutdown-wrapped error must not match context.Canceled (caller context was live), got %v", got)
	}

	// If the caller's own context was already cancelled, shutdownCause leaves it alone.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := shutdownCause(canceledCtx, genuine); errors.Is(got, ErrShutdown) {
		t.Fatalf("caller-cancelled context must not be wrapped as ErrShutdown, got %v", got)
	}

	// Engine errors and panics carrying spoofed text must never be wrapped.
	for _, spoof := range []*ffi.Error{
		{Code: ffi.FFI_ERR, Msg: "cancelled: Explicit"},
		{Code: ffi.FFI_PANIC, Msg: "cancelled: Explicit"},
		{Code: ffi.FFI_POISONED, Msg: "cancelled: Explicit"},
		{Code: ffi.FFI_BAD_ARG, Msg: "cancelled: Explicit"},
	} {
		got := shutdownCause(liveCtx, spoof)
		if errors.Is(got, ErrShutdown) {
			t.Errorf("spoofed %v must not be wrapped as ErrShutdown, got %v", spoof, got)
		}
		if got != spoof {
			t.Errorf("spoofed %v must pass through unchanged, got %v", spoof, got)
		}
	}
}
