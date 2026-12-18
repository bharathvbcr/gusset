//go:build gusset_cdylib && (linux || darwin)

package ffi

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	FFI_OK       = 0
	FFI_ERR      = 1
	FFI_PANIC    = 2
	FFI_POISONED = 3
	FFI_BAD_ARG  = 4
)

// FlagDiagnosticEngine opts a submission into the built-in diagnostic engine.
// See GUSSET_FLAG_DIAGNOSTIC_ENGINE in gusset.h.
const FlagDiagnosticEngine uint32 = 1

// FlagInlineCompletion asks for small successful results inside the
// completion record. See GUSSET_FLAG_INLINE_COMPLETION in gusset.h.
const FlagInlineCompletion uint32 = 2

// Completion record layout (gusset.h).
const (
	InlineRecordFlag uint64 = 1 << 63
	InlineResultMax         = 48
	InlineRecordMax         = 64
)

// TakeOwnedFlag marks a Take buffer id as the result's own buffer, which the
// caller frees once consumed.
const TakeOwnedFlag uint64 = 1 << 63

// Completion ring layout (gusset.h).
const (
	RingOffCapacity   = uintptr(0)
	RingOffSlotBytes  = uintptr(8)
	RingOffWaiting    = uintptr(64)
	RingOffOverflow   = uintptr(128)
	RingSlotBytes     = uintptr(128)
	RingSlotOffRecord = uintptr(8)
)

// C ABI mirror structs matching internal/ffi/gusset.h.
// Verified against Rust at startup by gusset.init() via gusset_abi_layout
// and gusset_abi_fields (I6/R12).

type cCallHeader struct {
	trace_id   [16]byte
	span_id    [8]byte
	timeout_ns uint64
	flags      uint32
	reserved   uint32
}

type ffiStatus struct {
	code     int32
	msg      *byte
	msg_len  uintptr
	file     *byte
	file_len uintptr
	line     uint32
}

type cAbiLayout struct {
	version uint32
	sizes   [AbiTypeCount]uint32
	aligns  [AbiTypeCount]uint32
}

type cAllocStats struct {
	live_bytes  uintptr
	peak_bytes  uintptr
	alloc_count uintptr
}

// callScratch holds per-call C out-parameters and the SyscallN argument array
// in a sync.Pool so dynamic calls do not allocate on the heap despite lacking
// #cgo noescape.
type callScratch struct {
	header cCallHeader
	st     ffiStatus
	ticket uint64
	bufID  uint64
	outPtr *byte
	outLen uintptr
	args   [7]uintptr
}

var scratchPool = sync.Pool{
	New: func() any {
		return new(callScratch)
	},
}

// dynLib holds the dlopen handle and the 17 resolved C ABI symbol addresses
// from internal/ffi/exports.txt.
type dynLib struct {
	path        string
	handle      uintptr
	abiLayout   uintptr
	abiFields   uintptr
	initFn      uintptr
	shutdown    uintptr
	handleOpen  uintptr
	handleClose uintptr
	submit      uintptr
	take        uintptr
	cancel      uintptr
	cancelAll   uintptr
	statusFree  uintptr
	allocStats  uintptr
	drainLogs   uintptr
	bufAlloc    uintptr
	bufFree     uintptr
	handleRing  uintptr
	ringRelease uintptr
}

var lib *dynLib

func defaultLibName() string {
	if runtime.GOOS == "darwin" {
		return "libgusset.dylib"
	}
	return "libgusset.so"
}

// resolveLibPath returns GUSSET_LIB_PATH if set, or the platform default
// shared library name resolved via the dynamic loader's standard search paths.
func resolveLibPath() string {
	if p := os.Getenv("GUSSET_LIB_PATH"); p != "" {
		return p
	}
	return defaultLibName()
}

// loadLibrary opens path via dlopen and resolves all 17 C ABI symbols via dlsym.
// It fails closed with a clear error if the shared library or any symbol is missing.
func loadLibrary(path string) (*dynLib, error) {
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf(
			"gusset (gusset_cdylib): failed to load shared library %q (set GUSSET_LIB_PATH or add it to the loader search path): %w",
			path, err,
		)
	}

	d := &dynLib{path: path, handle: handle}
	syms := []struct {
		name string
		dst  *uintptr
	}{
		{"gusset_abi_layout", &d.abiLayout},
		{"gusset_abi_fields", &d.abiFields},
		{"gusset_init", &d.initFn},
		{"gusset_shutdown", &d.shutdown},
		{"gusset_handle_open", &d.handleOpen},
		{"gusset_handle_close", &d.handleClose},
		{"gusset_submit", &d.submit},
		{"gusset_take", &d.take},
		{"gusset_cancel", &d.cancel},
		{"gusset_cancel_all", &d.cancelAll},
		{"gusset_status_free", &d.statusFree},
		{"gusset_alloc_stats", &d.allocStats},
		{"gusset_drain_logs", &d.drainLogs},
		{"gusset_buf_alloc", &d.bufAlloc},
		{"gusset_buf_free", &d.bufFree},
		{"gusset_handle_ring", &d.handleRing},
		{"gusset_ring_release", &d.ringRelease},
	}

	for _, s := range syms {
		addr, err := purego.Dlsym(handle, s.name)
		if err != nil || addr == 0 {
			_ = purego.Dlclose(handle)
			return nil, fmt.Errorf(
				"gusset (gusset_cdylib): shared library %q is missing required C ABI symbol %q: %w",
				path, s.name, err,
			)
		}
		*s.dst = addr
	}

	return d, nil
}

func init() {
	loaded, err := loadLibrary(resolveLibPath())
	if err != nil {
		panic(err.Error())
	}
	lib = loaded
}

func rawInit() int {
	r1, _, _ := purego.SyscallN(lib.initFn)
	return int(int32(r1))
}

func statusFree(st *ffiStatus) {
	if st == nil {
		return
	}
	s := scratchPool.Get().(*callScratch)
	s.args[0] = uintptr(unsafe.Pointer(st))
	purego.SyscallN(lib.statusFree, s.args[:1]...)
	runtime.KeepAlive(st)
	runtime.KeepAlive(s)
	scratchPool.Put(s)
}

func checkStatus(code int32, st *ffiStatus) error {
	if int(code) != FFI_OK {
		return statusToError(st)
	}
	return nil
}

func statusToError(st *ffiStatus) error {
	if st == nil || int(st.code) == FFI_OK {
		if st != nil {
			statusFree(st)
		}
		return &Error{
			Code: FFI_ERR,
			Msg:  "export returned an error code but its status reports FFI_OK",
		}
	}

	code := int(st.code)
	var msg string
	if st.msg != nil && st.msg_len > 0 {
		msgLen := st.msg_len
		if msgLen > 65536 {
			msgLen = 65536
		}
		msg = string(unsafe.Slice(st.msg, int(msgLen)))
	}

	var file string
	if st.file != nil && st.file_len > 0 {
		fileLen := st.file_len
		if fileLen > 4096 {
			fileLen = 4096
		}
		file = string(unsafe.Slice(st.file, int(fileLen)))
	}
	line := int(st.line)

	statusFree(st)

	return &Error{
		Code: code,
		Msg:  msg,
		File: file,
		Line: line,
	}
}

// LocalLayout reports the sizes and alignments of the four Go ABI mirror
// structs used by the cdylib transport, in the same order as AbiLayout.
func LocalLayout() ([AbiTypeCount]uint32, [AbiTypeCount]uint32) {
	var (
		header cCallHeader
		status ffiStatus
		layout cAbiLayout
		stats  cAllocStats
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

// LocalFieldLayout is the offset and size of every named field on the Go ABI
// mirror structs used by the cdylib transport.
func LocalFieldLayout() (offsets, sizes [AbiFieldCount]uint32) {
	var (
		header cCallHeader
		status ffiStatus
		layout cAbiLayout
		stats  cAllocStats
	)
	offsets = [AbiFieldCount]uint32{
		uint32(unsafe.Offsetof(header.trace_id)),
		uint32(unsafe.Offsetof(header.span_id)),
		uint32(unsafe.Offsetof(header.timeout_ns)),
		uint32(unsafe.Offsetof(header.flags)),
		uint32(unsafe.Offsetof(header.reserved)),
		uint32(unsafe.Offsetof(status.code)),
		uint32(unsafe.Offsetof(status.msg)),
		uint32(unsafe.Offsetof(status.msg_len)),
		uint32(unsafe.Offsetof(status.file)),
		uint32(unsafe.Offsetof(status.file_len)),
		uint32(unsafe.Offsetof(status.line)),
		uint32(unsafe.Offsetof(layout.version)),
		uint32(unsafe.Offsetof(layout.sizes)),
		uint32(unsafe.Offsetof(layout.aligns)),
		uint32(unsafe.Offsetof(stats.live_bytes)),
		uint32(unsafe.Offsetof(stats.peak_bytes)),
		uint32(unsafe.Offsetof(stats.alloc_count)),
	}
	sizes = [AbiFieldCount]uint32{
		uint32(unsafe.Sizeof(header.trace_id)),
		uint32(unsafe.Sizeof(header.span_id)),
		uint32(unsafe.Sizeof(header.timeout_ns)),
		uint32(unsafe.Sizeof(header.flags)),
		uint32(unsafe.Sizeof(header.reserved)),
		uint32(unsafe.Sizeof(status.code)),
		uint32(unsafe.Sizeof(status.msg)),
		uint32(unsafe.Sizeof(status.msg_len)),
		uint32(unsafe.Sizeof(status.file)),
		uint32(unsafe.Sizeof(status.file_len)),
		uint32(unsafe.Sizeof(status.line)),
		uint32(unsafe.Sizeof(layout.version)),
		uint32(unsafe.Sizeof(layout.sizes)),
		uint32(unsafe.Sizeof(layout.aligns)),
		uint32(unsafe.Sizeof(stats.live_bytes)),
		uint32(unsafe.Sizeof(stats.peak_bytes)),
		uint32(unsafe.Sizeof(stats.alloc_count)),
	}
	return offsets, sizes
}

// RustFieldLayout queries gusset_abi_fields from the loaded shared library.
func RustFieldLayout() (offsets, sizes [AbiFieldCount]uint32, n uint32) {
	r1, _, _ := purego.SyscallN(lib.abiFields, 0, 0, 0)
	reported := uint32(r1)
	if reported != AbiFieldCount {
		return offsets, sizes, reported
	}
	purego.SyscallN(
		lib.abiFields,
		uintptr(unsafe.Pointer(&offsets[0])),
		uintptr(unsafe.Pointer(&sizes[0])),
		uintptr(AbiFieldCount),
	)
	runtime.KeepAlive(&offsets)
	runtime.KeepAlive(&sizes)
	return offsets, sizes, reported
}

// GetAbiLayout retrieves the runtime ABI layout from Rust.
func GetAbiLayout() AbiLayout {
	var cLayout cAbiLayout
	purego.SyscallN(lib.abiLayout, uintptr(unsafe.Pointer(&cLayout)))
	runtime.KeepAlive(&cLayout)
	return AbiLayout{
		Version: cLayout.version,
		Sizes:   cLayout.sizes,
		Aligns:  cLayout.aligns,
	}
}

// Shutdown shuts down the Gusset runtime.
func Shutdown(drainMS uint32) error {
	r1, _, _ := purego.SyscallN(lib.shutdown, uintptr(drainMS))
	return shutdownError(int(int32(r1)))
}

// HandleOpen opens a new Rust handle.
func HandleOpen(poolSize uint32, pipeWriteFD int) (unsafe.Pointer, error) {
	var cHandle unsafe.Pointer
	var st ffiStatus
	r1, _, _ := purego.SyscallN(
		lib.handleOpen,
		uintptr(poolSize),
		uintptr(int32(pipeWriteFD)),
		uintptr(unsafe.Pointer(&cHandle)),
		uintptr(unsafe.Pointer(&st)),
	)
	runtime.KeepAlive(&cHandle)
	runtime.KeepAlive(&st)
	if int(int32(r1)) != FFI_OK {
		return nil, statusToError(&st)
	}
	return cHandle, nil
}

// HandleClose closes a Rust handle.
func HandleClose(h unsafe.Pointer) error {
	s := scratchPool.Get().(*callScratch)
	s.st = ffiStatus{}
	s.args[0] = uintptr(h)
	s.args[1] = uintptr(unsafe.Pointer(&s.st))
	r1, _, _ := purego.SyscallN(lib.handleClose, s.args[:2]...)
	runtime.KeepAlive(s)
	err := checkStatus(int32(r1), &s.st)
	s.st = ffiStatus{}
	scratchPool.Put(s)
	return err
}

// HandleRing attaches a completion ring to the handle.
func HandleRing(h unsafe.Pointer) (Ring, error) {
	var st ffiStatus
	var owner, shared, slots unsafe.Pointer
	var capacity uint64
	r1, _, _ := purego.SyscallN(
		lib.handleRing,
		uintptr(h),
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&shared)),
		uintptr(unsafe.Pointer(&slots)),
		uintptr(unsafe.Pointer(&capacity)),
		uintptr(unsafe.Pointer(&st)),
	)
	runtime.KeepAlive(&owner)
	runtime.KeepAlive(&shared)
	runtime.KeepAlive(&slots)
	runtime.KeepAlive(&capacity)
	runtime.KeepAlive(&st)
	if int(int32(r1)) != FFI_OK {
		return Ring{}, statusToError(&st)
	}
	return Ring{
		Owner:    owner,
		Shared:   shared,
		Slots:    slots,
		Capacity: capacity,
	}, nil
}

// RingRelease drops the reference HandleRing returned.
func RingRelease(owner unsafe.Pointer) {
	purego.SyscallN(lib.ringRelease, uintptr(owner))
}

// Submit submits a task.
func Submit(h unsafe.Pointer, header CallHeader, input []byte, bufferID uint64) (uint64, error) {
	s := scratchPool.Get().(*callScratch)
	s.header = cCallHeader{
		trace_id:   header.TraceID,
		span_id:    header.SpanID,
		timeout_ns: header.TimeoutNS,
		flags:      header.Flags,
		reserved:   header.Reserved,
	}
	s.ticket = 0
	s.st = ffiStatus{}

	var inPtr uintptr
	var inLen uintptr
	if len(input) > 0 {
		inPtr = uintptr(unsafe.Pointer(&input[0]))
		inLen = uintptr(len(input))
	}

	s.args[0] = uintptr(h)
	s.args[1] = uintptr(unsafe.Pointer(&s.header))
	s.args[2] = inPtr
	s.args[3] = inLen
	s.args[4] = uintptr(bufferID)
	s.args[5] = uintptr(unsafe.Pointer(&s.ticket))
	s.args[6] = uintptr(unsafe.Pointer(&s.st))

	r1, _, _ := purego.SyscallN(lib.submit, s.args[:7]...)
	runtime.KeepAlive(input)
	runtime.KeepAlive(s)

	if int(int32(r1)) != FFI_OK {
		err := statusToError(&s.st)
		s.st = ffiStatus{}
		scratchPool.Put(s)
		return 0, err
	}
	ticket := s.ticket
	scratchPool.Put(s)
	return ticket, nil
}

// Take retrieves a job result.
func Take(h unsafe.Pointer, ticket uint64) (uint64, []byte, error) {
	s := scratchPool.Get().(*callScratch)
	s.bufID = 0
	s.outPtr = nil
	s.outLen = 0
	s.st = ffiStatus{}

	s.args[0] = uintptr(h)
	s.args[1] = uintptr(ticket)
	s.args[2] = uintptr(unsafe.Pointer(&s.bufID))
	s.args[3] = uintptr(unsafe.Pointer(&s.outPtr))
	s.args[4] = uintptr(unsafe.Pointer(&s.outLen))
	s.args[5] = uintptr(unsafe.Pointer(&s.st))

	r1, _, _ := purego.SyscallN(lib.take, s.args[:6]...)
	runtime.KeepAlive(s)

	if int(int32(r1)) != FFI_OK {
		err := statusToError(&s.st)
		s.st = ffiStatus{}
		scratchPool.Put(s)
		return 0, nil, err
	}

	bufID := s.bufID
	outPtr := s.outPtr
	outLen := s.outLen
	s.outPtr = nil
	scratchPool.Put(s)

	var slice []byte
	if outLen > 0 && outPtr != nil {
		slice = unsafe.Slice(outPtr, int(outLen))
	}

	return bufID, slice, nil
}

// Cancel cancels a task by ticket.
func Cancel(h unsafe.Pointer, ticket uint64) error {
	s := scratchPool.Get().(*callScratch)
	s.st = ffiStatus{}
	s.args[0] = uintptr(h)
	s.args[1] = uintptr(ticket)
	s.args[2] = uintptr(unsafe.Pointer(&s.st))
	r1, _, _ := purego.SyscallN(lib.cancel, s.args[:3]...)
	runtime.KeepAlive(s)
	err := checkStatus(int32(r1), &s.st)
	s.st = ffiStatus{}
	scratchPool.Put(s)
	return err
}

// CancelAll cancels all tasks on handle.
func CancelAll(h unsafe.Pointer) error {
	s := scratchPool.Get().(*callScratch)
	s.st = ffiStatus{}
	s.args[0] = uintptr(h)
	s.args[1] = uintptr(unsafe.Pointer(&s.st))
	r1, _, _ := purego.SyscallN(lib.cancelAll, s.args[:2]...)
	runtime.KeepAlive(s)
	err := checkStatus(int32(r1), &s.st)
	s.st = ffiStatus{}
	scratchPool.Put(s)
	return err
}

// GetAllocStats retrieves allocator statistics.
func GetAllocStats() AllocStats {
	var cStats cAllocStats
	purego.SyscallN(lib.allocStats, uintptr(unsafe.Pointer(&cStats)))
	runtime.KeepAlive(&cStats)
	return AllocStats{
		LiveBytes:  uint64(cStats.live_bytes),
		PeakBytes:  uint64(cStats.peak_bytes),
		AllocCount: uint64(cStats.alloc_count),
	}
}

// DrainLogs drains logs from the internal buffer.
func DrainLogs(buf []byte) int {
	if len(buf) == 0 {
		return 0
	}
	var written uintptr
	purego.SyscallN(
		lib.drainLogs,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&written)),
	)
	runtime.KeepAlive(buf)
	runtime.KeepAlive(&written)
	return int(written)
}

// BufAlloc allocates a 64-byte aligned buffer in Rust memory.
func BufAlloc(h unsafe.Pointer, len int) (uint64, []byte, error) {
	s := scratchPool.Get().(*callScratch)
	s.bufID = 0
	s.outPtr = nil
	s.st = ffiStatus{}

	s.args[0] = uintptr(h)
	s.args[1] = uintptr(len)
	s.args[2] = uintptr(unsafe.Pointer(&s.bufID))
	s.args[3] = uintptr(unsafe.Pointer(&s.outPtr))
	s.args[4] = uintptr(unsafe.Pointer(&s.st))

	r1, _, _ := purego.SyscallN(lib.bufAlloc, s.args[:5]...)
	runtime.KeepAlive(s)

	if int(int32(r1)) != FFI_OK {
		err := statusToError(&s.st)
		s.st = ffiStatus{}
		scratchPool.Put(s)
		return 0, nil, err
	}

	id := s.bufID
	ptr := s.outPtr
	s.outPtr = nil
	scratchPool.Put(s)

	slice := unsafe.Slice(ptr, len)
	return id, slice, nil
}

// BufFree frees a Rust-owned buffer by id.
func BufFree(h unsafe.Pointer, id uint64) error {
	s := scratchPool.Get().(*callScratch)
	s.st = ffiStatus{}
	s.args[0] = uintptr(h)
	s.args[1] = uintptr(id)
	s.args[2] = uintptr(unsafe.Pointer(&s.st))
	r1, _, _ := purego.SyscallN(lib.bufFree, s.args[:3]...)
	runtime.KeepAlive(s)
	err := checkStatus(int32(r1), &s.st)
	s.st = ffiStatus{}
	scratchPool.Put(s)
	return err
}
