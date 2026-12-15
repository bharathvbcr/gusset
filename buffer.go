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

// StagingBuffer wraps a 64-byte aligned buffer (R16) with exclusive Go write
// access. A StagingBuffer cannot be submitted to Rust directly: fill its bytes
// through [StagingBuffer.Write], then call [StagingBuffer.Seal] to obtain an
// immutable [*SealedBuffer] for [Handle.CallBuffer] or [Handle.Submit].
//
// Call [StagingBuffer.Free] if you discard the buffer without sealing it;
// [runtime.AddCleanup] acts as a leak backstop for Rust-owned memory (ID > 0).
type StagingBuffer struct {
	// mu guards data, sealed, freed, borrows, cleanup, and budgeted.
	// Lock ordering: always acquire handleState.cgoMu (via enterCgo) before mu.
	mu       sync.Mutex
	id       uint64
	state    *handleState
	data     []byte
	sealed   bool
	freed    atomic.Bool
	borrows  int
	cleanup  runtime.Cleanup
	owner    *Handle
	budgeted int64
}

// SealedBuffer wraps an immutable 64-byte aligned buffer (R16): Rust-owned
// memory (ID is non-zero), or, for a [Handle.WaitBuffer] or [Handle.CallBuffer]
// result of 4 KiB or less that the engine returned as bytes, Go memory (ID is 0).
//
// A SealedBuffer may be read concurrently through [SealedBuffer.Read] and
// submitted to Rust via [Handle.CallBuffer] or [Handle.Submit]. To reclaim the
// allocation for further Go writes, call [SealedBuffer.Unseal] once all
// in-flight Rust jobs and active Read callbacks using it have completed.
//
// Call [SealedBuffer.Free] when done; [runtime.AddCleanup] acts as a leak
// backstop for Rust-owned memory (ID > 0).
type SealedBuffer struct {
	// mu guards data, unsealed, freed, borrows, cleanup, and budgeted.
	// Lock ordering: always acquire handleState.cgoMu (via enterCgo) before mu.
	mu       sync.Mutex
	id       uint64
	state    *handleState
	data     []byte
	unsealed atomic.Bool
	freed    atomic.Bool
	borrows  int
	cleanup  runtime.Cleanup
	// owner keeps the Handle reachable for as long as this buffer is. The
	// Handle's AddCleanup closes it when it becomes unreachable, and closing
	// frees every Rust buffer of that handle. No cycle: the Handle's cleanup
	// argument is its state, not the Handle.
	owner *Handle
	// budgeted is the bytes this buffer holds against WithBufferBudget,
	// returned exactly once by Free or the cleanup backstop.
	budgeted int64
}

// ErrBufferBudget is returned by [Handle.NewStagingBuffer] when the handle's
// live caller-allocated buffers would exceed [WithBufferBudget].
var ErrBufferBudget = errors.New("gusset: handle buffer budget exhausted; Free buffers before allocating more")

type bufferCleanupInfo struct {
	state *handleState
	id    uint64
	// budgeted is the bytes this buffer holds against WithBufferBudget.
	budgeted int64
}

// NewStagingBuffer allocates a 64-byte aligned writable buffer in Rust-owned
// memory (R16). Suitable for inputs larger than 4 KiB to avoid double copying
// across FFI. Fill it with [StagingBuffer.Write] and call [StagingBuffer.Seal]
// before passing it to [Handle.CallBuffer] or [Handle.Submit].
//
// A length of zero or less, or over [MaxBufferBytes], is refused with an error
// matching [ErrBadArg].
func (h *Handle) NewStagingBuffer(n int) (*StagingBuffer, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	buf, err := h.state.allocStagingBuffer(n)
	if buf != nil {
		buf.owner = h
	}
	runtime.KeepAlive(h)
	return buf, err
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

// allocStagingBuffer allocates a caller-owned Rust buffer, counted against
// WithBufferBudget. A result buffer (WaitBuffer) never comes through here: it
// is a take buffer wrapped in place or Go memory, and refusing one over budget
// would lose work that already completed.
func (s *handleState) allocStagingBuffer(n int) (*StagingBuffer, error) {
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

	return newStagingBufferCharged(s, id, slice, charge), nil
}

func newStagingBufferCharged(s *handleState, id uint64, slice []byte, charge int64) *StagingBuffer {
	buf := &StagingBuffer{
		id:       id,
		state:    s,
		data:     slice,
		budgeted: charge,
	}

	if id > 0 {
		buf.cleanup = runtime.AddCleanup(buf, func(info bufferCleanupInfo) {
			releaseForgottenBuffer(info)
		}, bufferCleanupInfo{state: s, id: id, budgeted: charge})
	}

	return buf
}

func newSealedBufferFromRaw(s *handleState, id uint64, slice []byte) *SealedBuffer {
	return newSealedBufferCharged(s, id, slice, 0)
}

func newSealedBufferCharged(s *handleState, id uint64, slice []byte, charge int64) *SealedBuffer {
	buf := &SealedBuffer{
		id:       id,
		state:    s,
		data:     slice,
		budgeted: charge,
	}

	if id > 0 {
		buf.cleanup = runtime.AddCleanup(buf, func(info bufferCleanupInfo) {
			releaseForgottenBuffer(info)
		}, bufferCleanupInfo{state: s, id: id, budgeted: charge})
	}

	return buf
}

// heapBufferAlign is the alignment of every buffer, Rust-owned or Go-owned (R16).
const heapBufferAlign = 64

// newHeapBuffer copies an inline result into 64-byte aligned Go memory.
//
// Id 0: nothing to free in Rust, and submit sends its bytes inline. A result
// reaches here only within the 4 KiB inline limit, which is also all Submit
// accepts back from an id-0 SealedBuffer.
func newHeapBuffer(s *handleState, data []byte) *SealedBuffer {
	backing := make([]byte, len(data)+heapBufferAlign-1)
	off := 0
	if rem := int(uintptr(unsafe.Pointer(unsafe.SliceData(backing))) % heapBufferAlign); rem != 0 {
		off = heapBufferAlign - rem
	}
	view := backing[off : off+len(data) : off+len(data)]
	copy(view, data)
	return &SealedBuffer{state: s, data: view}
}

// adoptHeapBuffer is newHeapBuffer without the copy when data can serve as the
// SealedBuffer's own backing: an id-0 SealedBuffer over data itself when its
// first byte is already 64-byte aligned, and newHeapBuffer's copy otherwise.
func adoptHeapBuffer(s *handleState, data []byte) *SealedBuffer {
	n := len(data)
	if n > 0 && uintptr(unsafe.Pointer(unsafe.SliceData(data)))%heapBufferAlign == 0 {
		return &SealedBuffer{state: s, data: data[:n:n]}
	}
	return newHeapBuffer(s, data)
}

// releaseForgottenBuffer frees a buffer whose Go owner became unreachable
// without an explicit Free. If Rust jobs still reference the buffer ID, freeing
// is deferred until the final job completes in deliver() (or Handle.Close).
func releaseForgottenBuffer(info bufferCleanupInfo) {
	if info.id != 0 {
		info.state.mu.Lock()
		if info.state.bufInFlight[info.id] > 0 {
			info.state.deferredFree[info.id] = info.budgeted
			info.state.mu.Unlock()
			return
		}
		info.state.mu.Unlock()
	}
	_ = info.state.bufFreeCleanup(info.id)
	info.state.releaseBudget(info.budgeted)
}

// releaseInFlightLocked decrements bufInFlight[id] under s.mu. If the count
// reaches zero and GC cleanup previously deferred freeing this buffer, it
// returns (id, budgetCharge) for the caller to free outside s.mu.
func (s *handleState) releaseInFlightLocked(id uint64) (uint64, int64) {
	if id == 0 {
		return 0, 0
	}
	n := s.bufInFlight[id] - 1
	if n > 0 {
		s.bufInFlight[id] = n
		return 0, 0
	}
	delete(s.bufInFlight, id)
	if charge, ok := s.deferredFree[id]; ok {
		delete(s.deferredFree, id)
		return id, charge
	}
	return 0, 0
}

func (s *handleState) finishDeferredFree(id uint64, charge int64) {
	if id == 0 {
		return
	}
	_ = s.bufFreeCleanup(id)
	s.releaseBudget(charge)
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

// Write grants exclusive scoped write access to the buffer's backing memory
// for the duration of fn. The slice passed to fn must not be retained after fn
// returns.
//
// Write keeps the StagingBuffer reachable via [runtime.KeepAlive] and guards
// Rust-owned memory against concurrent [Handle.Close] for the duration of fn.
// Concurrent Write, [StagingBuffer.Seal], or [StagingBuffer.Free] calls while
// fn is active fail with [ErrBufferBorrowed]. Calling Write after
// [StagingBuffer.Seal] returns [ErrBufferSealed].
func (b *StagingBuffer) Write(fn func([]byte) error) error {
	if b == nil {
		return ErrNilBuffer
	}
	if fn == nil {
		return &Error{Code: ErrBadArg.Code, Msg: "write callback is nil"}
	}
	if b.state == nil {
		return errors.New("gusset: buffer is not initialized")
	}
	if b.id != 0 {
		if !b.state.enterCgo() {
			b.mu.Lock()
			sealed := b.sealed
			freed := b.freed.Load()
			b.mu.Unlock()
			if sealed {
				return ErrBufferSealed
			}
			if freed {
				return ErrBufferFreed
			}
			return ErrClosed
		}
		defer b.state.cgoMu.RUnlock()
	}

	b.mu.Lock()
	if b.sealed {
		b.mu.Unlock()
		return ErrBufferSealed
	}
	if b.freed.Load() {
		b.mu.Unlock()
		return ErrBufferFreed
	}
	if b.state.closed.Load() {
		b.mu.Unlock()
		return ErrClosed
	}
	if b.borrows > 0 {
		b.mu.Unlock()
		return ErrBufferBorrowed
	}
	b.borrows = 1
	data := b.data
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.borrows--
		b.mu.Unlock()
		runtime.KeepAlive(b)
	}()
	return fn(data)
}

// Seal transfers ownership of the underlying buffer, budget charge, and
// [runtime.AddCleanup] backstop to a new immutable [*SealedBuffer] and
// invalidates this StagingBuffer.
//
// Returns [ErrBufferBorrowed] if a [StagingBuffer.Write] callback is active,
// [ErrBufferSealed] if already sealed, [ErrBufferFreed] if already freed, or
// [ErrClosed] if the handle is closed.
func (b *StagingBuffer) Seal() (*SealedBuffer, error) {
	if b == nil {
		return nil, ErrNilBuffer
	}
	b.mu.Lock()
	if b.sealed {
		b.mu.Unlock()
		return nil, ErrBufferSealed
	}
	if b.freed.Load() {
		b.mu.Unlock()
		return nil, ErrBufferFreed
	}
	if b.state == nil {
		b.mu.Unlock()
		return nil, errors.New("gusset: buffer is not initialized")
	}
	if b.state.closed.Load() {
		b.mu.Unlock()
		return nil, ErrClosed
	}
	if b.borrows > 0 {
		b.mu.Unlock()
		return nil, ErrBufferBorrowed
	}

	id := b.id
	state := b.state
	data := b.data
	owner := b.owner
	charge := b.budgeted
	if id > 0 {
		b.cleanup.Stop()
	}
	b.sealed = true
	b.data = nil
	b.budgeted = 0
	b.mu.Unlock()

	sealed := newSealedBufferCharged(state, id, data, charge)
	sealed.owner = owner
	runtime.KeepAlive(b)
	return sealed, nil
}

// ID returns the Rust buffer id, or 0 if the StagingBuffer is nil,
// uninitialized, sealed, freed, or backed by Go memory.
func (b *StagingBuffer) ID() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil || b.sealed || b.freed.Load() {
		return 0
	}
	return b.id
}

// Free explicitly releases the Rust-owned buffer memory (R4).
// Calling Free on a nil, already-freed, or already-sealed StagingBuffer is a
// safe no-op. Returns [ErrBufferBorrowed] if a [StagingBuffer.Write] callback
// is currently active. If the parent handle is already closed, safely returns
// nil without use-after-free.
func (b *StagingBuffer) Free() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.borrows > 0 {
		b.mu.Unlock()
		return ErrBufferBorrowed
	}
	if b.sealed || b.freed.Swap(true) {
		b.mu.Unlock()
		return nil
	}
	if b.id > 0 {
		b.cleanup.Stop()
	}
	id := b.id
	state := b.state
	charge := b.budgeted
	b.data = nil
	b.budgeted = 0
	b.mu.Unlock()

	var err error
	if state != nil {
		err = state.bufFree(id)
		state.releaseBudget(charge)
	}
	return err
}

// Read grants scoped read-only access to the buffer's backing memory for the
// duration of fn. Multiple goroutines may call Read concurrently on the same
// SealedBuffer. The slice passed to fn must not be retained after fn returns
// or mutated.
//
// Read keeps the SealedBuffer reachable via [runtime.KeepAlive] and guards
// Rust-owned memory against concurrent [Handle.Close] for the duration of fn.
// Concurrent [SealedBuffer.Free] or [SealedBuffer.Unseal] calls while fn is
// active fail with [ErrBufferBorrowed].
func (b *SealedBuffer) Read(fn func([]byte) error) error {
	if b == nil {
		return ErrNilBuffer
	}
	if fn == nil {
		return &Error{Code: ErrBadArg.Code, Msg: "read callback is nil"}
	}
	if b.state == nil {
		return errors.New("gusset: buffer is not initialized")
	}
	if b.id != 0 {
		if !b.state.enterCgo() {
			b.mu.Lock()
			unsealed := b.unsealed.Load()
			freed := b.freed.Load()
			b.mu.Unlock()
			if unsealed {
				return ErrBufferUnsealed
			}
			if freed {
				return ErrBufferFreed
			}
			return ErrClosed
		}
		defer b.state.cgoMu.RUnlock()
	}

	b.mu.Lock()
	if b.unsealed.Load() {
		b.mu.Unlock()
		return ErrBufferUnsealed
	}
	if b.freed.Load() {
		b.mu.Unlock()
		return ErrBufferFreed
	}
	if b.state.closed.Load() {
		b.mu.Unlock()
		return ErrClosed
	}
	b.borrows++
	data := b.data
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.borrows--
		b.mu.Unlock()
		runtime.KeepAlive(b)
	}()
	return fn(data)
}

// Unseal transfers ownership of the underlying buffer back to a writable
// [*StagingBuffer] and invalidates this SealedBuffer.
//
// Returns [ErrBufferInFlight] if any active or abandoned Rust job still
// references this buffer, or [ErrBufferBorrowed] if any [SealedBuffer.Read]
// callback is currently active. On refusal, this SealedBuffer remains intact.
func (b *SealedBuffer) Unseal() (*StagingBuffer, error) {
	if b == nil {
		return nil, ErrNilBuffer
	}
	b.mu.Lock()
	if b.unsealed.Load() {
		b.mu.Unlock()
		return nil, ErrBufferUnsealed
	}
	if b.freed.Load() {
		b.mu.Unlock()
		return nil, ErrBufferFreed
	}
	if b.state == nil {
		b.mu.Unlock()
		return nil, errors.New("gusset: buffer is not initialized")
	}
	if b.state.closed.Load() {
		b.mu.Unlock()
		return nil, ErrClosed
	}
	if b.borrows > 0 {
		b.mu.Unlock()
		return nil, ErrBufferBorrowed
	}

	state := b.state
	id := b.id
	state.mu.Lock()
	if id != 0 && state.bufInFlight[id] > 0 {
		state.mu.Unlock()
		b.mu.Unlock()
		return nil, ErrBufferInFlight
	}
	data := b.data
	owner := b.owner
	charge := b.budgeted
	b.unsealed.Store(true)
	b.data = nil
	b.budgeted = 0
	state.mu.Unlock()

	if id > 0 {
		b.cleanup.Stop()
	}
	b.mu.Unlock()

	staging := newStagingBufferCharged(state, id, data, charge)
	staging.owner = owner
	runtime.KeepAlive(b)
	return staging, nil
}

// ID returns the Rust buffer id, or 0 for a buffer that owns no Rust memory
// (an empty result, a small Go-memory result from [Handle.WaitBuffer] or
// [Handle.CallBuffer], or a nil, uninitialized, unsealed, or freed buffer). A
// 0-id SealedBuffer passed to [Handle.Submit] or [Handle.CallBuffer] sends its
// bytes inline.
func (b *SealedBuffer) ID() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil || b.unsealed.Load() || b.freed.Load() {
		return 0
	}
	return b.id
}

// Free explicitly releases the Rust-owned buffer memory (R4).
// Calling Free on a nil, already-freed, or already-unsealed SealedBuffer is a
// safe no-op. Returns [ErrBufferBorrowed] if any [SealedBuffer.Read] callback
// is active, or [ErrBufferInFlight] if any active or abandoned Rust job still
// references this buffer. If the parent handle is already closed, safely
// returns nil without use-after-free.
func (b *SealedBuffer) Free() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.borrows > 0 {
		b.mu.Unlock()
		return ErrBufferBorrowed
	}
	state := b.state
	id := b.id
	if state != nil {
		state.mu.Lock()
		if id != 0 && state.bufInFlight[id] > 0 {
			state.mu.Unlock()
			b.mu.Unlock()
			return ErrBufferInFlight
		}
		if b.unsealed.Load() || b.freed.Swap(true) {
			state.mu.Unlock()
			b.mu.Unlock()
			return nil
		}
		charge := b.budgeted
		b.data = nil
		b.budgeted = 0
		state.mu.Unlock()

		if id > 0 {
			b.cleanup.Stop()
		}
		b.mu.Unlock()

		// bufFree takes cgoMu. Do not hold b.mu across that: Read acquires cgoMu
		// and then b.mu, and the opposite order deadlocks.
		err := state.bufFree(id)
		state.releaseBudget(charge)
		return err
	}
	if b.unsealed.Load() || b.freed.Swap(true) {
		b.mu.Unlock()
		return nil
	}
	b.data = nil
	b.budgeted = 0
	b.mu.Unlock()
	return nil
}
