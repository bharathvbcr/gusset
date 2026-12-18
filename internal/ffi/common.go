//go:build (cgo && !windows) || (gusset_cdylib && (linux || darwin))

package ffi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unsafe"
)

// Error represents an error returned across the FFI boundary.
type Error struct {
	Code int
	Msg  string
	File string
	Line int
}

func (e *Error) Error() string {
	if e.File != "" && e.Line > 0 {
		return fmt.Sprintf("gusset error [%d]: %s (at %s:%d)", e.Code, e.Msg, e.File, e.Line)
	}
	return fmt.Sprintf("gusset error [%d]: %s", e.Code, e.Msg)
}

func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	if t, ok := target.(*Error); ok {
		return e.Code == t.Code
	}
	// Rust reports cooperative cancel as FFI_ERR with "cancelled: {reason}".
	// Callers already use errors.Is(..., context.DeadlineExceeded / Canceled);
	// matching only *Error by code made a correctly cancelled job look unexpected.
	switch target {
	case context.DeadlineExceeded:
		return e.Msg == "cancelled: DeadlineExceeded"
	case context.Canceled:
		return e.Msg == "cancelled: Explicit"
	case ErrShutdown:
		// Work cancelled by, or refused because of, gusset_shutdown.
		return e.Msg == "cancelled: Shutdown" || e.Msg == "gusset runtime is shutting down"
	case ErrShutdownIncomplete:
		return e.Msg == shutdownIncompleteMsg
	}
	return false
}

// ErrShutdown matches work cancelled by Shutdown, or refused after it. It is
// deliberately not context.Canceled: the caller's context was still live.
var ErrShutdown = errors.New("gusset: runtime is shutting down")

// ErrShutdownIncomplete matches a Shutdown whose drain budget expired with work
// still running (an engine that does not call JobContext::check).
var ErrShutdownIncomplete = errors.New("gusset: shutdown drain budget expired with work in flight")

const shutdownIncompleteMsg = "shutdown drain budget expired with work in flight"

// Sentinel errors for matching with errors.Is.
var (
	ErrGeneric  = &Error{Code: FFI_ERR}
	ErrPanic    = &Error{Code: FFI_PANIC}
	ErrPoisoned = &Error{Code: FFI_POISONED}
	ErrBadArg   = &Error{Code: FFI_BAD_ARG}
)

// CallHeader is the Go representation of the 40-byte CallHeader.
type CallHeader struct {
	TraceID   [16]byte
	SpanID    [8]byte
	TimeoutNS uint64
	Flags     uint32
	Reserved  uint32
}

// AbiTypeCount is the number of repr(C) types whose layout is verified at init.
// Order: CallHeader, FfiStatus, AbiLayout, AllocStats.
const AbiTypeCount = 4

// AbiFieldCount is the number of named fields across those structs, in the
// same struct order and in each struct's declaration order. It has to match
// the count Rust returns from gusset_abi_fields; a mismatch is a refused start.
const AbiFieldCount = 17

// AbiFieldNames labels AbiFieldCount for panic text. The index is the contract.
var AbiFieldNames = [AbiFieldCount]string{
	"CallHeader.trace_id",
	"CallHeader.span_id",
	"CallHeader.timeout_ns",
	"CallHeader.flags",
	"CallHeader.reserved",
	"FfiStatus.code",
	"FfiStatus.msg",
	"FfiStatus.msg_len",
	"FfiStatus.file",
	"FfiStatus.file_len",
	"FfiStatus.line",
	"AbiLayout.version",
	"AbiLayout.sizes",
	"AbiLayout.aligns",
	"AllocStats.live_bytes",
	"AllocStats.peak_bytes",
	"AllocStats.alloc_count",
}

// AbiTypeNames labels the entries of AbiLayout for error messages.
var AbiTypeNames = [AbiTypeCount]string{"CallHeader", "FfiStatus", "AbiLayout", "AllocStats"}

// AbiLayout is the Go representation of AbiLayout.
type AbiLayout struct {
	Version uint32
	Sizes   [AbiTypeCount]uint32
	Aligns  [AbiTypeCount]uint32
}

// AllocStats is the Go representation of AllocStats.
type AllocStats struct {
	LiveBytes  uint64
	PeakBytes  uint64
	AllocCount uint64
}

// Ring is an attached completion ring (gusset_handle_ring). Every pointer is
// Rust memory that stays valid until RingRelease(Owner), whatever happens to
// the handle.
type Ring struct {
	Owner    unsafe.Pointer
	Shared   unsafe.Pointer
	Slots    unsafe.Pointer
	Capacity uint64
}

// The two calls Init makes into Rust, as variables so a test can stand in for
// them. A panic inside gusset_init cannot be provoked in a production build,
// and no export or environment knob may exist that does it.
var (
	cInit     = rawInit
	drainLogs = DrainLogs
)

// initLogBytes is the size of the buffer Init drains the log ring into: the
// ring's whole capacity (LOG_RING_CAPACITY, 64 KiB), so one drain returns every
// line it holds and the last one is the newest.
const initLogBytes = 64 << 10

// Init initializes the Gusset runtime. gusset_init has no status out-parameter,
// so on a non-OK code the reason exists only as a line in the Rust log ring;
// Init drains the ring once and appends its last line to the error.
func Init() error {
	code := cInit()
	if code == FFI_OK {
		return nil
	}
	msg := "initialization failed"
	buf := make([]byte, initLogBytes)
	n := drainLogs(buf)
	if n > len(buf) {
		n = len(buf)
	}
	if line := lastLogLine(buf[:n]); line != "" {
		msg += ": " + line
	}
	return &Error{Code: code, Msg: msg}
}

// lastLogLine returns the last non-empty line of drained log bytes.
func lastLogLine(b []byte) string {
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

const shutdownPanicMsg = "shutdown panicked; drain state unknown"

// shutdownError maps gusset_shutdown's return code. Only FFI_ERR means the
// drain budget expired: every non-OK code used to become that message, so a
// panic caught inside shutdown read as ErrShutdownIncomplete.
func shutdownError(code int) error {
	switch code {
	case FFI_OK:
		return nil
	case FFI_ERR:
		return &Error{Code: code, Msg: shutdownIncompleteMsg}
	case FFI_PANIC:
		return &Error{Code: code, Msg: shutdownPanicMsg}
	default:
		return &Error{Code: code, Msg: fmt.Sprintf("shutdown failed with unexpected code %d", code)}
	}
}
