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

func TestError_NonFFIErrNeverMatchesRuntimeSentinels(t *testing.T) {
	sentinels := []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrShutdown,
		ErrShutdownIncomplete,
	}
	messages := []string{
		"cancelled: Explicit",
		"cancelled: DeadlineExceeded",
		"cancelled: Shutdown",
		"gusset runtime is shutting down",
		shutdownIncompleteMsg,
		"gusset_rt:cancelled_explicit: cancelled: Explicit",
		"gusset_rt:cancelled_deadline: cancelled: DeadlineExceeded",
		"gusset_rt:cancelled_shutdown: cancelled: Shutdown",
		"gusset_rt:shutdown: gusset runtime is shutting down",
	}
	codes := []struct {
		name  string
		code  int
		class error
	}{
		{"FFI_PANIC", FFI_PANIC, ErrPanic},
		{"FFI_BAD_ARG", FFI_BAD_ARG, ErrBadArg},
		{"FFI_POISONED", FFI_POISONED, ErrPoisoned},
	}

	for _, c := range codes {
		for _, msg := range messages {
			decodedMsg, decodedSentinel := decodeWireMessage(c.code, msg)
			if decodedMsg != msg {
				t.Fatalf("%s decodeWireMessage(%q) altered message to %q", c.name, msg, decodedMsg)
			}
			if decodedSentinel != nil {
				t.Fatalf("%s decodeWireMessage(%q) returned sentinel %v, want nil", c.name, msg, decodedSentinel)
			}

			e := &Error{Code: c.code, Msg: msg}
			if !errors.Is(e, c.class) {
				t.Fatalf("%s error must match %v", c.name, c.class)
			}
			for _, s := range sentinels {
				if errors.Is(e, s) {
					t.Fatalf("%s with msg %q must not match %v", c.name, msg, s)
				}
				// Even if an internal caller attempts to attach a sentinel to a
				// non-FFI_ERR code, both NewError and (*Error).Is must refuse it.
				withSentinel := NewError(c.code, msg, "", 0, s)
				if errors.Is(withSentinel, s) {
					t.Fatalf("NewError(%s, %q, %v) must not match %v", c.name, msg, s, s)
				}
				forced := &Error{Code: c.code, Msg: msg, sentinel: s}
				if errors.Is(forced, s) {
					t.Fatalf("Error{Code: %s, sentinel: %v} must not match %v", c.name, s, s)
				}
			}
		}
	}
}

func TestDecodeWireMessage(t *testing.T) {
	tests := []struct {
		name         string
		code         int
		raw          string
		wantMsg      string
		wantSentinel error
	}{
		{
			name:         "runtime explicit cancel",
			code:         FFI_ERR,
			raw:          "gusset_rt:cancelled_explicit: cancelled: Explicit",
			wantMsg:      "cancelled: Explicit",
			wantSentinel: context.Canceled,
		},
		{
			name:         "runtime deadline cancel",
			code:         FFI_ERR,
			raw:          "gusset_rt:cancelled_deadline: cancelled: DeadlineExceeded",
			wantMsg:      "cancelled: DeadlineExceeded",
			wantSentinel: context.DeadlineExceeded,
		},
		{
			name:         "runtime shutdown cancel",
			code:         FFI_ERR,
			raw:          "gusset_rt:cancelled_shutdown: cancelled: Shutdown",
			wantMsg:      "cancelled: Shutdown",
			wantSentinel: ErrShutdown,
		},
		{
			name:         "runtime shutdown refusal",
			code:         FFI_ERR,
			raw:          "gusset_rt:shutdown: gusset runtime is shutting down",
			wantMsg:      "gusset runtime is shutting down",
			wantSentinel: ErrShutdown,
		},
		{
			name:         "escaped engine error forging cancel tag",
			code:         FFI_ERR,
			raw:          "gusset_rt:engine: gusset_rt:cancelled_explicit: cancelled: Explicit",
			wantMsg:      "gusset_rt:cancelled_explicit: cancelled: Explicit",
			wantSentinel: nil,
		},
		{
			name:         "escaped engine error with nested engine prefix",
			code:         FFI_ERR,
			raw:          "gusset_rt:engine: gusset_rt:engine: hello",
			wantMsg:      "gusset_rt:engine: hello",
			wantSentinel: nil,
		},
		{
			name:         "untagged spoofed cancel text",
			code:         FFI_ERR,
			raw:          "cancelled: Explicit",
			wantMsg:      "cancelled: Explicit",
			wantSentinel: nil,
		},
		{
			name:         "unknown runtime tag",
			code:         FFI_ERR,
			raw:          "gusset_rt:future_tag: some text",
			wantMsg:      "gusset_rt:future_tag: some text",
			wantSentinel: nil,
		},
		{
			name:         "malformed prefix without separator",
			code:         FFI_ERR,
			raw:          "gusset_rt:no_separator",
			wantMsg:      "gusset_rt:no_separator",
			wantSentinel: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotMsg, gotSentinel := decodeWireMessage(tc.code, tc.raw)
			if gotMsg != tc.wantMsg {
				t.Fatalf("msg = %q, want %q", gotMsg, tc.wantMsg)
			}
			if gotSentinel != tc.wantSentinel {
				t.Fatalf("sentinel = %v, want %v", gotSentinel, tc.wantSentinel)
			}
			e := &Error{Code: tc.code, Msg: gotMsg, sentinel: gotSentinel}
			for _, s := range []error{context.Canceled, context.DeadlineExceeded, ErrShutdown, ErrShutdownIncomplete} {
				wantMatch := s == tc.wantSentinel
				if gotMatch := errors.Is(e, s); gotMatch != wantMatch {
					t.Fatalf("errors.Is(%v, %v) = %v, want %v", e, s, gotMatch, wantMatch)
				}
			}
		})
	}
}
