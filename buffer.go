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
	// mu covers freed, data, and token together. Free writes them; Bytes reads
	// freed and data. An atomic on freed alone still races the slice header:
	// Bytes can load freed==false and then read data while Free nils it.
	mu      sync.Mutex
	id      uint64
	token   unsafe.Pointer
	state   *handleState
	data    []byte
	freed   atomic.Bool
	cleanup runtime.Cleanup
	// owner keeps the Handle reachable for as long as this Buffer is. No cycle:
	// the Handle's cleanup argument is its state, not the Handle.
	owner *Handle
	// budgeted is the bytes this buffer holds against WithBufferBudget,
	// returned exactly once by Free or the cleanup backstop.
	budgeted int64
}

// ErrBufferBudget is returned by NewBuffer when the handle's live
// caller-allocated buffers would exceed WithBufferBudget.
var ErrBufferBudget = errors.New("gusset: handle buffer budget exhausted; Free buffers before allocating more")

type bufferCleanupInfo struct {
	state *handleState
	id    uint64
	token unsafe.Pointer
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
// Each Rust-owned Buffer retains its own Arc<RawBuffer> token while holding
// cgoMu, so the backing Rust memory stays valid past Handle.Close until
// Buffer.Free or the GC cleanup backstop releases it.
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
	id, token, slice, err := ffi.BufAllocRetain(s.ptr, n)
	s.cgoMu.RUnlock()

	if err != nil {
		s.releaseBudget(charge)
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return nil, err
	}

	return newBufferCharged(s, id, token, slice, charge), nil
}

func newBufferFromRaw(s *handleState, id uint64, token unsafe.Pointer, slice []byte) *Buffer {
	return newBufferCharged(s, id, token, slice, 0)
}

func newBufferCharged(s *handleState, id uint64, token unsafe.Pointer, slice []byte, charge int64) *Buffer {
	buf := &Buffer{
		id:       id,
		token:    token,
		state:    s,
		data:     slice,
		budgeted: charge,
	}

	if id > 0 {
		// AddCleanup backstop if caller forgets to explicitly Free.
		buf.cleanup = runtime.AddCleanup(buf, func(info bufferCleanupInfo) {
			releaseForgottenBuffer(info)
		}, bufferCleanupInfo{state: s, id: id, token: token, budgeted: charge})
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
//
// Releases the handle's registry entry if the handle is still open (without
// blocking on Close), always drops the buffer's independent Rust ownership
// token so Rust memory is reclaimed even after Handle.Close, and returns any
// WithBufferBudget charge.
func releaseForgottenBuffer(info bufferCleanupInfo) {
	slog.Warn("gusset: Buffer was garbage collected without explicit Free()")
	if info.state != nil {
		_ = info.state.bufFreeAndRelease(info.id, info.token)
		info.state.releaseBudget(info.budgeted)
	} else if info.token != nil {
		ffi.BufRelease(info.token)
	}
}

func (s *handleState) bufFreeAndRelease(id uint64, token unsafe.Pointer) error {
	if id == 0 {
		if token != nil {
			ffi.BufRelease(token)
		}
		return nil
	}
	// Never blocks. Cleanups in one queued block run one after another, and a
	// close in progress holds cgoMu exclusively across a worker join; parking
	// here stalled every cleanup queued behind this one. If the handle is
	// closing or closed, HandleClose drops the handle's registry reference and
	// BufRelease drops the buffer's own token without touching the handle.
	if !s.enterCgo() {
		if token != nil {
			ffi.BufRelease(token)
		}
		return nil
	}
	defer s.cgoMu.RUnlock()
	return ffi.BufFreeRelease(s.ptr, id, token)
}

func (s *handleState) bufFree(id uint64) error {
	if id == 0 {
		return nil
	}
	if !s.enterCgo() {
		return nil // HandleClose drops the handle's registry reference; BufRelease drops the buffer's token
	}
	defer s.cgoMu.RUnlock()
	return ffi.BufFree(s.ptr, id)
}

// Bytes returns the slice view of the buffer memory.
//
// Returns nil once the buffer has been freed, so the API can never hand out a
// window onto released Rust memory. Backing memory is owned independently of
// the parent Handle and stays valid across Handle.Close until Free is called
// (or the Buffer is garbage collected). A slice obtained from an earlier call
// is not retracted by Free: the Go garbage collector does not trace Rust
// memory, and holding the slice does not keep the Buffer alive. Callers must
// not use a previously obtained slice after Free, and should keep the *Buffer
// reachable (runtime.KeepAlive) for as long as they use its bytes.
//
// Do not write to a Buffer while a job submitted with it as input is still
// running: from Submit until that ticket's Wait/WaitBuffer returns (for an
// abandoned ticket, until Close). The engine reads the same memory as a Rust
// &[u8], and a concurrent write is a data race on both sides of the boundary —
// an engine that validates its input and then re-reads it can act on bytes it
// never validated. Reading is always fine.
func (b *Buffer) Bytes() []byte {
	if b == nil || b.state == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed.Load() {
		return nil
	}
	return b.data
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
// Safe to call after Handle.Close: releases the buffer's independent Rust
// allocation, updates allocator accounting, and returns any WithBufferBudget
// charge. Double Free is a no-op.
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
	token := b.token
	b.token = nil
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
	b.mu.Unlock()

	var err error
	if state != nil {
		err = state.bufFreeAndRelease(id, token)
		state.releaseBudget(charge)
	} else if token != nil {
		ffi.BufRelease(token)
	}
	return err
}
