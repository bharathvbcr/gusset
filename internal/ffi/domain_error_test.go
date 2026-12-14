package ffi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func buildDomainEnvelope(code uint32, kind, msg []byte, detail []byte) []byte {
	buf := make([]byte, 12+len(kind)+len(msg)+len(detail))
	binary.LittleEndian.PutUint32(buf[0:4], code)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(kind)))
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(msg)))
	copy(buf[12:], kind)
	copy(buf[12+len(kind):], msg)
	copy(buf[12+len(kind)+len(msg):], detail)
	return buf
}

func TestDecodeDomainError_ValidAndNULSafe(t *testing.T) {
	raw := buildDomainEnvelope(
		42,
		[]byte("math\x00div0"),
		[]byte("cannot\x00divide"),
		[]byte{0x00, 0x01, 0x02, 0x00, 0xff},
	)
	dom, ok := decodeDomainError(raw)
	if !ok {
		t.Fatalf("expected valid envelope to decode")
	}
	if dom.Code != 42 {
		t.Fatalf("Code = %d, want 42", dom.Code)
	}
	if dom.Kind != "math\x00div0" {
		t.Fatalf("Kind = %q, want %q", dom.Kind, "math\x00div0")
	}
	if dom.Msg != "cannot\x00divide" {
		t.Fatalf("Msg = %q, want %q", dom.Msg, "cannot\x00divide")
	}
	if !bytes.Equal(dom.Detail, []byte{0x00, 0x01, 0x02, 0x00, 0xff}) {
		t.Fatalf("Detail = %x, want 00010200ff", dom.Detail)
	}
}

func TestDecodeDomainError_EmptyFields(t *testing.T) {
	raw := buildDomainEnvelope(0, nil, nil, nil)
	dom, ok := decodeDomainError(raw)
	if !ok {
		t.Fatalf("expected empty fields envelope to decode")
	}
	if dom.Code != 0 || dom.Kind != "" || dom.Msg != "" || dom.Detail != nil {
		t.Fatalf("unexpected decoded struct: %+v", dom)
	}
}

func TestDecodeDomainError_RejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: nil},
		{name: "short_header", raw: make([]byte, 11)},
		{name: "kind_len_overflow", raw: func() []byte {
			b := make([]byte, 12)
			binary.LittleEndian.PutUint32(b[4:8], 5)
			return b
		}()},
		{name: "msg_len_overflow", raw: func() []byte {
			b := make([]byte, 12)
			binary.LittleEndian.PutUint32(b[8:12], 1)
			return b
		}()},
		{name: "huge_u32_lengths", raw: func() []byte {
			b := make([]byte, 12)
			binary.LittleEndian.PutUint32(b[4:8], 0xffffffff)
			binary.LittleEndian.PutUint32(b[8:12], 0xffffffff)
			return b
		}()},
		{name: "invalid_utf8_kind", raw: buildDomainEnvelope(1, []byte{0xff, 0xfe}, []byte("ok"), nil)},
		{name: "invalid_utf8_msg", raw: buildDomainEnvelope(1, []byte("ok"), []byte{0x80, 0xc0}, nil)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if dom, ok := decodeDomainError(tc.raw); ok || dom != nil {
				t.Fatalf("expected rejection for %s, got %+v", tc.name, dom)
			}
		})
	}
}

func TestDomainError_ErrorAndIs(t *testing.T) {
	err := &DomainError{
		Code: 101,
		Kind: "billing.insufficient_funds",
		Msg:  "balance too low",
	}

	if got, want := err.Error(), "gusset domain error [101 billing.insufficient_funds]: balance too low"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}

	noKind := &DomainError{Code: 7, Msg: "plain"}
	if got, want := noKind.Error(), "gusset domain error [7]: plain"; got != want {
		t.Fatalf("Error() without kind = %q, want %q", got, want)
	}

	var nilErr *DomainError
	if got := nilErr.Error(); got == "" {
		t.Fatalf("nil DomainError.Error() must be non-empty")
	}

	if !errors.Is(err, ErrDomain) {
		t.Fatalf("errors.Is(err, ErrDomain) = false, want true")
	}
	if !errors.Is(err, &DomainError{Code: 101}) {
		t.Fatalf("errors.Is(err, Code-only match) = false, want true")
	}
	if !errors.Is(err, &DomainError{Code: 101, Kind: "billing.insufficient_funds"}) {
		t.Fatalf("errors.Is(err, Code+Kind match) = false, want true")
	}
	if errors.Is(err, &DomainError{Code: 102}) {
		t.Fatalf("errors.Is matched mismatched Code")
	}
	if errors.Is(err, &DomainError{Code: 101, Kind: "billing.other"}) {
		t.Fatalf("errors.Is matched mismatched Kind")
	}
	if errors.Is(err, ErrGeneric) || errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) || errors.Is(err, ErrBadArg) {
		t.Fatalf("DomainError must not match non-domain sentinels")
	}
	if nilErr.Is(ErrDomain) {
		t.Fatalf("nil receiver must not match ErrDomain")
	}
	if err.Is((*DomainError)(nil)) {
		t.Fatalf("nil *DomainError target must not match")
	}
}

func FuzzDecodeDomainError(f *testing.F) {
	f.Add([]byte{})
	f.Add(make([]byte, 11))
	f.Add(buildDomainEnvelope(0, nil, nil, nil))
	f.Add(buildDomainEnvelope(42, []byte("kind"), []byte("msg"), []byte{1, 2, 3}))
	f.Add(buildDomainEnvelope(7, []byte("a\x00b"), []byte("c\x00d"), []byte{0}))
	f.Add(buildDomainEnvelope(9, []byte{0xff}, []byte("bad"), nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		dom, ok := decodeDomainError(data)
		if !ok {
			if dom != nil {
				t.Fatalf("ok == false must return nil DomainError")
			}
			return
		}
		if dom == nil {
			t.Fatalf("ok == true must return non-nil DomainError")
		}
		// Must never panic on Error() or Is().
		_ = dom.Error()
		if !errors.Is(dom, ErrDomain) {
			t.Fatalf("decoded DomainError must match ErrDomain")
		}
		if !errors.Is(dom, &DomainError{Code: dom.Code}) {
			t.Fatalf("decoded DomainError must match its own Code")
		}
		if dom.Kind != "" && !errors.Is(dom, &DomainError{Code: dom.Code, Kind: dom.Kind}) {
			t.Fatalf("decoded DomainError must match its own Code+Kind")
		}
	})
}
