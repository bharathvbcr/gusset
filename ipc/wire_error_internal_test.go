package ipc

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// A runtime error matches its sentinel through the kind Rust stamped on it, so
// the kind has to cross the process boundary, and an engine that only copies
// the runtime's words must still match nothing on the host.
func TestWireError_CarriesRuntimeKind(t *testing.T) {
	sentinels := []error{context.Canceled, context.DeadlineExceeded, gusset.ErrShutdown, gusset.ErrShutdownIncomplete}
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"canceled", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_CANCELED, "cancelled: Explicit", "", 0), context.Canceled},
		{"deadline", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_DEADLINE_EXCEEDED, "cancelled: DeadlineExceeded", "", 0), context.DeadlineExceeded},
		{"shutdown", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN, "cancelled: Shutdown", "", 0), gusset.ErrShutdown},
		{"shutdown incomplete", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN_INCOMPLETE, "budget", "", 0), gusset.ErrShutdownIncomplete},
		{"engine copying the text", &gusset.Error{Code: gusset.ErrGeneric.Code, Msg: "cancelled: Explicit"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeError(tc.err).decode()
			if !errors.Is(got, gusset.ErrGeneric) {
				t.Errorf("lost the ErrGeneric match: %v", got)
			}
			for _, s := range sentinels {
				if is := errors.Is(got, s); is != (s == tc.want) {
					t.Errorf("errors.Is(%v, %v) = %v", got, s, is)
				}
			}
		})
	}
}

// An engine's own error code has to survive the hop, whatever its value.
func TestWireError_CarriesDomainCode(t *testing.T) {
	for _, code := range []uint32{0, 1, math.MaxUint32} {
		in := &gusset.Error{Code: gusset.ErrGeneric.Code, DomainCode: code, Msg: "engine"}
		got, ok := errors.AsType[*gusset.Error](encodeError(in).decode())
		if !ok || got.DomainCode != code {
			t.Errorf("DomainCode %d became %+v", code, got)
		}
	}
}
