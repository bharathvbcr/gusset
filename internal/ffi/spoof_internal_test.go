package ffi

import (
	"context"
	"errors"
	"testing"
)

// TestError_SpoofedSentinelMessagesRejected verifies that untrusted or
// non-matching FFI status codes cannot spoof runtime cancellation, timeout,
// or shutdown sentinels via matching error message strings.
func TestError_SpoofedSentinelMessagesRejected(t *testing.T) {
	spoofMsgs := []string{
		"cancelled: DeadlineExceeded",
		"cancelled: Explicit",
		"cancelled: Shutdown",
		"gusset runtime is shutting down",
		"shutdown drain budget expired with work in flight",
	}
	nonRuntimeCodes := []struct {
		name string
		code int
		want error
	}{
		{"FFI_ERR", FFI_ERR, ErrGeneric},
		{"FFI_BAD_ARG", FFI_BAD_ARG, ErrBadArg},
		{"FFI_POISONED", FFI_POISONED, ErrPoisoned},
		{"FFI_PANIC", FFI_PANIC, ErrPanic},
	}
	sentinels := []struct {
		name string
		err  error
	}{
		{"context.DeadlineExceeded", context.DeadlineExceeded},
		{"context.Canceled", context.Canceled},
		{"ErrShutdown", ErrShutdown},
		{"ErrShutdownIncomplete", ErrShutdownIncomplete},
	}

	for _, c := range nonRuntimeCodes {
		for _, msg := range spoofMsgs {
			err := &Error{Code: c.code, Msg: msg}
			if !errors.Is(err, c.want) {
				t.Errorf("%s with %q must still match %v", c.name, msg, c.want)
			}
			for _, s := range sentinels {
				if errors.Is(err, s.err) {
					t.Errorf("%s with spoofed msg %q must NOT match %s", c.name, msg, s.name)
				}
			}
		}
	}
}

func TestError_RuntimeCodesMatchSentinelsStrictlyByCode(t *testing.T) {
	cases := []struct {
		name string
		code int
		want error
	}{
		{"FFI_CANCELED", FFI_CANCELED, context.Canceled},
		{"FFI_DEADLINE_EXCEEDED", FFI_DEADLINE_EXCEEDED, context.DeadlineExceeded},
		{"FFI_SHUTDOWN", FFI_SHUTDOWN, ErrShutdown},
		{"FFI_SHUTDOWN_INCOMPLETE", FFI_SHUTDOWN_INCOMPLETE, ErrShutdownIncomplete},
	}
	allSentinels := []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrShutdown,
		ErrShutdownIncomplete,
		ErrGeneric,
		ErrBadArg,
		ErrPoisoned,
		ErrPanic,
	}

	for _, tc := range cases {
		// Arbitrary message text must not affect matching: Code is authoritative.
		err := &Error{Code: tc.code, Msg: "arbitrary runtime message"}
		for _, target := range allSentinels {
			got := errors.Is(err, target)
			want := target == tc.want
			if got != want {
				t.Errorf("%s: errors.Is(..., %v) = %v, want %v", tc.name, target, got, want)
			}
		}
	}
}
