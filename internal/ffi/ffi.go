//go:build linux || darwin

//go:generate go run gen.go

package ffi

/*
// Linking modes.
//
// The default resolves libgusset.a out of this checkout's target/gusset
// directory, which is how the repository's own build and tests work. `go
// generate ./internal/ffi` fills it: it copies the archive cargo built (target/
// release, else target/debug) with its LLVM bitcode sections removed, because Go
// 1.26.11 and 1.27.4 refuse a library with those sections in any local -L
// directory (GO-2026-6853), and cargo's own output directories hold several.
// Run it after every cargo build: a tree never staged fails the link with
// "library 'gusset' not found", and one staged before keeps linking the staged
// copy until the next generate. A generate that fails removes the staged copy.
// That path does not exist for
// anyone consuming Gusset as a Go module: target/ is gitignored, so it is not in
// the module zip, and the module cache is read-only anyway. An adopter building
// against the published module gets "ld: library 'gusset' not found" plus a
// "search path not found" warning naming a directory they have never heard of.
//
// Two supported ways out, both documented in docs/adoption.md:
//
//   - Build with -tags gusset_pkgconfig after `make install`, which writes
//     gusset.pc alongside the archive.
//   - Or point the linker at the archive directly:
//     CGO_LDFLAGS="-L/path/to/lib" go build ./...
//
// Under R14 an adopter links exactly one Rust staticlib, built from an umbrella
// crate pulling in both Gusset and their engine. Because the library name below is
// fixed, that umbrella crate must set [lib] name = "gusset" so its output is
// libgusset.a whatever the package is called.

#cgo CFLAGS: -I${SRCDIR}
#cgo !gusset_pkgconfig LDFLAGS: -L${SRCDIR}/../../target/gusset -lgusset -lpthread -lm -ldl
#cgo gusset_pkgconfig pkg-config: gusset
#cgo noescape gusset_abi_layout
#cgo nocallback gusset_abi_layout
#cgo noescape gusset_abi_fields
#cgo nocallback gusset_abi_fields
#cgo noescape gusset_init
#cgo nocallback gusset_init
#cgo noescape gusset_shutdown
#cgo nocallback gusset_shutdown
#cgo noescape gusset_handle_open
#cgo nocallback gusset_handle_open
#cgo noescape gusset_handle_close
#cgo nocallback gusset_handle_close
#cgo noescape gusset_submit
#cgo nocallback gusset_submit
#cgo noescape gusset_take
#cgo nocallback gusset_take
#cgo noescape gusset_cancel
#cgo nocallback gusset_cancel
#cgo noescape gusset_cancel_all
#cgo nocallback gusset_cancel_all
#cgo noescape gusset_status_free
#cgo nocallback gusset_status_free
#cgo noescape gusset_alloc_stats
#cgo nocallback gusset_alloc_stats
#cgo noescape gusset_drain_logs
#cgo nocallback gusset_drain_logs
#cgo noescape gusset_buf_alloc
#cgo nocallback gusset_buf_alloc
#cgo noescape gusset_buf_free
#cgo nocallback gusset_buf_free
#cgo noescape gusset_handle_ring
#cgo nocallback gusset_handle_ring
#cgo noescape gusset_ring_release
#cgo nocallback gusset_ring_release
#include "gusset.h"
*/
import "C"
import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"unsafe"
)

const (
	FFI_OK       = int(C.FFI_OK)
	FFI_ERR      = int(C.FFI_ERR)
	FFI_PANIC    = int(C.FFI_PANIC)
	FFI_POISONED = int(C.FFI_POISONED)
	FFI_BAD_ARG  = int(C.FFI_BAD_ARG)
)

const (
	FFI_KIND_ENGINE              = uint32(C.FFI_KIND_ENGINE)
	FFI_KIND_CANCELED            = uint32(C.FFI_KIND_CANCELED)
	FFI_KIND_DEADLINE_EXCEEDED   = uint32(C.FFI_KIND_DEADLINE_EXCEEDED)
	FFI_KIND_SHUTDOWN            = uint32(C.FFI_KIND_SHUTDOWN)
	FFI_KIND_SHUTDOWN_INCOMPLETE = uint32(C.FFI_KIND_SHUTDOWN_INCOMPLETE)
)

// Error represents an error returned across the FFI boundary.
type Error struct {
	Code int
	// DomainCode is the code the engine put in its JobError, or 0 when it set
	// none. It never changes Code, so errors.Is(err, ErrGeneric) still matches.
	DomainCode uint32
	Msg        string
	File       string
	Line       int
	kind       uint32
}

// ErrorKind returns the unexported runtime error kind discriminator of e.
func ErrorKind(e *Error) uint32 {
	if e == nil {
		return FFI_KIND_ENGINE
	}
	return e.kind
}

// NewError constructs an Error with an explicit runtime kind discriminator.
// Used by internal/isolate to reconstruct authenticated runtime errors without
// consulting Msg.
func NewError(code int, kind uint32, msg, file string, line int) *Error {
	return &Error{
		Code: code,
		Msg:  msg,
		File: file,
		Line: line,
		kind: kind,
	}
}

func (e *Error) Error() string {
	if e.File != "" && e.Line > 0 {
		return fmt.Sprintf("gusset error [%d]: %s (at %s:%d)", e.Code, e.Msg, e.File, e.Line)
	}
	if e.DomainCode != 0 {
		return fmt.Sprintf("gusset error [%d] (domain %d): %s", e.Code, e.DomainCode, e.Msg)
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
	if e.Code != FFI_ERR {
		return false
	}
	switch target {
	case context.DeadlineExceeded:
		return e.kind == FFI_KIND_DEADLINE_EXCEEDED
	case context.Canceled:
		return e.kind == FFI_KIND_CANCELED
	case ErrShutdown:
		return e.kind == FFI_KIND_SHUTDOWN
	case ErrShutdownIncomplete:
		return e.kind == FFI_KIND_SHUTDOWN_INCOMPLETE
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

// checkStatus is the epilogue of the exports that return only an error: nil
// for FFI_OK, otherwise the error the export wrote into st. A plain function
// rather than one taking the call as a closure, so st stays on the caller's
// stack. The exports that also return values keep their own one-line check.
//
// HandleClose, Cancel, CancelAll and BufFree are therefore two lines each,
// differing only in the export they call, and stay separate on purpose. cgo
// cannot pass an export as a Go value: a closure or func-value helper moves st
// to the heap (`go build -gcflags=-m`), one allocation per large-result Wait
// through BufFree. A C trampoline in the preamble avoids the allocation but
// routes the calls around their own noescape and nocallback directives (R5),
// and DevMap pairs the trampolines just the same. The two structural clone
// groups DevMap reports here are this decision, not an unfolded duplicate
// (DECISIONS.md 2026-10-08).
func checkStatus(code C.int32_t, st *C.FfiStatus) error {
	if code != C.FFI_OK {
		return statusToError(st)
	}
	return nil
}

// ffiStatus names the C status struct for the package's tests, which cannot
// import "C".
type ffiStatus = C.FfiStatus

// statusToError turns the status an export filled in into an error. Every
// caller reaches it only because the export returned a non-OK code, so a
// status that is nil or says FFI_OK is a disagreement between the two. It used
// to return nil there, and the caller then returned a zero value (a nil
// handle, buffer or ticket) with a nil error. That is an error, and a loud
// one: the status is freed and a FFI_ERR describes the disagreement.
func statusToError(st *C.FfiStatus) error {
	if st == nil || st.code == C.FFI_OK {
		if st != nil {
			C.gusset_status_free(st)
		}
		return &Error{
			Code: FFI_ERR,
			Msg:  "export returned an error code but its status reports FFI_OK",
		}
	}

	code := int(st.code)
	kind := uint32(st.kind)
	var msg string
	if st.msg != nil && st.msg_len > 0 {
		msgLen := min(st.msg_len, 65536)
		b := C.GoBytes(unsafe.Pointer(st.msg), C.int(msgLen))
		msg = string(b)
	}

	var file string
	if st.file != nil && st.file_len > 0 {
		fileLen := min(st.file_len, 4096)
		b := C.GoBytes(unsafe.Pointer(st.file), C.int(fileLen))
		file = string(b)
	}
	line := int(st.line)
	domainCode := uint32(st.domain_code)

	C.gusset_status_free(st)

	return &Error{
		Code:       code,
		DomainCode: domainCode,
		Msg:        msg,
		File:       file,
		Line:       line,
		kind:       kind,
	}
}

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

// AbiFieldCount is the number of named fields across all repr(C) structs
// crossing the boundary, in struct order (CallHeader, FfiStatus, AbiLayout,
// AllocStats, RingShared, Slot) and declaration order within each struct. It
// has to match the count Rust returns from gusset_abi_fields; a mismatch is a
// refused start.
const AbiFieldCount = 31

// AbiFieldNames labels AbiFieldCount for panic text. The index is the contract.
var AbiFieldNames = [AbiFieldCount]string{
	"CallHeader.trace_id",
	"CallHeader.span_id",
	"CallHeader.timeout_ns",
	"CallHeader.flags",
	"CallHeader.reserved",
	"FfiStatus.code",
	"FfiStatus.kind",
	"FfiStatus.msg",
	"FfiStatus.msg_len",
	"FfiStatus.file",
	"FfiStatus.file_len",
	"FfiStatus.line",
	"FfiStatus.domain_code",
	"AbiLayout.version",
	"AbiLayout.sizes",
	"AbiLayout.aligns",
	"AllocStats.live_bytes",
	"AllocStats.peak_bytes",
	"AllocStats.alloc_count",
	"AllocStats.device_live_bytes",
	"AllocStats.unified_device_bytes",
	"RingShared.capacity",
	"RingShared.slot_bytes",
	"RingShared.waiting",
	"RingShared.overflow",
	"Slot.seq",
	"Slot.queue_delay_ns",
	"Slot.exec_ns",
	"Slot.worker_id",
	"Slot.outcome_flags",
	"Slot.words",
}

// FlagDiagnosticEngine opts a submission into the built-in diagnostic engine.
// See GUSSET_FLAG_DIAGNOSTIC_ENGINE in gusset.h.
const FlagDiagnosticEngine uint32 = C.GUSSET_FLAG_DIAGNOSTIC_ENGINE

// FlagInlineCompletion asks for small successful results inside the
// completion record. See GUSSET_FLAG_INLINE_COMPLETION in gusset.h.
const FlagInlineCompletion uint32 = C.GUSSET_FLAG_INLINE_COMPLETION

// FlagTelemetry asks workers to write per-call timings into the completion
// ring slot. See GUSSET_FLAG_TELEMETRY in gusset.h.
const FlagTelemetry uint32 = C.GUSSET_FLAG_TELEMETRY

// FlagInlineError asks for engine errors with small messages inside the
// completion record. See GUSSET_FLAG_INLINE_ERROR in gusset.h.
const FlagInlineError uint32 = C.GUSSET_FLAG_INLINE_ERROR

// FlagTakeCopyOut opts a ticket into direct copy-out during gusset_take when
// the caller provides a large enough destination buffer.
// See GUSSET_FLAG_TAKE_COPY_OUT in gusset.h.
const FlagTakeCopyOut uint32 = C.GUSSET_FLAG_TAKE_COPY_OUT

// OpenFlagNoSpin is ORed into HandleOpen's poolSize to disable the Rust worker
// pool's spin-before-park polling loop. See GUSSET_OPEN_FLAG_NO_SPIN in gusset.h.
const OpenFlagNoSpin uint32 = C.GUSSET_OPEN_FLAG_NO_SPIN

// FlagTraceFlagsShift is the bit offset of the 8-bit W3C trace-flags byte in
// CallHeader.flags. See GUSSET_FLAG_TRACE_FLAGS_SHIFT in gusset.h.
const FlagTraceFlagsShift uint32 = C.GUSSET_FLAG_TRACE_FLAGS_SHIFT

// FlagTraceFlagsMask is the mask of the 8-bit W3C trace-flags byte in
// CallHeader.flags (bits 8..15). See GUSSET_FLAG_TRACE_FLAGS_MASK in gusset.h.
const FlagTraceFlagsMask uint32 = C.GUSSET_FLAG_TRACE_FLAGS_MASK

// Completion record layout (gusset.h).
const (
	InlineRecordFlag     uint64 = C.GUSSET_INLINE_RECORD_FLAG
	InlineErrorFlag      uint64 = C.GUSSET_INLINE_ERROR_FLAG
	InlineResultMax             = int(C.GUSSET_INLINE_RESULT_MAX)
	InlineRecordMax             = int(C.GUSSET_INLINE_RECORD_MAX)
	RingRecordMax               = int(C.GUSSET_RING_RECORD_MAX)
	InlineCancelExplicit uint64 = C.GUSSET_INLINE_CANCEL_EXPLICIT
	InlineCancelDeadline uint64 = C.GUSSET_INLINE_CANCEL_DEADLINE
	InlineCancelShutdown uint64 = C.GUSSET_INLINE_CANCEL_SHUTDOWN
)

// TakeOwnedFlag marks a Take buffer id as the result's own buffer, which the
// caller frees once consumed. Taken from the header so Go and Rust share one
// definition (tests/rust/constants_match.rs checks the Rust side).
const TakeOwnedFlag uint64 = C.GUSSET_TAKE_OWNED_FLAG

// AbiLayout is the Go representation of AbiLayout.
type AbiLayout struct {
	Version uint32
	Sizes   [AbiTypeCount]uint32
	Aligns  [AbiTypeCount]uint32
}

// AllocStats is the Go representation of AllocStats.
type AllocStats struct {
	LiveBytes          uint64
	PeakBytes          uint64
	AllocCount         uint64
	DeviceLiveBytes    uint64
	UnifiedDeviceBytes uint64
}

// AbiLayout retrieves the runtime ABI layout from Rust.
// LocalLayout reports the sizes and alignments cgo actually compiled for the four
// ABI structs, in the same order as AbiLayout.
//
// internal/ffi/gusset.h is hand-maintained, not generated, so it can drift from the
// Rust definitions. Comparing Rust's self-reported layout against this — rather than
// only against hand-typed Go constants — is what catches that drift, and it stays
// correct on any pointer width.
func LocalLayout() ([AbiTypeCount]uint32, [AbiTypeCount]uint32) {
	var (
		header C.CallHeader
		status C.FfiStatus
		layout C.AbiLayout
		stats  C.AllocStats
	)
	sizes := [AbiTypeCount]uint32{
		uint32(unsafe.Sizeof(header)),
		uint32(unsafe.Sizeof(status)),
		uint32(unsafe.Sizeof(layout)),
		uint32(unsafe.Sizeof(stats)),
	}
	aligns := [AbiTypeCount]uint32{
		uint32(unsafe.Alignof(header)),
		uint32(unsafe.Alignof(status)),
		uint32(unsafe.Alignof(layout)),
		uint32(unsafe.Alignof(stats)),
	}
	return sizes, aligns
}

// LocalFieldLayout is the offset and size of every named field, measured on the
// structs cgo compiled from gusset.h. Declaration order matches Rust's
// gusset_abi_fields table. These are compiler facts, not the Go mirror structs:
// Submit copies CallHeader field by field, so a reorder of the Go struct would
// not be the layout Rust writes.
func LocalFieldLayout() (offsets, sizes [AbiFieldCount]uint32) {
	var (
		header C.CallHeader
		status C.FfiStatus
		layout C.AbiLayout
		stats  C.AllocStats
	)
	offsets = [AbiFieldCount]uint32{
		uint32(unsafe.Offsetof(header.trace_id)),
		uint32(unsafe.Offsetof(header.span_id)),
		uint32(unsafe.Offsetof(header.timeout_ns)),
		uint32(unsafe.Offsetof(header.flags)),
		uint32(unsafe.Offsetof(header.reserved)),
		uint32(unsafe.Offsetof(status.code)),
		uint32(unsafe.Offsetof(status.kind)),
		uint32(unsafe.Offsetof(status.msg)),
		uint32(unsafe.Offsetof(status.msg_len)),
		uint32(unsafe.Offsetof(status.file)),
		uint32(unsafe.Offsetof(status.file_len)),
		uint32(unsafe.Offsetof(status.line)),
		uint32(unsafe.Offsetof(status.domain_code)),
		uint32(unsafe.Offsetof(layout.version)),
		uint32(unsafe.Offsetof(layout.sizes)),
		uint32(unsafe.Offsetof(layout.aligns)),
		uint32(unsafe.Offsetof(stats.live_bytes)),
		uint32(unsafe.Offsetof(stats.peak_bytes)),
		uint32(unsafe.Offsetof(stats.alloc_count)),
		uint32(unsafe.Offsetof(stats.device_live_bytes)),
		uint32(unsafe.Offsetof(stats.unified_device_bytes)),
		uint32(RingOffCapacity),
		uint32(RingOffSlotBytes),
		uint32(RingOffWaiting),
		uint32(RingOffOverflow),
		0,
		uint32(RingSlotOffQueueDelayNS),
		uint32(RingSlotOffExecNS),
		uint32(RingSlotOffWorkerID),
		uint32(RingSlotOffOutcomeFlags),
		uint32(RingSlotOffRecord),
	}
	sizes = [AbiFieldCount]uint32{
		uint32(unsafe.Sizeof(header.trace_id)),
		uint32(unsafe.Sizeof(header.span_id)),
		uint32(unsafe.Sizeof(header.timeout_ns)),
		uint32(unsafe.Sizeof(header.flags)),
		uint32(unsafe.Sizeof(header.reserved)),
		uint32(unsafe.Sizeof(status.code)),
		uint32(unsafe.Sizeof(status.kind)),
		uint32(unsafe.Sizeof(status.msg)),
		uint32(unsafe.Sizeof(status.msg_len)),
		uint32(unsafe.Sizeof(status.file)),
		uint32(unsafe.Sizeof(status.file_len)),
		uint32(unsafe.Sizeof(status.line)),
		uint32(unsafe.Sizeof(status.domain_code)),
		uint32(unsafe.Sizeof(layout.version)),
		uint32(unsafe.Sizeof(layout.sizes)),
		uint32(unsafe.Sizeof(layout.aligns)),
		uint32(unsafe.Sizeof(stats.live_bytes)),
		uint32(unsafe.Sizeof(stats.peak_bytes)),
		uint32(unsafe.Sizeof(stats.alloc_count)),
		uint32(unsafe.Sizeof(stats.device_live_bytes)),
		uint32(unsafe.Sizeof(stats.unified_device_bytes)),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint32(0))),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint64(0))),
		uint32(unsafe.Sizeof(uint32(0))),
		uint32(unsafe.Sizeof(uint32(0))),
		uint32(RingRecordMax),
	}
	return offsets, sizes
}

// RustFieldLayout asks the linked staticlib for the same table. n is the count
// Rust reports; it is AbiFieldCount only when this package and the archive
// agree on how many fields cross. A short cap is not used here: the caller
// buffer is exactly AbiFieldCount, and a larger report is returned without
// writing past it.
func RustFieldLayout() (offsets, sizes [AbiFieldCount]uint32, n uint32) {
	reported := uint32(C.gusset_abi_fields(nil, nil, 0))
	if reported != AbiFieldCount {
		return offsets, sizes, reported
	}
	C.gusset_abi_fields(
		(*C.uint32_t)(unsafe.Pointer(&offsets[0])),
		(*C.uint32_t)(unsafe.Pointer(&sizes[0])),
		C.uint32_t(AbiFieldCount),
	)
	return offsets, sizes, reported
}

// AbiTypeNames labels the entries of AbiLayout for error messages.
var AbiTypeNames = [AbiTypeCount]string{"CallHeader", "FfiStatus", "AbiLayout", "AllocStats"}

func GetAbiLayout() AbiLayout {
	var cLayout C.AbiLayout
	C.gusset_abi_layout(&cLayout)
	out := AbiLayout{Version: uint32(cLayout.version)}
	for i := range AbiTypeCount {
		out.Sizes[i] = uint32(cLayout.sizes[i])
		out.Aligns[i] = uint32(cLayout.aligns[i])
	}
	return out
}

// The two calls Init makes into Rust, as variables so a test can stand in for
// them. A panic inside gusset_init cannot be provoked in a production build,
// and no export or environment knob may exist that does it.
var (
	cInit     = func() int { return int(C.gusset_init()) }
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
	if n < 0 {
		n = 0
	} else if n > len(buf) {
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

// Shutdown shuts down the Gusset runtime.
func Shutdown(drainMS uint32) error {
	return shutdownError(int(C.gusset_shutdown(C.uint32_t(drainMS))))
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
		return &Error{Code: code, Msg: shutdownIncompleteMsg, kind: FFI_KIND_SHUTDOWN_INCOMPLETE}
	case FFI_PANIC:
		return &Error{Code: code, Msg: shutdownPanicMsg}
	default:
		return &Error{Code: code, Msg: fmt.Sprintf("shutdown failed with unexpected code %d", code)}
	}
}

// Handle is an opaque Rust handle returned by HandleOpen.
type Handle struct {
	ptr unsafe.Pointer
}

// Valid reports whether h holds a non-nil Rust handle.
func (h Handle) Valid() bool {
	return h.ptr != nil
}

// HandleOpen opens a new Rust handle.
func HandleOpen(poolSize uint32, pipeWriteFD int) (Handle, error) {
	var cHandle *C.GussetHandle
	var st C.FfiStatus
	code := C.gusset_handle_open(C.uint32_t(poolSize), C.uintptr_t(pipeWriteFD), &cHandle, &st)
	if code != C.FFI_OK {
		return Handle{}, statusToError(&st)
	}
	return Handle{ptr: unsafe.Pointer(cHandle)}, nil
}

// HandleClose closes a Rust handle.
func HandleClose(h Handle) error {
	var st C.FfiStatus
	return checkStatus(C.gusset_handle_close((*C.GussetHandle)(h.ptr), &st), &st)
}

// Ring is an attached completion ring (gusset_handle_ring). Every pointer is
// Rust memory that stays valid until Release, whatever happens to the handle.
type Ring struct {
	owner    unsafe.Pointer
	shared   unsafe.Pointer
	slots    unsafe.Pointer
	Capacity uint64
}

// Completion ring layout (gusset.h).
const (
	RingOffCapacity         = uintptr(C.GUSSET_RING_OFF_CAPACITY)
	RingOffSlotBytes        = uintptr(C.GUSSET_RING_OFF_SLOT_BYTES)
	RingOffWaiting          = uintptr(C.GUSSET_RING_OFF_WAITING)
	RingOffOverflow         = uintptr(C.GUSSET_RING_OFF_OVERFLOW)
	RingSlotBytes           = uintptr(C.GUSSET_RING_SLOT_BYTES)
	RingSlotOffQueueDelayNS = uintptr(C.GUSSET_RING_SLOT_OFF_QUEUE_DELAY_NS)
	RingSlotOffExecNS       = uintptr(C.GUSSET_RING_SLOT_OFF_EXEC_NS)
	RingSlotOffWorkerID     = uintptr(C.GUSSET_RING_SLOT_OFF_WORKER_ID)
	RingSlotOffOutcomeFlags = uintptr(C.GUSSET_RING_SLOT_OFF_OUTCOME_FLAGS)
	RingSlotOffRecord       = uintptr(C.GUSSET_RING_SLOT_OFF_RECORD)
)

// Outcome bits in SlotTelemetry.OutcomeFlags (gusset.h).
const (
	TelemetryOutcomeOK        uint32 = C.GUSSET_TELEMETRY_OUTCOME_OK
	TelemetryOutcomeBuffer    uint32 = C.GUSSET_TELEMETRY_OUTCOME_BUFFER
	TelemetryOutcomeErr       uint32 = C.GUSSET_TELEMETRY_OUTCOME_ERR
	TelemetryOutcomePanic     uint32 = C.GUSSET_TELEMETRY_OUTCOME_PANIC
	TelemetryOutcomeCancelled uint32 = C.GUSSET_TELEMETRY_OUTCOME_CANCELLED
	TelemetryOutcomeDeadline  uint32 = C.GUSSET_TELEMETRY_OUTCOME_DEADLINE
	TelemetryOutcomeInline    uint32 = C.GUSSET_TELEMETRY_OUTCOME_INLINE
)

const inlineHeaderBytes = InlineRecordMax - InlineResultMax

var errCorruptRingZeroTicket = errors.New("gusset: corrupt ring record (ticket 0)")

// errCorruptBareError refuses InlineErrorFlag without InlineRecordFlag: Rust
// announces a stored error by its ticket alone.
var errCorruptBareError = errors.New("gusset: corrupt completion record (error flag on a bare ticket)")

func corruptRecordLengthError(n uint64) error {
	return fmt.Errorf("gusset: corrupt completion record (length %d)", n)
}

// NewTestRing builds a Ring backed by Go slices laid out as gusset.h describes.
// A nil slice gives a nil pointer, which ValidateRing refuses. Intended for
// tests only; Release must not be called on a test ring.
func NewTestRing(shared, slots []uint64, capacity uint64) Ring {
	return Ring{
		owner:    unsafe.Pointer(unsafe.SliceData(shared)),
		shared:   unsafe.Pointer(unsafe.SliceData(shared)),
		slots:    unsafe.Pointer(unsafe.SliceData(slots)),
		Capacity: capacity,
	}
}

// Attached reports whether r refers to an attached completion ring.
func (r *Ring) Attached() bool {
	return r.owner != nil
}

func (r *Ring) slot(head, mask uint64) unsafe.Pointer {
	return unsafe.Add(r.slots, uintptr(head&mask)*RingSlotBytes)
}

// Ready reports whether the slot at head is published.
func (r *Ring) Ready(head, mask uint64) bool {
	return atomic.LoadUint64((*uint64)(r.slot(head, mask))) == head+1
}

// IsInlineCancelTag reports whether word 1 of an inline record is one of the
// three cancel-reason sentinels (16-byte record, zero payload bytes).
func IsInlineCancelTag(n uint64) bool {
	return n == InlineCancelExplicit ||
		n == InlineCancelDeadline ||
		n == InlineCancelShutdown
}

// SlotTelemetry is what a worker writes into a ring slot for a job submitted
// with FlagTelemetry.
type SlotTelemetry struct {
	QueueDelayNS uint64
	ExecNS       uint64
	WorkerID     uint32
	OutcomeFlags uint32
}

// Telemetry reads the telemetry of the published slot at head. Call it between
// Ready and Pop: Pop hands the slot back, and a worker may then rewrite it. It
// is meaningful only for a job submitted with FlagTelemetry.
func (r *Ring) Telemetry(head, mask uint64) SlotTelemetry {
	slot := r.slot(head, mask)
	return SlotTelemetry{
		QueueDelayNS: atomic.LoadUint64((*uint64)(unsafe.Add(slot, RingSlotOffQueueDelayNS))),
		ExecNS:       atomic.LoadUint64((*uint64)(unsafe.Add(slot, RingSlotOffExecNS))),
		WorkerID:     atomic.LoadUint32((*uint32)(unsafe.Add(slot, RingSlotOffWorkerID))),
		OutcomeFlags: atomic.LoadUint32((*uint32)(unsafe.Add(slot, RingSlotOffOutcomeFlags))),
	}
}

// SetTelemetryForTest overwrites the telemetry of slot idx, so a test can tell
// a worker that wrote it from one that did not.
func (r *Ring) SetTelemetryForTest(idx uint64, t SlotTelemetry) {
	slot := unsafe.Add(r.slots, uintptr(idx)*RingSlotBytes)
	atomic.StoreUint64((*uint64)(unsafe.Add(slot, RingSlotOffQueueDelayNS)), t.QueueDelayNS)
	atomic.StoreUint64((*uint64)(unsafe.Add(slot, RingSlotOffExecNS)), t.ExecNS)
	atomic.StoreUint32((*uint32)(unsafe.Add(slot, RingSlotOffWorkerID)), t.WorkerID)
	atomic.StoreUint32((*uint32)(unsafe.Add(slot, RingSlotOffOutcomeFlags)), t.OutcomeFlags)
}

// Record is one decoded completion record, from a ring slot or the pipe. Data
// aliases the reader's buffer and holds the result, or the message when IsErr.
// For an inline cancel sentinel, CancelTag is non-zero and Data is nil.
type Record struct {
	Ticket     uint64
	Data       []byte
	DomainCode uint32
	CancelTag  uint64
	Inline     bool
	IsErr      bool
}

// DecodeRecordHeader reads a record's two header words (word1 is meaningless,
// and may be 0, for a bare ticket) and returns the record without its data, and
// the data's length. It refuses a length over InlineResultMax and an error flag
// on a bare ticket, which Rust never writes. What ticket 0 means is the
// caller's to say: bare, it is a wake token on the pipe of a ring reader.
func DecodeRecordHeader(word0, word1 uint64) (Record, int, error) {
	rec := Record{
		Ticket: word0 &^ (InlineRecordFlag | InlineErrorFlag),
		Inline: word0&InlineRecordFlag != 0,
		IsErr:  word0&InlineErrorFlag != 0,
	}
	if !rec.Inline {
		if rec.IsErr {
			return Record{}, 0, errCorruptBareError
		}
		return rec, 0, nil
	}
	n := word1
	if rec.IsErr {
		rec.DomainCode = uint32(word1 >> 32)
		n = word1 & (1<<32 - 1)
	} else if IsInlineCancelTag(word1) {
		rec.CancelTag = word1
		return rec, 0, nil
	}
	if n > uint64(InlineResultMax) {
		return Record{}, 0, corruptRecordLengthError(n)
	}
	return rec, int(n), nil
}

// Pop takes the published slot at head and hands it back to the producers.
// For an inline record, the payload is copied into dst and returned as a
// subslice of dst, which must hold InlineResultMax bytes.
func (r *Ring) Pop(head, mask uint64, dst []byte) (Record, error) {
	slot := r.slot(head, mask)
	src := unsafe.Add(slot, RingSlotOffRecord)
	word0 := atomic.LoadUint64((*uint64)(src))
	var word1 uint64
	if word0&InlineRecordFlag != 0 {
		word1 = atomic.LoadUint64((*uint64)(unsafe.Add(src, 8)))
	}
	rec, n, err := DecodeRecordHeader(word0, word1)
	if err != nil {
		return Record{}, err
	}
	if rec.Ticket == 0 {
		// Tickets start at 1 and a ring slot never carries a wake token, so a
		// zero id is a corrupt slot, not a completion.
		return Record{}, errCorruptRingZeroTicket
	}
	if rec.Inline && rec.CancelTag == 0 {
		// Ordered after the acquire load of the sequence in Ready.
		copy(dst[:n], unsafe.Slice((*byte)(unsafe.Add(src, inlineHeaderBytes)), n))
		rec.Data = dst[:n]
	}
	atomic.StoreUint64((*uint64)(slot), head+r.Capacity)
	return rec, nil
}

// Overflow returns the ring's overflow counter.
func (r *Ring) Overflow() uint64 {
	return atomic.LoadUint64((*uint64)(unsafe.Add(r.shared, RingOffOverflow)))
}

// Waiting returns the ring's waiting word: bit 0 is the parked flag, bits 1..31
// count wake tokens whose pipe write failed.
func (r *Ring) Waiting() uint32 {
	return atomic.LoadUint32((*uint32)(unsafe.Add(r.shared, RingOffWaiting)))
}

// OrWaiting atomically sets bits in the ring's waiting word and returns the
// previous value. atomic.OrUint32 is an acquire-release RMW on ARM64 (LDSETALW),
// so a reader that marks itself parked cannot read a slot sequence before the
// mark is visible; TestWaitRing_ARM64Lowering checks the emitted instruction.
func (r *Ring) OrWaiting(bits uint32) uint32 {
	return atomic.OrUint32((*uint32)(unsafe.Add(r.shared, RingOffWaiting)), bits)
}

// SwapWaiting atomically replaces the ring's waiting word and returns the
// previous value.
func (r *Ring) SwapWaiting(v uint32) uint32 {
	return atomic.SwapUint32((*uint32)(unsafe.Add(r.shared, RingOffWaiting)), v)
}

// SlotSequence returns the sequence word of slot idx.
func (r *Ring) SlotSequence(idx uint64) uint64 {
	return atomic.LoadUint64((*uint64)(unsafe.Add(r.slots, uintptr(idx)*RingSlotBytes)))
}

var (
	cHandleRing = func(h unsafe.Pointer) (Ring, error) {
		var st C.FfiStatus
		var owner *C.GussetRing
		var shared, slots *C.uint8_t
		var capacity C.uint64_t
		code := C.gusset_handle_ring((*C.GussetHandle)(h), &owner, &shared, &slots, &capacity, &st)
		if code != C.FFI_OK {
			return Ring{}, statusToError(&st)
		}
		return Ring{
			owner:    unsafe.Pointer(owner),
			shared:   unsafe.Pointer(shared),
			slots:    unsafe.Pointer(slots),
			Capacity: uint64(capacity),
		}, nil
	}
	ringRelease = func(owner unsafe.Pointer) {
		C.gusset_ring_release((*C.GussetRing)(owner))
	}
)

// ValidateRing checks r without reading ring memory: non-nil pointers, a
// power-of-two capacity of at least 2, and slot offsets that cannot overflow
// uintptr.
func ValidateRing(r Ring) error {
	if r.owner == nil || r.shared == nil || r.slots == nil {
		return &Error{
			Code: FFI_ERR,
			Msg: fmt.Sprintf(
				"gusset: completion ring ABI mismatch: null ring memory pointer (owner=%t shared=%t slots=%t capacity=%d)",
				r.owner != nil, r.shared != nil, r.slots != nil, r.Capacity,
			),
		}
	}
	if r.Capacity < 2 || r.Capacity&(r.Capacity-1) != 0 {
		return &Error{
			Code: FFI_ERR,
			Msg: fmt.Sprintf(
				"gusset: completion ring ABI mismatch: capacity %d is not a power of two >= 2",
				r.Capacity,
			),
		}
	}
	if r.Capacity > uint64(^uintptr(0)/RingSlotBytes) {
		return &Error{
			Code: FFI_ERR,
			Msg: fmt.Sprintf(
				"gusset: completion ring ABI mismatch: capacity %d overflows slot offset arithmetic",
				r.Capacity,
			),
		}
	}
	return nil
}

// HandleRing attaches a completion ring to the handle and checks the returned
// pointers and capacity before any caller uses them.
func HandleRing(h Handle) (Ring, error) {
	r, err := cHandleRing(h.ptr)
	if err != nil {
		return Ring{}, err
	}
	if err := ValidateRing(r); err != nil {
		r.Release()
		return Ring{}, err
	}
	if err := validateRingHeader(r); err != nil {
		r.Release()
		return Ring{}, err
	}
	return r, nil
}

// validateRingHeader checks the two words Rust wrote at the start of the ring
// header against what this package was compiled for. It reads ring memory, so
// it runs only after ValidateRing, and before any slot is read: a stride the
// two sides disagree on would put every slot after the first in the wrong place.
func validateRingHeader(r Ring) error {
	slotBytes := atomic.LoadUint64((*uint64)(unsafe.Add(r.shared, RingOffSlotBytes)))
	if slotBytes != uint64(RingSlotBytes) {
		return &Error{
			Code: FFI_ERR,
			Msg: fmt.Sprintf(
				"gusset: completion ring ABI mismatch: slot_bytes is %d, expected %d",
				slotBytes, RingSlotBytes,
			),
		}
	}
	sharedCap := atomic.LoadUint64((*uint64)(unsafe.Add(r.shared, RingOffCapacity)))
	if sharedCap != r.Capacity {
		return &Error{
			Code: FFI_ERR,
			Msg: fmt.Sprintf(
				"gusset: completion ring ABI mismatch: header capacity %d does not match returned capacity %d",
				sharedCap, r.Capacity,
			),
		}
	}
	return nil
}

// Release drops the reference HandleRing returned. Nothing may read the ring
// afterwards.
func (r *Ring) Release() {
	if r.owner != nil {
		ringRelease(r.owner)
		r.owner = nil
	}
}

// Submit submits a task.
func Submit(h Handle, header CallHeader, input []byte, bufferID uint64) (uint64, error) {
	var cHeader C.CallHeader
	for i := range 16 {
		cHeader.trace_id[i] = C.uint8_t(header.TraceID[i])
	}
	for i := range 8 {
		cHeader.span_id[i] = C.uint8_t(header.SpanID[i])
	}
	cHeader.timeout_ns = C.uint64_t(header.TimeoutNS)
	cHeader.flags = C.uint32_t(header.Flags)
	cHeader.reserved = C.uint32_t(header.Reserved)

	var inPtr *C.uint8_t
	var inLen C.size_t
	if len(input) > 0 {
		inPtr = (*C.uint8_t)(unsafe.Pointer(&input[0]))
		inLen = C.size_t(len(input))
	}

	var ticket C.uint64_t
	var st C.FfiStatus
	code := C.gusset_submit(
		(*C.GussetHandle)(h.ptr),
		&cHeader,
		inPtr,
		inLen,
		C.uint64_t(bufferID),
		&ticket,
		&st,
	)
	if code != C.FFI_OK {
		return 0, statusToError(&st)
	}
	return uint64(ticket), nil
}

// takeSlice validates the output pointer and length returned by gusset_take
// before constructing a Go slice over Rust memory.
func takeSlice(outPtr unsafe.Pointer, outLen uint64) ([]byte, error) {
	if outLen == 0 {
		return nil, nil
	}
	if outLen > uint64(math.MaxInt) {
		return nil, &Error{
			Code: FFI_ERR,
			Msg:  fmt.Sprintf("take returned length %d exceeding max int", outLen),
		}
	}
	if outPtr == nil {
		return nil, &Error{
			Code: FFI_ERR,
			Msg:  fmt.Sprintf("take returned nil pointer with length %d", outLen),
		}
	}
	return unsafe.Slice((*byte)(outPtr), int(outLen)), nil
}

var cTake = func(h unsafe.Pointer, ticket uint64) (uint64, unsafe.Pointer, uint64, error) {
	var bufID C.uint64_t
	var outPtr *C.uint8_t
	var outLen C.size_t
	var st C.FfiStatus

	code := C.gusset_take(
		(*C.GussetHandle)(h),
		C.uint64_t(ticket),
		&bufID,
		&outPtr,
		&outLen,
		&st,
	)
	if code != C.FFI_OK {
		return 0, nil, 0, statusToError(&st)
	}
	return uint64(bufID), unsafe.Pointer(outPtr), uint64(outLen), nil
}

// Take retrieves a job result.
func Take(h Handle, ticket uint64) (uint64, []byte, error) {
	bufID, outPtr, outLen, err := cTake(h.ptr, ticket)
	if err != nil {
		return 0, nil, err
	}
	slice, err := takeSlice(outPtr, outLen)
	if err != nil {
		// The result is refused, so nothing else will free its buffer (R4).
		if id := bufID &^ TakeOwnedFlag; id != 0 {
			_ = BufFree(h, id)
		}
		return 0, nil, err
	}
	return bufID, slice, nil
}

// TakeCopy retrieves a job result, copying a non-empty JobResult::Ok directly
// into dst when the ticket set FlagTakeCopyOut and len(dst) is large enough.
//
// When len(dst) > 0, the caller must pin &dst[0] via runtime.Pinner for the
// duration of the call so passing &outPtr to C.gusset_take satisfies Go's cgo
// pointer rules (cgocheck=1 and GOEXPERIMENT=cgocheck2).
//
// When err == nil:
//   - bufID != 0: the result lives in a Rust buffer (outBytes aliases Rust
//     memory and must be freed with BufFree(h, bufID &^ TakeOwnedFlag)).
//   - bufID == 0 && len(outBytes) > 0: the result was copied directly into dst
//     (outBytes is dst[:n]) and no Rust buffer was allocated.
//   - bufID == 0 && len(outBytes) == 0: empty result.
func TakeCopy(h Handle, ticket uint64, dst []byte) (uint64, []byte, error) {
	var bufID C.uint64_t
	var outPtr *C.uint8_t
	var outLen C.size_t
	var st C.FfiStatus

	if len(dst) > 0 {
		outPtr = (*C.uint8_t)(unsafe.Pointer(&dst[0]))
		outLen = C.size_t(len(dst))
	}

	code := C.gusset_take(
		(*C.GussetHandle)(h.ptr),
		C.uint64_t(ticket),
		&bufID,
		&outPtr,
		&outLen,
		&st,
	)
	if code != C.FFI_OK {
		return 0, nil, statusToError(&st)
	}

	if bufID == 0 {
		if outLen > 0 {
			if uint64(outLen) > uint64(len(dst)) {
				return 0, nil, &Error{
					Code: FFI_ERR,
					Msg:  fmt.Sprintf("take copy-out length %d exceeds dst capacity %d", uint64(outLen), len(dst)),
				}
			}
			return 0, dst[:int(outLen)], nil
		}
		return 0, nil, nil
	}

	slice, err := takeSlice(unsafe.Pointer(outPtr), uint64(outLen))
	if err != nil {
		// The result is refused, so nothing else will free its buffer (R4).
		if id := uint64(bufID) &^ TakeOwnedFlag; id != 0 {
			_ = BufFree(h, id)
		}
		return 0, nil, err
	}
	return uint64(bufID), slice, nil
}

// Cancel cancels a task by ticket. A nil error does not mean the ticket was
// live: gusset_cancel does not report whether it found one.
func Cancel(h Handle, ticket uint64) error {
	var st C.FfiStatus
	return checkStatus(C.gusset_cancel((*C.GussetHandle)(h.ptr), C.uint64_t(ticket), &st), &st)
}

// CancelAll cancels all tasks on handle. How many it cancelled is not reported.
func CancelAll(h Handle) error {
	var st C.FfiStatus
	return checkStatus(C.gusset_cancel_all((*C.GussetHandle)(h.ptr), &st), &st)
}

// GetAllocStats retrieves the allocator and device memory statistics.
func GetAllocStats() AllocStats {
	var cStats C.AllocStats
	C.gusset_alloc_stats(&cStats)
	return AllocStats{
		LiveBytes:          uint64(cStats.live_bytes),
		PeakBytes:          uint64(cStats.peak_bytes),
		AllocCount:         uint64(cStats.alloc_count),
		DeviceLiveBytes:    uint64(cStats.device_live_bytes),
		UnifiedDeviceBytes: uint64(cStats.unified_device_bytes),
	}
}

var cDrainLogs = func(buf []byte) uint64 {
	var written C.size_t
	C.gusset_drain_logs((*C.uint8_t)(unsafe.Pointer(&buf[0])), C.size_t(len(buf)), &written)
	return uint64(written)
}

// DrainLogs drains logs from the internal buffer.
func DrainLogs(buf []byte) int {
	if len(buf) == 0 {
		return 0
	}
	written := cDrainLogs(buf)
	if written > uint64(len(buf)) {
		return len(buf)
	}
	return int(written)
}

// bufAllocSlice validates the pointer and length of a Rust-allocated buffer
// before constructing a Go slice over it.
func bufAllocSlice(ptr unsafe.Pointer, length int) ([]byte, error) {
	if length <= 0 {
		return nil, &Error{
			Code: FFI_BAD_ARG,
			Msg:  "buffer length must be greater than zero",
		}
	}
	if ptr == nil {
		return nil, &Error{
			Code: FFI_ERR,
			Msg:  "buffer allocation succeeded with nil pointer",
		}
	}
	return unsafe.Slice((*byte)(ptr), length), nil
}

var cBufAlloc = func(h unsafe.Pointer, length int) (uint64, unsafe.Pointer, error) {
	var id C.uint64_t
	var ptr *C.uint8_t
	var st C.FfiStatus

	code := C.gusset_buf_alloc((*C.GussetHandle)(h), C.size_t(length), &id, &ptr, &st)
	if code != C.FFI_OK {
		return 0, nil, statusToError(&st)
	}
	return uint64(id), unsafe.Pointer(ptr), nil
}

// BufAlloc allocates a 64-byte aligned buffer in Rust memory.
func BufAlloc(h Handle, length int) (uint64, []byte, error) {
	if length <= 0 {
		return 0, nil, &Error{
			Code: FFI_BAD_ARG,
			Msg:  "buffer length must be greater than zero",
		}
	}

	id, ptr, err := cBufAlloc(h.ptr, length)
	if err != nil {
		return 0, nil, err
	}
	slice, err := bufAllocSlice(ptr, length)
	if err != nil {
		if id != 0 {
			_ = BufFree(h, id)
		}
		return 0, nil, err
	}
	return id, slice, nil
}

// BufFree frees a Rust-owned buffer by id.
func BufFree(h Handle, id uint64) error {
	var st C.FfiStatus
	return checkStatus(C.gusset_buf_free((*C.GussetHandle)(h.ptr), C.uint64_t(id), &st), &st)
}
