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

func TestErrorIs_MatchesDedicatedCodesWithoutStringInspection(t *testing.T) {
	sentinels := []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrShutdown,
		ErrShutdownIncomplete,
		ErrGeneric,
		ErrPanic,
		ErrPoisoned,
		ErrBadArg,
	}

	cases := []struct {
		name string
		err  *Error
		want error
	}{
		{"cancelled", &Error{Code: FFI_CANCELLED, Msg: "arbitrary text"}, context.Canceled},
		{"deadline", &Error{Code: FFI_DEADLINE_EXCEEDED, Msg: "arbitrary text"}, context.DeadlineExceeded},
		{"shutdown", &Error{Code: FFI_SHUTDOWN, Msg: "arbitrary text"}, ErrShutdown},
		{"shutdown_incomplete", &Error{Code: FFI_SHUTDOWN_INCOMPLETE, Msg: "arbitrary text"}, ErrShutdownIncomplete},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, target := range sentinels {
				got := errors.Is(tc.err, target)
				want := target == tc.want
				if got != want {
					t.Errorf("errors.Is(%v, %v) = %v, want %v", tc.err, target, got, want)
				}
			}
		})
	}
}

func TestErrorIs_SpoofedMessagesNeverMatchCancelOrShutdownSentinels(t *testing.T) {
	spoofMsgs := []string{
		"cancelled: Explicit",
		"cancelled: DeadlineExceeded",
		"cancelled: Shutdown",
		"gusset runtime is shutting down",
		shutdownIncompleteMsg,
	}
	nonCancelCodes := []int{
		FFI_ERR,
		FFI_PANIC,
		FFI_POISONED,
		FFI_BAD_ARG,
	}
	forbidden := []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrShutdown,
		ErrShutdownIncomplete,
	}

	for _, code := range nonCancelCodes {
		for _, msg := range spoofMsgs {
			err := &Error{Code: code, Msg: msg}
			for _, target := range forbidden {
				if errors.Is(err, target) {
					t.Errorf("code=%d msg=%q must not match %v", code, msg, target)
				}
			}
		}
	}
}
