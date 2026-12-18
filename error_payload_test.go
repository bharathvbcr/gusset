package gusset

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

const (
	diagModeErrMessage byte = 19
	diagModeErrPayload byte = 20
)

// diagErrRequest builds a diagnostic-engine request for mode 19 (UTF-8 message)
// or mode 20 (raw binary payload): [mode, domain_code_le(4), body...].
func diagErrRequest(mode byte, domainCode uint32, body []byte) []byte {
	req := make([]byte, 5+len(body))
	req[0] = mode
	binary.LittleEndian.PutUint32(req[1:5], domainCode)
	copy(req[5:], body)
	return req
}

// binaryPayloadWithNulAndInvalidUTF8 returns a deterministic n-byte slice
// containing NUL bytes (0x00) and invalid UTF-8 sequences (0xff, 0xfe, 0x80, 0xc0).
func binaryPayloadWithNulAndInvalidUTF8(n int) []byte {
	pattern := []byte{0x00, 0xff, 0xfe, 0x80, 0xc0, 0x00, 0x7f, 0x01, 0x00, 0xed, 0xa0, 0x80}
	out := make([]byte, n)
	for i := range out {
		out[i] = pattern[i%len(pattern)]
	}
	return out
}

func TestBinaryErrorPayloadRoundTrip(t *testing.T) {
	sizes := []int{0, 32, 48, 49}
	transports := []struct {
		name string
		opts []Option
	}{
		{"ring", []Option{WithPoolSize(2), WithDiagnosticEngine()}},
		{"pipe_only", []Option{WithPoolSize(2), WithDiagnosticEngine(), withPipeOnly()}},
	}

	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			h, err := Open(tr.opts...)
			if err != nil {
				t.Fatalf("Open(%s): %v", tr.name, err)
			}
			defer func() {
				if cerr := h.Close(); cerr != nil {
					t.Errorf("Close(%s): %v", tr.name, cerr)
				}
			}()

			for _, sz := range sizes {
				wantDomain := uint32(0x1234_0000 + sz)
				wantPayload := binaryPayloadWithNulAndInvalidUTF8(sz)
				req := diagErrRequest(diagModeErrPayload, wantDomain, wantPayload)

				res, err := h.Call(context.Background(), req)
				if res != nil {
					t.Fatalf("size=%d: expected nil result bytes, got %x", sz, res)
				}
				if err == nil {
					t.Fatalf("size=%d: expected error, got nil", sz)
				}
				if !errors.Is(err, ErrPayload) {
					t.Fatalf("size=%d: errors.Is(err, ErrPayload) = false; err=%v", sz, err)
				}
				if errors.Is(err, ErrGeneric) {
					t.Fatalf("size=%d: errors.Is(err, ErrGeneric) = true for FFI_ERR_PAYLOAD; err=%v", sz, err)
				}
				var ffiErr *ffi.Error
				if !errors.As(err, &ffiErr) {
					t.Fatalf("size=%d: errors.As(*ffi.Error) = false; err=%T %v", sz, err, err)
				}
				if ffiErr.Code != ffi.FFI_ERR_PAYLOAD {
					t.Fatalf("size=%d: Code=%d, want %d", sz, ffiErr.Code, ffi.FFI_ERR_PAYLOAD)
				}
				if ffiErr.DomainCode != wantDomain {
					t.Fatalf("size=%d: DomainCode=%#x, want %#x", sz, ffiErr.DomainCode, wantDomain)
				}
				if !bytes.Equal(ffiErr.Payload, wantPayload) {
					t.Fatalf("size=%d: Payload=%x, want %x", sz, ffiErr.Payload, wantPayload)
				}
				if ffiErr.Msg != "" {
					t.Fatalf("size=%d: Msg=%q, want empty for FFI_ERR_PAYLOAD", sz, ffiErr.Msg)
				}
			}
		})
	}
}

// TestBinaryErrorPayloadTakeFallback exercises the gusset_take fallback path
// directly for all boundary sizes (0, 32, 48, 49) by submitting without
// FlagInlineError so Rust always stores the JobError and Go decodes FfiStatus.
func TestBinaryErrorPayloadTakeFallback(t *testing.T) {
	rawPtr, ring, r := rawRingHandle(t)

	tr := newTicketReader(r)
	tr.attachRing(ring)
	header := ffi.CallHeader{Flags: ffi.FlagDiagnosticEngine}

	for _, sz := range []int{0, 32, 48, 49} {
		wantDomain := uint32(0xCAFE_0000 + sz)
		wantPayload := binaryPayloadWithNulAndInvalidUTF8(sz)
		req := diagErrRequest(diagModeErrPayload, wantDomain, wantPayload)

		ticket, err := ffi.Submit(rawPtr, header, req, 0)
		if err != nil {
			t.Fatalf("size=%d: ffi.Submit: %v", sz, err)
		}
		rec, err := tr.nextRecord()
		if err != nil {
			t.Fatalf("size=%d: nextRecord: %v", sz, err)
		}
		if rec.kind != completionBare || rec.ticket != ticket {
			t.Fatalf("size=%d: got kind=%d ticket=%d, want bare ticket=%d", sz, rec.kind, rec.ticket, ticket)
		}
		_, _, takeErr := ffi.Take(rawPtr, ticket)
		if takeErr == nil {
			t.Fatalf("size=%d: ffi.Take returned nil error", sz)
		}
		if !errors.Is(takeErr, ErrPayload) {
			t.Fatalf("size=%d: errors.Is(takeErr, ErrPayload) = false; err=%v", sz, takeErr)
		}
		if errors.Is(takeErr, ErrGeneric) {
			t.Fatalf("size=%d: errors.Is(takeErr, ErrGeneric) = true; err=%v", sz, takeErr)
		}
		var ffiErr *ffi.Error
		if !errors.As(takeErr, &ffiErr) {
			t.Fatalf("size=%d: errors.As(*ffi.Error) = false; err=%T", sz, takeErr)
		}
		if ffiErr.DomainCode != wantDomain {
			t.Fatalf("size=%d: DomainCode=%#x, want %#x", sz, ffiErr.DomainCode, wantDomain)
		}
		if !bytes.Equal(ffiErr.Payload, wantPayload) {
			t.Fatalf("size=%d: Payload=%x, want %x", sz, ffiErr.Payload, wantPayload)
		}
	}
}

func TestMessageErrorInlineAndTakeFallback(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if cerr := h.Close(); cerr != nil {
			t.Errorf("Close: %v", cerr)
		}
	}()

	for _, sz := range []int{0, 16, 48, 49, 128} {
		wantDomain := uint32(700 + sz)
		wantMsg := strings.Repeat("a", sz)
		req := diagErrRequest(diagModeErrMessage, wantDomain, []byte(wantMsg))

		_, err := h.Call(context.Background(), req)
		if err == nil {
			t.Fatalf("size=%d: expected error, got nil", sz)
		}
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("size=%d: errors.Is(err, ErrGeneric) = false; err=%v", sz, err)
		}
		if errors.Is(err, ErrPayload) {
			t.Fatalf("size=%d: errors.Is(err, ErrPayload) = true for FFI_ERR; err=%v", sz, err)
		}
		var ffiErr *ffi.Error
		if !errors.As(err, &ffiErr) {
			t.Fatalf("size=%d: errors.As(*ffi.Error) = false", sz)
		}
		if ffiErr.DomainCode != wantDomain {
			t.Fatalf("size=%d: DomainCode=%d, want %d", sz, ffiErr.DomainCode, wantDomain)
		}
		if ffiErr.Msg != wantMsg {
			t.Fatalf("size=%d: Msg=%q, want %q", sz, ffiErr.Msg, wantMsg)
		}
		if len(ffiErr.Payload) != 0 {
			t.Fatalf("size=%d: Payload=%x, want empty for FFI_ERR", sz, ffiErr.Payload)
		}
	}
}

func TestFfiErrorStringSafeFormattingForPayload(t *testing.T) {
	// Include a distinctive ASCII token plus NUL and invalid UTF-8 bytes so we
	// can verify Error() never leaks raw payload bytes into logs.
	secret := append([]byte("TOP_SECRET_BINARY_TOKEN"), 0x00, 0xff, 0xfe, 0x80)
	err := &ffi.Error{
		Code:       ffi.FFI_ERR_PAYLOAD,
		DomainCode: 42,
		Payload:    secret,
	}
	formatted := err.Error()
	if strings.Contains(formatted, "TOP_SECRET_BINARY_TOKEN") {
		t.Fatalf("Error() leaked raw Payload bytes: %q", formatted)
	}
	if strings.ContainsRune(formatted, 0) {
		t.Fatalf("Error() contains NUL byte: %q", formatted)
	}
	if !strings.Contains(formatted, "domain 42") {
		t.Fatalf("Error() missing DomainCode: %q", formatted)
	}
	if !strings.Contains(formatted, "27 bytes") {
		t.Fatalf("Error() missing payload byte length: %q", formatted)
	}
}
