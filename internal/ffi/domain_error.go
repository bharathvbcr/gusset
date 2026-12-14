package ffi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"
)

// ErrDomain matches any *DomainError returned across the FFI boundary via
// FFI_DOMAIN_ERR. It never matches ErrGeneric, ErrPanic, ErrPoisoned, or
// ErrBadArg.
var ErrDomain = errors.New("gusset: domain error")

// DomainError represents a typed application error returned by a Rust engine
// across FFI_DOMAIN_ERR without poisoning the handle.
type DomainError struct {
	Code   uint32
	Kind   string
	Msg    string
	Detail []byte
}

func (e *DomainError) Error() string {
	if e == nil {
		return "gusset domain error: <nil>"
	}
	if e.Kind != "" {
		return fmt.Sprintf("gusset domain error [%d %s]: %s", e.Code, e.Kind, e.Msg)
	}
	return fmt.Sprintf("gusset domain error [%d]: %s", e.Code, e.Msg)
}

// Is reports whether target matches this DomainError.
//
// It matches ErrDomain, or any non-nil *DomainError with the same Code (and
// the same Kind when target specifies a non-empty Kind).
func (e *DomainError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == ErrDomain {
		return true
	}
	t, ok := target.(*DomainError)
	if !ok || t == nil {
		return false
	}
	if e.Code != t.Code {
		return false
	}
	if t.Kind != "" && e.Kind != t.Kind {
		return false
	}
	return true
}

const domainEnvelopeHeaderBytes = 12

// decodeDomainError decodes the NUL-safe little-endian binary envelope carried
// in FfiStatus.msg for FFI_DOMAIN_ERR:
//
//	[domain_code: u32 LE][kind_len: u32 LE][msg_len: u32 LE][kind_utf8][msg_utf8][detail_bytes]
//
// Returns (nil, false) if raw is truncated, has overflowing lengths, or
// contains invalid UTF-8 in kind or msg.
func decodeDomainError(raw []byte) (*DomainError, bool) {
	if len(raw) < domainEnvelopeHeaderBytes {
		return nil, false
	}
	code := binary.LittleEndian.Uint32(raw[0:4])
	kindLen := uint64(binary.LittleEndian.Uint32(raw[4:8]))
	msgLen := uint64(binary.LittleEndian.Uint32(raw[8:12]))

	bodyLen := uint64(len(raw) - domainEnvelopeHeaderBytes)
	if kindLen > bodyLen || msgLen > bodyLen-kindLen {
		return nil, false
	}

	kindEnd := domainEnvelopeHeaderBytes + int(kindLen)
	msgEnd := kindEnd + int(msgLen)
	kindBytes := raw[domainEnvelopeHeaderBytes:kindEnd]
	msgBytes := raw[kindEnd:msgEnd]
	detailBytes := raw[msgEnd:]

	if !utf8.Valid(kindBytes) || !utf8.Valid(msgBytes) {
		return nil, false
	}

	var detail []byte
	if len(detailBytes) > 0 {
		detail = make([]byte, len(detailBytes))
		copy(detail, detailBytes)
	}

	return &DomainError{
		Code:   code,
		Kind:   string(kindBytes),
		Msg:    string(msgBytes),
		Detail: detail,
	}, true
}
