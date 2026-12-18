// Package shm provides POSIX shared-memory segments (memfd_create on Linux,
// unlinked shm_open on macOS), SCM_RIGHTS descriptor passing over AF_UNIX
// sockets, and the internal bridge connecting package gusset.Buffer to
// shared-memory backings without growing gusset's exported API surface.
package shm

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

// Segment is a single POSIX shared-memory mapping shared between host and
// worker. Its mapped slice is page-aligned (and therefore 64-byte aligned,
// satisfying R16).
//
// Memory safety on crash: syscall.Munmap runs at most once, and only after
// both hostReleased and workerDone are true. Callers guard slice reads with
// Buffer.mu so a host slice never reads unmapped memory.
type Segment struct {
	mu           sync.Mutex
	data         []byte
	size         int
	hostReleased bool
	workerDone   bool
	unmapped     bool
}

// Data returns the full mapped slice of the segment (length == Cap()).
// The caller must ensure the segment has not been unmapped.
func (s *Segment) Data() []byte {
	return s.data
}

// Cap returns the mapped capacity of the segment in bytes.
func (s *Segment) Cap() int {
	return s.size
}

// ReleaseHost marks the host side done with this segment. If the worker side
// is already done, the mapping is unmapped immediately.
func (s *Segment) ReleaseHost() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.hostReleased = true
	err := s.maybeUnmapLocked()
	s.mu.Unlock()
	return err
}

// MarkWorkerDone marks the worker side done with this segment (either via
// explicit unmap ack or worker process exit). If the host side has already
// released it, the mapping is unmapped immediately.
func (s *Segment) MarkWorkerDone() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.workerDone = true
	err := s.maybeUnmapLocked()
	s.mu.Unlock()
	return err
}

// UnmapImmediate unmaps the segment immediately without waiting for a peer.
// Used by the worker process on its own mappings during shutdown or unmap.
func (s *Segment) UnmapImmediate() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.hostReleased = true
	s.workerDone = true
	err := s.maybeUnmapLocked()
	s.mu.Unlock()
	return err
}

// IsUnmapped reports whether the segment has been unmapped.
func (s *Segment) IsUnmapped() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unmapped
}

func (s *Segment) maybeUnmapLocked() error {
	if s.unmapped || !s.hostReleased || !s.workerDone {
		return nil
	}
	s.unmapped = true
	d := s.data
	s.data = nil
	if len(d) == 0 {
		return nil
	}
	return syscall.Munmap(d)
}

// PageAlign rounds n up to a multiple of the OS page size (at least one page).
func PageAlign(n int) int {
	ps := os.Getpagesize()
	if ps < 4096 {
		ps = 4096
	}
	if n <= 0 {
		return ps
	}
	rem := n % ps
	if rem == 0 {
		return n
	}
	return n + (ps - rem)
}

// Create allocates a new POSIX shared-memory segment of at least size bytes
// (rounded up to a page boundary), maps it into the current process, and
// returns the open file descriptor (for passing via SCM_RIGHTS) along with the
// mapped Segment. The caller MUST close fd after sending it.
func Create(size int) (int, *Segment, error) {
	if size <= 0 {
		return -1, nil, errors.New("shm: size must be positive")
	}
	aligned := PageAlign(size)
	fd, err := createShmFD()
	if err != nil {
		return -1, nil, err
	}
	if err := ftruncateRetry(fd, int64(aligned)); err != nil {
		_ = syscall.Close(fd)
		return -1, nil, fmt.Errorf("shm: ftruncate(%d): %w", aligned, err)
	}
	data, err := syscall.Mmap(fd, 0, aligned, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		_ = syscall.Close(fd)
		return -1, nil, fmt.Errorf("shm: mmap(%d): %w", aligned, err)
	}
	return fd, &Segment{data: data, size: aligned}, nil
}

// Attach maps an existing shared-memory file descriptor of size bytes into the
// current process and closes fd unconditionally.
func Attach(fd int, size int) (*Segment, error) {
	defer func() { _ = syscall.Close(fd) }()
	if size <= 0 {
		return nil, errors.New("shm: attach size must be positive")
	}
	data, err := syscall.Mmap(fd, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("shm: attach mmap(%d): %w", size, err)
	}
	return &Segment{data: data, size: size}, nil
}

func ftruncateRetry(fd int, size int64) error {
	for {
		err := syscall.Ftruncate(fd, size)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Bridge hooks registered by package gusset in init() so internal/isolate can
// construct and inspect shared-memory *gusset.Buffer values without adding any
// exported symbols to package gusset.
var (
	bridgeMu         sync.RWMutex
	newShmBufferFn   func(seg *Segment, viewLen int, owner any, isClosed func() bool, onFree func(uint64), onFreeArg uint64) any
	newHeapBufferFn  func(data []byte, isClosed func() bool) any
	extractBufferFn  func(buf any) (seg *Segment, dataLen int, owner any, freed bool, isShm bool)
	forceCloseBufFn  func(buf any)
	handleInFlightFn func(h any) (int, bool)
)

// RegisterBufferBridge is called by package gusset's init() to wire Buffer
// construction and inspection.
func RegisterBufferBridge(
	newShm func(seg *Segment, viewLen int, owner any, isClosed func() bool, onFree func(uint64), onFreeArg uint64) any,
	newHeap func(data []byte, isClosed func() bool) any,
	extract func(buf any) (seg *Segment, dataLen int, owner any, freed bool, isShm bool),
	forceClose func(buf any),
) {
	bridgeMu.Lock()
	newShmBufferFn = newShm
	newHeapBufferFn = newHeap
	extractBufferFn = extract
	forceCloseBufFn = forceClose
	bridgeMu.Unlock()
}

// RegisterHandleBridge is called by package gusset's init() to expose
// in-flight permit count for worker heartbeat liveness checks.
func RegisterHandleBridge(inFlight func(h any) (int, bool)) {
	bridgeMu.Lock()
	handleInFlightFn = inFlight
	bridgeMu.Unlock()
}

// NewShmBuffer constructs a *gusset.Buffer backed by seg[:viewLen:viewLen].
func NewShmBuffer(seg *Segment, viewLen int, owner any, isClosed func() bool, onFree func(uint64), onFreeArg uint64) any {
	bridgeMu.RLock()
	fn := newShmBufferFn
	bridgeMu.RUnlock()
	if fn == nil {
		panic("shm: gusset buffer bridge not registered")
	}
	return fn(seg, viewLen, owner, isClosed, onFree, onFreeArg)
}

// NewHeapBuffer constructs a 64-byte aligned Go-heap *gusset.Buffer for small
// inline results returned by WaitBuffer/CallBuffer.
func NewHeapBuffer(data []byte, isClosed func() bool) any {
	bridgeMu.RLock()
	fn := newHeapBufferFn
	bridgeMu.RUnlock()
	if fn == nil {
		panic("shm: gusset buffer bridge not registered")
	}
	return fn(data, isClosed)
}

// ExtractBuffer inspects a *gusset.Buffer and returns its SHM backing details.
func ExtractBuffer(buf any) (seg *Segment, dataLen int, owner any, freed bool, isShm bool) {
	bridgeMu.RLock()
	fn := extractBufferFn
	bridgeMu.RUnlock()
	if fn == nil {
		return nil, 0, nil, false, false
	}
	return fn(buf)
}

// ForceCloseBuffer marks a live SHM *gusset.Buffer freed under its Buffer.mu
// and clears its slice view so subsequent Bytes() calls return nil before
// unmapping.
func ForceCloseBuffer(buf any) {
	bridgeMu.RLock()
	fn := forceCloseBufFn
	bridgeMu.RUnlock()
	if fn != nil {
		fn(buf)
	}
}

// HandleInFlight returns the number of permits currently held inside a
// *gusset.Handle (including stranded cancelled jobs).
func HandleInFlight(h any) (int, bool) {
	bridgeMu.RLock()
	fn := handleInFlightFn
	bridgeMu.RUnlock()
	if fn == nil {
		return 0, false
	}
	return fn(h)
}
