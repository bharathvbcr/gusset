package gusset

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// MaxBufferBytes is the largest single Rust-owned buffer this process will
// allocate (1 GiB). Matching MAX_BUFFER_BYTES in pool::sys. Larger payloads
// belong in Phase 4 isolation, not in-process posix_memalign.
const MaxBufferBytes = 1 << 30

// Buffer wraps a 64-byte aligned buffer (R16): Rust-owned memory (ID is
// non-zero), or, for a WaitBuffer or CallBuffer result of 4 KiB or less that
// the engine returned as bytes, Go memory (ID is 0).
type Buffer struct {
	// mu covers freed and data together. Free writes both; Bytes reads both.
	// An atomic on freed alone still races the slice header: Bytes can load
	// freed==false and then read data while Free nils it.
	mu    sync.Mutex
	id    uint64
	state *handleState
	data  []byte
	freed atomic.Bool
	// inFlight guards the brief window between entering ffi.Submit and
	// publishing the ticket in handleState.inFlightIDs. Placed after freed so
	// it fits in the existing alignment padding without growing Buffer.
	inFlight atomic.Int32
	cleanup  runtime.Cleanup
	// owner keeps the Handle reachable for as long as this Buffer is. The
	// Handle's AddCleanup closes it when it becomes unreachable, and closing
	// frees every Rust buffer of that handle — so a caller who kept only the
	// Buffer (exactly what the Bytes doc tells them to do) had its memory
	// released underneath a live slice. No cycle: the Handle's cleanup argument
	// is its state, not the Handle.
	owner *Handle
	// budgeted is the bytes this buffer holds against WithBufferBudget,
	// returned exactly once by Free or the cleanup backstop.
	budgeted int64
	// pins counts active BufferLease borrows on this buffer (guarded by mu).
	pins int64
	// deferredFree records that Free() was called while pins > 0, handing
	// Rust deallocation and budget release to the final lease Release().
	deferredFree bool
}

type bufferLeaseState struct {
	mu      sync.Mutex
	buf     *Buffer
	data    []byte
	cleanup runtime.Cleanup
}

// BufferLease holds an active pin on a [Buffer], preventing [Buffer.Free] and
// [Handle.Close] from releasing the underlying Rust memory until [BufferLease.Release]
// is called.
//
// Callers must always call Release when finished (typically via defer): a leaked
// lease delays [Handle.Close] teardown until released or garbage collected.
type BufferLease struct {
	state *bufferLeaseState
}

// Bytes returns the pinned slice view of the buffer memory, or nil if the lease
// is zero-valued or has already been released.
func (l BufferLease) Bytes() []byte {
	if l.state == nil {
		return nil
	}
	l.state.mu.Lock()
	data := l.state.data
	l.state.mu.Unlock()
	return data
}

// Release ends the lease and decrements the buffer and handle pin counts.
// Release is idempotent and safe to call concurrently. If [Buffer.Free] was
// called while this lease was active and it was the final lease, Release frees
// the Rust buffer and returns its budget.
func (l BufferLease) Release() {
	if l.state == nil {
		return
	}
	l.state.mu.Lock()
	buf := l.state.buf
	if buf == nil {
		l.state.mu.Unlock()
		return
	}
	l.state.buf = nil
	l.state.data = nil
	cleanup := l.state.cleanup
	l.state.mu.Unlock()

	cleanup.Stop()
	buf.unpin()
	runtime.KeepAlive(buf)
}

// ErrBufferBudget is returned by NewBuffer when the handle's live
// caller-allocated buffers would exceed WithBufferBudget.
var ErrBufferBudget = errors.New("gusset: handle buffer budget exhausted; Free buffers before allocating more")

// ErrBufferInFlight is returned by Buffer.Write when a job submitted with this
// buffer as input is still in flight.
var ErrBufferInFlight = errors.New("gusset: buffer has an in-flight job")

type bufferCleanupInfo struct {
	state *handleState
	id    uint64
	// budgeted is the bytes this buffer holds against WithBufferBudget.
	budgeted int64
}

// NewBuffer allocates a 64-byte aligned buffer in Rust-owned memory (R16).
// Suitable for inputs larger than 4 KiB to avoid double copying across FFI.
//
// A length of zero or less, or over [MaxBufferBytes], is refused with an error
// matching [ErrBadArg].
func (h *Handle) NewBuffer(n int) (*Buffer, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	buf, err := h.state.newBuffer(n)
	if buf != nil {
		buf.owner = h
	}
	runtime.KeepAlive(h)
	return buf, err
}

func (s *handleState) newBuffer(n int) (*Buffer, error) {
	return s.allocBuffer(n)
}

// reserveBudget claims n bytes of the handle's buffer budget, if one is set.
func (s *handleState) reserveBudget(n int64) bool {
	if s.bufBudget <= 0 {
		return true
	}
	for {
		cur := s.bufBytes.Load()
		if cur+n > s.bufBudget {
			return false
		}
		if s.bufBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (s *handleState) releaseBudget(n int64) {
	if n > 0 {
		s.bufBytes.Add(-n)
	}
}

// allocBuffer allocates a caller-owned Rust buffer, counted against
// WithBufferBudget. A result buffer (WaitBuffer) never comes through here: it
// is a take buffer wrapped in place or Go memory, and refusing one over budget
// would lose work that already completed.
//
// Nothing writes into the buffer while this holds cgoMu. Close frees every Rust
// buffer of the handle under cgoMu held exclusively, so a write made after
// this returns could land after Close and hit freed allocator memory (I1).
// The caller fills it through Bytes, which refuses once the handle is closed.
func (s *handleState) allocBuffer(n int) (*Buffer, error) {
	if n <= 0 {
		return nil, &Error{Code: ErrBadArg.Code, Msg: "buffer size must be greater than zero"}
	}
	if n > MaxBufferBytes {
		return nil, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", MaxBufferBytes)}
	}
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		return nil, errHandlePoisoned
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudget(int64(n)) {
			return nil, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		return nil, errHandlePoisoned
	}
	id, slice, err := ffi.BufAlloc(s.ptr, n)
	s.cgoMu.RUnlock()

	if err != nil {
		s.releaseBudget(charge)
		if errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return nil, err
	}

	return newBufferCharged(s, id, slice, charge), nil
}

func newBufferFromRaw(s *handleState, id uint64, slice []byte) *Buffer {
	return newBufferCharged(s, id, slice, 0)
}

func newBufferCharged(s *handleState, id uint64, slice []byte, charge int64) *Buffer {
	buf := &Buffer{
		id:       id,
		state:    s,
		data:     slice,
		budgeted: charge,
	}

	if id > 0 {
		// AddCleanup backstop if caller forgets to explicitly Free.
		buf.cleanup = runtime.AddCleanup(buf, func(info bufferCleanupInfo) {
			releaseForgottenBuffer(info)
		}, bufferCleanupInfo{state: s, id: id, budgeted: charge})
	}

	return buf
}

// heapBufferAlign is the alignment of every Buffer, Rust-owned or Go-owned (R16).
const heapBufferAlign = 64

// newHeapBuffer copies an inline result into 64-byte aligned Go memory.
//
// Id 0: nothing to free in Rust, and submit sends its bytes inline. A result
// reaches here only within the 4 KiB inline limit, which is also all Submit
// accepts back from an id-0 Buffer.
func newHeapBuffer(s *handleState, data []byte) *Buffer {
	backing := make([]byte, len(data)+heapBufferAlign-1)
	off := 0
	if rem := int(uintptr(unsafe.Pointer(unsafe.SliceData(backing))) % heapBufferAlign); rem != 0 {
		off = heapBufferAlign - rem
	}
	view := backing[off : off+len(data) : off+len(data)]
	copy(view, data)
	return &Buffer{state: s, data: view}
}

// adoptHeapBuffer is newHeapBuffer without the copy when data can serve as the
// Buffer's own backing: an id-0 Buffer over data itself when its first byte is
// already 64-byte aligned, and newHeapBuffer's copy otherwise.
//
// The caller hands data over: after this returns, nothing else may read or
// write it. waitBuffer is the one caller, and it holds that for the reasons
// given at its call. The alignment is tested on every call, at run time.
// Whether Go's allocator tends to place a result of a given size on a 64-byte
// boundary (the size classes that are multiples of 64 do, since their spans are
// page aligned) is an observed property that decides only whether the fast path
// is taken, never whether the Buffer is correct: an unaligned slice is copied.
//
// The view is data[:n:n]. Bytes returns it as is, so a caller's append
// reallocates rather than writing past the result.
func adoptHeapBuffer(s *handleState, data []byte) *Buffer {
	n := len(data)
	if n > 0 && uintptr(unsafe.Pointer(unsafe.SliceData(data)))%heapBufferAlign == 0 {
		return &Buffer{state: s, data: data[:n:n]}
	}
	return newHeapBuffer(s, data)
}

// releaseForgottenBuffer frees a buffer whose Go owner became unreachable
// without an explicit Free.
func releaseForgottenBuffer(info bufferCleanupInfo) {
	_ = info.state.bufFreeCleanup(info.id)
	info.state.releaseBudget(info.budgeted)
}

func (s *handleState) bufFreeCleanup(id uint64) error {
	if id == 0 {
		return nil
	}
	// Never blocks. Cleanups in one queued block run one after another, and a
	// close in progress holds cgoMu exclusively across an unbounded worker
	// join; parking here stalled every cleanup queued behind this one. Close
	// frees every buffer of the handle anyway, so there is nothing to do.
	if !s.enterCgo() {
		return nil
	}
	defer s.cgoMu.RUnlock()
	slog.Warn("gusset: Buffer was garbage collected without explicit Free()")
	return ffi.BufFree(s.ptr, id)
}

func (s *handleState) bufFree(id uint64) error {
	if id == 0 {
		return nil
	}
	if !s.enterCgo() {
		return nil // close frees every buffer of the handle
	}
	defer s.cgoMu.RUnlock()
	return ffi.BufFree(s.ptr, id)
}

// Bytes returns the slice view of the Rust-owned buffer memory.
//
// Returns nil once the buffer has been freed or its handle closed, so the API can
// never hand out a window onto released Rust memory. A slice obtained from an
// earlier call is not retracted by this check: the Go garbage collector does not
// trace Rust memory, and holding the slice does not keep the Buffer alive. Callers
// must not use a previously obtained slice after Free or Handle.Close, and should
// keep the *Buffer reachable (runtime.KeepAlive) for as long as they use its bytes.
//
// When a Buffer may be accessed concurrently with [Buffer.Free] or [Handle.Close],
// prefer [Buffer.Pin] (with defer lease.Release()), [Buffer.CopyFrom], or
// [Buffer.CopyTo], which defer Rust deallocation until active access completes.
//
// Do not write to a Buffer while a job submitted with it as input is still
// running: from Submit until that ticket's Wait/WaitBuffer returns (for an
// abandoned ticket, until Close). The engine reads the same memory as a Rust
// &[u8], and a concurrent write is a data race on both sides of the boundary —
// an engine that validates its input and then re-reads it can act on bytes it
// never validated. Reading is always fine.
//
// Deprecated: Use [Buffer.Read] and [Buffer.Write], which hold cgoMu.RLock and
// the buffer lock across the callback and keep the *Buffer alive so Handle.Close
// cannot free Rust memory mid-access.
func (b *Buffer) Bytes() []byte {
	if b == nil || b.state == nil {
		return nil
	}
	// Close frees every buffer of this handle while it holds cgoMu. Observing
	// the slice under the same lock means Bytes either returns before that
	// free begins, or it sees the handle closed and returns nil.
	if b.id == 0 {
		// Go memory (an empty or heap-carried result): nothing Close frees.
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.freed.Load() || b.state.closed.Load() {
			return nil
		}
		return b.data
	}
	if !b.state.enterCgo() {
		return nil
	}
	defer b.state.cgoMu.RUnlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed.Load() || b.state.closed.Load() {
		return nil
	}
	return b.data
}

// Pin acquires a [BufferLease] that pins the buffer's backing memory against
// concurrent [Buffer.Free] and [Handle.Close].
//
// While a lease is active, [Buffer.Free] marks the buffer freed and defers
// Rust deallocation until the final lease releases, and [Handle.Close] waits
// for all active leases on the handle to release before destroying Rust memory.
// Callers must always call lease.Release() when done; a leaked lease delays
// [Handle.Close] teardown until released or garbage collected.
func (b *Buffer) Pin() (BufferLease, error) {
	if b == nil {
		return BufferLease{}, ErrNilBuffer
	}
	if b.state == nil {
		return BufferLease{}, errors.New("gusset: buffer is not initialized")
	}
	if !b.state.enterCgo() {
		return BufferLease{}, ErrClosed
	}
	defer b.state.cgoMu.RUnlock()

	b.mu.Lock()
	if b.freed.Load() || b.state.closed.Load() {
		b.mu.Unlock()
		return BufferLease{}, errBufferClosed
	}
	b.pins++
	b.state.addPin()
	data := b.data
	b.mu.Unlock()

	st := &bufferLeaseState{
		buf:  b,
		data: data,
	}
	st.cleanup = runtime.AddCleanup(st, func(buf *Buffer) {
		slog.Warn("gusset: BufferLease was garbage collected without explicit Release()")
		buf.unpin()
	}, b)
	return BufferLease{state: st}, nil
}

func (b *Buffer) unpin() {
	b.mu.Lock()
	b.pins--
	shouldFree := b.pins == 0 && b.deferredFree
	var id uint64
	var state *handleState
	var charge int64
	if shouldFree {
		b.deferredFree = false
		id = b.id
		state = b.state
		charge = b.budgeted
	}
	pinState := b.state
	b.mu.Unlock()

	// Run deferred Rust free and budget release before decrementing the handle
	// pin count so Handle.Close cannot observe activePins == 0 before this
	// buffer's deferred cleanup finishes (and if Close is already waiting,
	// enterCgo returns false immediately without blocking).
	if shouldFree && state != nil {
		_ = state.bufFree(id)
		state.releaseBudget(charge)
	}
	if pinState != nil {
		pinState.releasePin()
	}
	runtime.KeepAlive(b)
	runtime.KeepAlive(b.owner)
}

// CopyFrom copies bytes from src into the buffer while holding a pin lease,
// returning the number of bytes copied.
//
// Do not call CopyFrom while a job submitted with this Buffer as input is still
// running.
func (b *Buffer) CopyFrom(src []byte) (int, error) {
	lease, err := b.Pin()
	if err != nil {
		return 0, err
	}
	defer lease.Release()
	return copy(lease.Bytes(), src), nil
}

// CopyTo copies bytes from the buffer into dst while holding a pin lease,
// returning the number of bytes copied.
func (b *Buffer) CopyTo(dst []byte) (int, error) {
	lease, err := b.Pin()
	if err != nil {
		return 0, err
	}
	defer lease.Release()
	return copy(dst, lease.Bytes()), nil
}

// Read invokes fn with a read-only view of the buffer's bytes while holding
// cgoMu.RLock (for Rust-backed buffers) and the buffer lock, keeping b alive
// for the duration of fn so Handle.Close cannot free the backing memory
// mid-read. Concurrent Read calls are allowed while a job submitted with this
// buffer is in flight because Rust workers only read input buffers as &[u8].
//
// Callbacks must not retain the slice after returning and must not call
// b.Free(), Handle.Close(), or nested b.Read/b.Write on the same buffer, as
// b.mu and cgoMu.RLock are held for the callback duration and doing so will
// deadlock.
func (b *Buffer) Read(fn func([]byte) error) error {
	if b == nil {
		return ErrNilBuffer
	}
	if b.state == nil {
		return errors.New("gusset: buffer is not initialized")
	}
	if fn == nil {
		return &Error{Code: ErrBadArg.Code, Msg: "buffer callback is nil"}
	}
	if b.id != 0 {
		if !b.state.enterCgo() {
			return ErrClosed
		}
		defer b.state.cgoMu.RUnlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.closed.Load() {
		return ErrClosed
	}
	if b.freed.Load() {
		return errors.New("gusset: buffer is freed")
	}
	defer runtime.KeepAlive(b)
	return fn(b.data)
}

// Write invokes fn with a mutable view of the buffer's bytes while holding
// cgoMu.RLock (for Rust-backed buffers) and the buffer lock, keeping b alive
// for the duration of fn so Handle.Close cannot free the backing memory
// mid-write. Returns [ErrBufferInFlight] if any job submitted with this buffer
// as input is still in flight.
//
// Callbacks must not retain the slice after returning and must not call
// b.Free(), Handle.Close(), or nested b.Read/b.Write on the same buffer, as
// b.mu and cgoMu.RLock are held for the callback duration and doing so will
// deadlock.
func (b *Buffer) Write(fn func([]byte) error) error {
	if b == nil {
		return ErrNilBuffer
	}
	if b.state == nil {
		return errors.New("gusset: buffer is not initialized")
	}
	if fn == nil {
		return &Error{Code: ErrBadArg.Code, Msg: "buffer callback is nil"}
	}
	if b.id != 0 {
		if !b.state.enterCgo() {
			return ErrClosed
		}
		defer b.state.cgoMu.RUnlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.closed.Load() {
		return ErrClosed
	}
	if b.freed.Load() {
		return errors.New("gusset: buffer is freed")
	}
	if b.inFlight.Load() > 0 || (b.id != 0 && b.state.isBufInFlight(b.id)) {
		return ErrBufferInFlight
	}
	defer runtime.KeepAlive(b)
	return fn(b.data)
}

// ID returns the Rust buffer id, or 0 for a buffer that owns no Rust memory: an
// empty result, or a small result carried in Go memory (see WaitBuffer). A
// 0-id Buffer passed to Submit or CallBuffer sends its bytes inline.
func (b *Buffer) ID() uint64 {
	if b == nil || b.state == nil || b.freed.Load() {
		return 0
	}
	return b.id
}

// Free explicitly releases the Rust-owned buffer memory (R4).
// If one or more [BufferLease] pins are active, Free marks the buffer freed,
// returns nil immediately, and defers Rust deallocation and budget release to
// the final [BufferLease.Release].
// If the parent handle is already closed, safely returns nil without use-after-free.
func (b *Buffer) Free() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.freed.Swap(true) {
		b.mu.Unlock()
		return nil
	}
	if b.id > 0 {
		b.cleanup.Stop()
	}
	id := b.id
	state := b.state
	charge := b.budgeted
	// Drop our own view before releasing the lock, so a Bytes that acquires it
	// next sees freed and never copies this header out.
	// An id-0 buffer's data is Go memory and is never written after
	// construction, so Submit can read it after an atomic freed check without
	// a lock (see submitInput). Only a Rust view is withdrawn here.
	if b.id != 0 {
		b.data = nil
	}
	if b.pins > 0 {
		b.deferredFree = true
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()

	// bufFree takes cgoMu. Do not hold b.mu across that: Bytes acquires cgoMu
	// and then b.mu, and the opposite order deadlocks.
	var err error
	if state != nil {
		err = state.bufFree(id)
		state.releaseBudget(charge)
	}
	return err
}
