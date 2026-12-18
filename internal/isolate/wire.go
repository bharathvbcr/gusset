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
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/bharathvbcr/gusset"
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
const maxInlineInput = 4096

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
}

type response struct {
	Op              string     `json:"op,omitempty"`
	ID              uint64     `json:"id,omitempty"`
	Out             []byte     `json:"out,omitempty"`
	Err             *wireError `json:"err,omitempty"`
	Version         int        `json:"version,omitempty"`
	PoolSize        int        `json:"pool_size,omitempty"`
	MaxInlineInput  int        `json:"max_inline_input,omitempty"`
	MaxRequestFrame int        `json:"max_request_frame,omitempty"`
}

// wireFFIError carries the structured fields of a *gusset.Error across the
// process boundary so errors.As and code-based errors.Is work unchanged.
type wireFFIError struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
}

// wireError carries a worker-side error. A *gusset.Error crosses in FFI, and
// every matching gusset and context sentinel crosses as a machine-readable code
// in ErrorCodes even when FFI is present, so wrapped sentinel chains survive
// the hop losslessly.
type wireError struct {
	Msg        string        `json:"msg"`
	FFI        *wireFFIError `json:"ffi,omitempty"`
	ErrorCodes []string      `json:"error_codes,omitempty"`
}

type wireSentinel struct {
	code string
	err  error
}

// wireSentinelList is the deterministic encoding order for all non-FFI gusset
// and context sentinels, modeled on GoSree's SolveError::code / engineKinds
// contract.
var wireSentinelList = []wireSentinel{
	{"closed", gusset.ErrClosed},
	{"shutdown", gusset.ErrShutdown},
	{"shutdown_incomplete", gusset.ErrShutdownIncomplete},
	{"nil_handle", gusset.ErrNilHandle},
	{"nil_context", gusset.ErrNilContext},
	{"nil_buffer", gusset.ErrNilBuffer},
	{"input_too_large", gusset.ErrInputTooLarge},
	{"unknown_ticket", gusset.ErrUnknownTicket},
	{"ticket_busy", gusset.ErrTicketBusy},
	{"too_many_uncollected", gusset.ErrTooManyUncollected},
	{"buffer_budget", gusset.ErrBufferBudget},
	{"deadline_exceeded", contextDeadlineExceeded},
	{"canceled", contextCanceled},
}

var wireSentinelMap = func() map[string]error {
	m := make(map[string]error, len(wireSentinelList))
	for _, s := range wireSentinelList {
		m[s.code] = s.err
	}
	return m
}()

func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	w := &wireError{Msg: err.Error()}
	var fe *gusset.Error
	if errors.As(err, &fe) && fe != nil {
		w.FFI = &wireFFIError{
			Code: fe.Code,
			Msg:  fe.Msg,
			File: fe.File,
			Line: fe.Line,
		}
	}
	for _, s := range wireSentinelList {
		if errors.Is(err, s.err) {
			w.ErrorCodes = append(w.ErrorCodes, s.code)
		}
	}
	return w
}

func (w *wireError) decode() error {
	if w == nil {
		return nil
	}
	var causes []error
	msg := w.Msg
	if w.FFI != nil {
		fe := &gusset.Error{
			Code: w.FFI.Code,
			Msg:  w.FFI.Msg,
			File: w.FFI.File,
			Line: w.FFI.Line,
		}
		causes = append(causes, fe)
		if msg == "" {
			msg = fe.Error()
		}
	}
	if len(w.ErrorCodes) > 0 {
		seen := make(map[string]struct{}, len(w.ErrorCodes))
		for _, code := range w.ErrorCodes {
			if _, dup := seen[code]; dup {
				continue
			}
			if sentinel, ok := wireSentinelMap[code]; ok {
				seen[code] = struct{}{}
				causes = append(causes, sentinel)
			}
		}
	}
	return &remoteError{msg: msg, causes: causes}
}

// remoteError keeps the worker's text and every error identity (*gusset.Error
// and sentinel) it matched there.
type remoteError struct {
	msg    string
	causes []error
}

func (e *remoteError) Error() string   { return e.msg }
func (e *remoteError) Unwrap() []error { return e.causes }

// writeFrame writes v as a 4-byte big-endian length and a JSON body.
func writeFrame(w io.Writer, v any, limit int) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", len(body), limit)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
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
	if len(body) == int(length) {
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
