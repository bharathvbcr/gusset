package gusset

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func diagTypedErrorPayload(domainCode uint32, msg string) []byte {
	buf := make([]byte, 5+len(msg))
	buf[0] = 20 // DIAG_MODE_TYPED_ERROR
	binary.LittleEndian.PutUint32(buf[1:5], domainCode)
	copy(buf[5:], msg)
	return buf
}

// A typed error reads the same in Go whether its message fits the record (0,
// 32, 48, 49 and 80 bytes) or goes through gusset_take (81), by ring and by pipe.
func TestInlineError_RingAndPipePaths(t *testing.T) {
	paths := []struct {
		name string
		opts []Option
	}{
		{"ring", []Option{WithPoolSize(2), WithDiagnosticEngine()}},
		{"pipe", []Option{WithPoolSize(2), WithDiagnosticEngine(), withPipeOnly()}},
	}

	lengths := []int{0, 32, 48, 49, ffi.InlineResultMax, ffi.InlineResultMax + 1}

	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			h, err := Open(p.opts...)
			if err != nil {
				t.Fatalf("Open(%s): %v", p.name, err)
			}
			defer h.Close()

			ctx := context.Background()
			for i, n := range lengths {
				code := uint32(10 + i)
				msg := strings.Repeat("a", n)
				_, err := h.Call(ctx, diagTypedErrorPayload(code, msg))
				if err == nil {
					t.Fatalf("len=%d: expected error, got nil", n)
				}
				if !errors.Is(err, ErrGeneric) {
					t.Fatalf("len=%d: expected errors.Is(ErrGeneric), got %v", n, err)
				}
				var ge *Error
				if !errors.As(err, &ge) {
					t.Fatalf("len=%d: expected *gusset.Error, got %T", n, err)
				}
				if ge.DomainCode != code {
					t.Fatalf("len=%d: DomainCode = %d, want %d", n, ge.DomainCode, code)
				}
				// The length must not show: 81 bytes come through gusset_take.
				if got := ffi.ErrorKind(ge); got != ffi.FFI_KIND_ENGINE {
					t.Fatalf("len=%d: kind = %d, want %d", n, got, ffi.FFI_KIND_ENGINE)
				}
				if ge.Msg != msg {
					t.Fatalf("len=%d: Msg = %q (len %d), want %q (len %d)", n, ge.Msg, len(ge.Msg), msg, len(msg))
				}
			}
		})
	}
}

// A panic travels as a bare ticket and a cancellation as an inline cancel tag, so
// handle poisoning, panic metadata, and context error classification remain intact.
func TestInlineError_PanicAndCancelPreserveExistingSemantics(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, err = h.Call(ctx, []byte{5, 50})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("panic", func(t *testing.T) {
		h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		_, err = h.Call(context.Background(), []byte{1})
		if !errors.Is(err, ErrPanic) {
			t.Fatalf("expected ErrPanic, got %v", err)
		}
		var ge *Error
		if errors.As(err, &ge) && ge.DomainCode != 0 {
			t.Fatalf("panic DomainCode = %d, want 0", ge.DomainCode)
		}
		_, err = h.Call(context.Background(), []byte{0})
		if !errors.Is(err, ErrPoisoned) {
			t.Fatalf("expected ErrPoisoned after panic, got %v", err)
		}
	})
}

// A host that leaves FlagInlineError clear must never receive inline error
// records, and must still recover DomainCode and Msg via ffi.Take.
func TestInlineError_HostWithoutFlagGetsBareTicketAndDomainCode(t *testing.T) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatalf("syscall.Pipe: %v", err)
	}
	r := os.NewFile(uintptr(fds[0]), "pipe-r")
	defer r.Close()

	handle, err := ffi.HandleOpen(1, fds[1])
	if err != nil {
		_ = syscall.Close(fds[1])
		t.Fatalf("ffi.HandleOpen: %v", err)
	}
	defer func() { _ = ffi.HandleClose(handle) }()

	wantCode := uint32(77)
	wantMsg := "small error on legacy host"
	payload := diagTypedErrorPayload(wantCode, wantMsg)

	// Explicitly omit ffi.FlagInlineError.
	hdr := ffi.CallHeader{
		Flags: ffi.FlagDiagnosticEngine | ffi.FlagInlineCompletion,
	}
	ticket, err := ffi.Submit(handle, hdr, payload, 0)
	if err != nil {
		t.Fatalf("ffi.Submit: %v", err)
	}

	var raw [8]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	word := binary.NativeEndian.Uint64(raw[:])
	if word != ticket {
		t.Fatalf("got word %#x, want bare ticket %#x", word, ticket)
	}

	_, _, takeErr := ffi.Take(handle, ticket)
	if takeErr == nil {
		t.Fatal("ffi.Take: expected error, got nil")
	}
	var ge *Error
	if !errors.As(takeErr, &ge) {
		t.Fatalf("expected *gusset.Error, got %T: %v", takeErr, takeErr)
	}
	if ge.DomainCode != wantCode || ge.Msg != wantMsg {
		t.Fatalf("got DomainCode=%d Msg=%q, want %d %q", ge.DomainCode, ge.Msg, wantCode, wantMsg)
	}
}
