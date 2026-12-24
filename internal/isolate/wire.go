// Package isolate is the Phase 4 spike (docs/ipc.md): the same Handle
// contract served from a worker process, so a fault the in-process firewall
// cannot catch — SIGKILL from the OOM killer, SIGABRT, a segfault in unsafe
// engine code, a GPU driver reset — ends the worker and not the Go service.
//
// It is internal on purpose. The transport is length-prefixed JSON frames
// (the house process contract): requests on the worker's stdin, responses on
// a protocol pipe Start appends to cmd.ExtraFiles (fd 3 when the caller passed
// no others) and names in EnvProtocolFD, replacing any previous value, so the
// worker's stdout stays its
// own. It stands in for
// the iceoryx2 shared-memory transport docs/ipc.md specifies, whose Go binding
// does not exist yet. No public entry point is added; DECISIONS.md 2026-10-08
// records what the spike found and what a public one would still need.
package isolate

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// protocolVersion is checked in the worker's hello frame. A host and worker
// built from different revisions refuse each other instead of misreading a
// frame (the I6 rule, applied to the process contract).
const protocolVersion = 2

const (
	opHello  = "hello"
	opSubmit = "submit"
	opCancel = "cancel"
)

// maxInlineInput is the in-process copy limit (R16), kept so a payload one
// mode accepts the other does not refuse.
const maxInlineInput = gusset.MaxInlineBytes

// Frame bounds. A request carries at most maxInlineInput bytes, base64 in
// JSON, so 64 KiB is generous. A response carries one result of at most
// gusset.MaxBufferBytes, which base64 inflates by 4/3.
const (
	maxRequestFrame  = 64 << 10
	maxResponseFrame = gusset.MaxBufferBytes/3*4 + 64<<10
)

type request struct {
	Op string `json:"op"`
	ID uint64 `json:"id,omitempty"`
	In []byte `json:"in,omitempty"`
	// TimeoutNS is relative to the moment the host stamped it, as in the
	// in-process CallHeader (R9): 0 means no deadline, 1 already expired.
	// Absolute monotonic readings never cross a process boundary either.
	TimeoutNS uint64  `json:"timeout_ns,omitempty"`
	Opcode    *uint32 `json:"opcode,omitempty"`
	// Trace is the context's TraceCarrier, trace id then span id, so R9
	// correlation survives the hop.
	Trace *[24]byte `json:"trace,omitempty"`
	// TraceFlags is the W3C trace-flags byte from TraceFlagsCarrier (or the
	// IsSampled() fallback), carried alongside Trace.
	TraceFlags uint8 `json:"trace_flags,omitempty"`
}

type response struct {
	Op       string     `json:"op,omitempty"`
	ID       uint64     `json:"id,omitempty"`
	Out      []byte     `json:"out,omitempty"`
	Err      *wireError `json:"err,omitempty"`
	Version  int        `json:"version,omitempty"`
	PoolSize int        `json:"pool_size,omitempty"`
}

// wireError carries a worker-side error. A *gusset.Error crosses as its
// fields plus the runtime kind Rust stamped on it (FFIKind), so errors.Is by
// code and by runtime sentinel work on the host without reading Msg.
// Sentinels carries stable tags for every exported gusset and context sentinel
// matched on the worker, so outer wrappers (such as ErrShutdown on a
// *gusset.Error) and non-FFI sentinels survive the hop losslessly while
// keeping v1 JSON fields intact.
type wireError struct {
	Code       int      `json:"code,omitempty"`
	FFIKind    uint32   `json:"ffi_kind,omitempty"`
	DomainCode uint32   `json:"domain_code,omitempty"`
	Msg        string   `json:"msg"`
	File       string   `json:"file,omitempty"`
	Line       int      `json:"line,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Sentinels  []string `json:"sentinels,omitempty"`
}

const (
	kindFFI                = ""
	kindClosed             = "closed"
	kindShutdown           = "shutdown"
	kindShutdownIncomplete = "shutdown_incomplete"
	kindDeadline           = "deadline"
	kindCanceled           = "canceled"
	kindOther              = "other"
)

type sentinelEntry struct {
	tag string
	err error
}

// wireSentinels lists every sentinel preserved across the wire in a fixed
// order so encoded frames are deterministic.
var wireSentinels = []sentinelEntry{
	{tag: kindClosed, err: gusset.ErrClosed},
	{tag: kindShutdown, err: gusset.ErrShutdown},
	{tag: "shutdown_incomplete", err: gusset.ErrShutdownIncomplete},
	{tag: "nil_handle", err: gusset.ErrNilHandle},
	{tag: "nil_context", err: gusset.ErrNilContext},
	{tag: "nil_buffer", err: gusset.ErrNilBuffer},
	{tag: "input_too_large", err: gusset.ErrInputTooLarge},
	{tag: "unknown_ticket", err: gusset.ErrUnknownTicket},
	{tag: "ticket_busy", err: gusset.ErrTicketBusy},
	{tag: "too_many_uncollected", err: gusset.ErrTooManyUncollected},
	{tag: kindDeadline, err: contextDeadlineExceeded},
	{tag: kindCanceled, err: contextCanceled},
}

var sentinelByTag = map[string]error{
	kindClosed:             gusset.ErrClosed,
	kindShutdown:           gusset.ErrShutdown,
	"shutdown_incomplete":  gusset.ErrShutdownIncomplete,
	"nil_handle":           gusset.ErrNilHandle,
	"nil_context":          gusset.ErrNilContext,
	"nil_buffer":           gusset.ErrNilBuffer,
	"input_too_large":      gusset.ErrInputTooLarge,
	"unknown_ticket":       gusset.ErrUnknownTicket,
	"ticket_busy":          gusset.ErrTicketBusy,
	"too_many_uncollected": gusset.ErrTooManyUncollected,
	kindDeadline:           contextDeadlineExceeded,
	kindCanceled:           contextCanceled,
}

func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	var sentinels []string
	for _, s := range wireSentinels {
		if errors.Is(err, s.err) {
			sentinels = append(sentinels, s.tag)
		}
	}
	if fe, ok := errors.AsType[*gusset.Error](err); ok {
		return &wireError{
			Code:       fe.Code,
			FFIKind:    ffi.ErrorKind(fe),
			DomainCode: fe.DomainCode,
			Msg:        fe.Msg,
			File:       fe.File,
			Line:       fe.Line,
			Kind:       kindFFI,
			Sentinels:  sentinels,
		}
	}
	kind := kindOther
	switch {
	case errors.Is(err, gusset.ErrClosed):
		kind = kindClosed
	case errors.Is(err, gusset.ErrShutdownIncomplete):
		kind = kindShutdownIncomplete
	case errors.Is(err, gusset.ErrShutdown):
		kind = kindShutdown
	case errors.Is(err, contextDeadlineExceeded):
		kind = kindDeadline
	case errors.Is(err, contextCanceled):
		kind = kindCanceled
	}
	return &wireError{Msg: err.Error(), Kind: kind, Sentinels: sentinels}
}

func (w *wireError) decode() error {
	if w == nil {
		return nil
	}
	var matched []error
	appendUnique := func(target error) {
		if target == nil {
			return
		}
		if slices.Contains(matched, target) {
			return
		}
		matched = append(matched, target)
	}
	for _, tag := range w.Sentinels {
		appendUnique(sentinelByTag[tag])
	}

	if w.Kind == kindFFI {
		fe := ffi.NewError(w.Code, w.FFIKind, w.Msg, w.File, w.Line)
		fe.DomainCode = w.DomainCode
		if len(matched) == 0 {
			return fe
		}
		errs := make([]error, 0, 1+len(matched))
		errs = append(errs, fe)
		errs = append(errs, matched...)
		return &remoteMultiError{msg: fe.Error(), errs: errs}
	}

	var kindBase error
	switch w.Kind {
	case kindClosed:
		kindBase = gusset.ErrClosed
	case kindShutdown:
		kindBase = gusset.ErrShutdown
	case kindShutdownIncomplete:
		kindBase = gusset.ErrShutdownIncomplete
	case kindDeadline:
		kindBase = contextDeadlineExceeded
	case kindCanceled:
		kindBase = contextCanceled
	}
	if len(matched) == 0 {
		if kindBase != nil {
			return &remoteError{msg: w.Msg, base: kindBase}
		}
		return &remoteError{msg: w.Msg}
	}
	appendUnique(kindBase)
	return &remoteMultiError{msg: w.Msg, errs: matched}
}

// remoteError keeps the worker's text and the sentinel it matched there.
type remoteError struct {
	msg  string
	base error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.base }

// remoteMultiError keeps the error text and every sentinel or FFI error
// reconstructed from wireError.Sentinels.
type remoteMultiError struct {
	msg  string
	errs []error
}

func (e *remoteMultiError) Error() string   { return e.msg }
func (e *remoteMultiError) Unwrap() []error { return e.errs }

// boundedFrameWriter buffers JSON encoded by json.NewEncoder while refusing
// writes that would exceed limit bytes (plus one trailing '\n' appended by
// json.Encoder.Encode, which writeFrame trims before framing).
type boundedFrameWriter struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedFrameWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Allow 1 extra byte only for json.Encoder.Encode's trailing '\n'.
	rem := b.limit - b.buf.Len()
	if len(p) > rem+1 || (len(p) == rem+1 && p[len(p)-1] != '\n') {
		return 0, fmt.Errorf("isolate: frame exceeds the %d-byte limit", b.limit)
	}
	return b.buf.Write(p)
}

// writeFrame writes v as a 4-byte big-endian length and a JSON body.
func writeFrame(w io.Writer, v any, limit int) error {
	if limit < 0 {
		return fmt.Errorf("isolate: frame exceeds the %d-byte limit", limit)
	}
	bw := boundedFrameWriter{limit: limit}
	if err := json.NewEncoder(&bw).Encode(v); err != nil {
		return err
	}
	body := bytes.TrimSuffix(bw.buf.Bytes(), []byte{'\n'})
	if len(body) > limit {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", len(body), limit)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// frameError is an incomplete frame. consumed is every byte already copied
// out of the reader, in order. Unwrap is the read error.
type frameError struct {
	err      error
	consumed []byte
}

func (e *frameError) Error() string { return e.err.Error() }
func (e *frameError) Unwrap() error { return e.err }

// readFrame reads one frame into v, refusing a declared length over limit
// before allocating it. A clean EOF between frames is io.EOF; EOF inside one
// is io.ErrUnexpectedEOF.
func readFrame(r *bufio.Reader, limit int, v any) error {
	var hdr [4]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n > 0 {
			return &frameError{err: err, consumed: append([]byte(nil), hdr[:n]...)}
		}
		return err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if uint64(length) > uint64(limit) {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", length, limit)
	}
	body, err := io.ReadAll(io.LimitReader(r, int64(length)))
	if err == nil && len(body) == int(length) {
		return json.Unmarshal(body, v)
	}
	consumed := make([]byte, 4+len(body))
	copy(consumed, hdr[:])
	copy(consumed[4:], body)
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return &frameError{err: err, consumed: consumed}
}
