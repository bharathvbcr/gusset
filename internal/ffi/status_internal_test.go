package ffi

import (
	"context"
	"errors"
	"testing"
)

// statusToError is only reached because an export returned a non-OK code. A
// status that is nil or says FFI_OK contradicts that, and returning nil made
// the caller hand back a zero handle, buffer or ticket with a nil error.
func TestStatusToError_DisagreementIsAnError(t *testing.T) {
	var ok ffiStatus // zero value: code FFI_OK, no message
	err := statusToError(&ok)
	if err == nil {
		t.Fatal("an error return with an FFI_OK status must be an error, got nil")
	}
	if !errors.Is(err, ErrGeneric) {
		t.Fatalf("want ErrGeneric, got %v", err)
	}

	if err := statusToError(nil); err == nil {
		t.Fatal("an error return with no status must be an error, got nil")
	}
}

func TestErrorIs_RejectsSpoofedSentinelMessages(t *testing.T) {
	spoofedMsgs := []string{
		"cancelled: DeadlineExceeded",
		"cancelled: Explicit",
		"cancelled: Shutdown",
		"gusset runtime is shutting down",
		"shutdown drain budget expired with work in flight",
	}
	codes := []int{FFI_OK, FFI_ERR, FFI_PANIC, FFI_POISONED, FFI_BAD_ARG}
	sentinels := []error{
		context.DeadlineExceeded,
		context.Canceled,
		ErrShutdown,
		ErrShutdownIncomplete,
	}

	for _, code := range codes {
		for _, msg := range spoofedMsgs {
			err := &Error{Code: code, Msg: msg}
			for _, target := range sentinels {
				if errors.Is(err, target) {
					t.Errorf("spoofed Error{Code: %d, Msg: %q} unexpectedly matched %v", code, msg, target)
				}
			}
		}
	}
}

func TestErrorIs_MatchesOnlyAuthenticatedRuntimeKind(t *testing.T) {
	cases := []struct {
		name      string
		kind      uint32
		want      error
		notWanted []error
	}{
		{
			name:      "canceled",
			kind:      FFI_KIND_CANCELED,
			want:      context.Canceled,
			notWanted: []error{context.DeadlineExceeded, ErrShutdown, ErrShutdownIncomplete},
		},
		{
			name:      "deadline",
			kind:      FFI_KIND_DEADLINE_EXCEEDED,
			want:      context.DeadlineExceeded,
			notWanted: []error{context.Canceled, ErrShutdown, ErrShutdownIncomplete},
		},
		{
			name:      "shutdown",
			kind:      FFI_KIND_SHUTDOWN,
			want:      ErrShutdown,
			notWanted: []error{context.Canceled, context.DeadlineExceeded, ErrShutdownIncomplete},
		},
		{
			name:      "shutdown_incomplete",
			kind:      FFI_KIND_SHUTDOWN_INCOMPLETE,
			want:      ErrShutdownIncomplete,
			notWanted: []error{context.Canceled, context.DeadlineExceeded, ErrShutdown},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Matches on FFI_ERR + kind even when Msg does not match any historical literal.
			err := NewError(FFI_ERR, tc.kind, "arbitrary message", "", 0)
			if !errors.Is(err, ErrGeneric) {
				t.Errorf("want ErrGeneric match for %v", err)
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("want %v match for %v", tc.want, err)
			}
			for _, nw := range tc.notWanted {
				if errors.Is(err, nw) {
					t.Errorf("unexpected match against %v for %v", nw, err)
				}
			}

			// Non-FFI_ERR codes must never match any runtime sentinel even with nonzero kind.
			for _, code := range []int{FFI_OK, FFI_PANIC, FFI_POISONED, FFI_BAD_ARG} {
				bad := NewError(code, tc.kind, "cancelled: DeadlineExceeded", "", 0)
				if errors.Is(bad, tc.want) {
					t.Errorf("Error{Code: %d, kind: %d} unexpectedly matched %v", code, tc.kind, tc.want)
				}
			}
		})
	}
}
