package ipc

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/bharathvbcr/gusset"
)

// EnvShmDir names the environment variable Start sets for the worker: the
// host-owned directory where POSIX shared-memory segment files are placed.
// Host owns directory creation and teardown so a crashed worker never leaks
// orphaned shared-memory files.
const EnvShmDir = "GUSSET_IPC_SHM_DIR"

// ShmDir returns the host-owned shared-memory directory passed to the worker.
func ShmDir() string {
	return os.Getenv(EnvShmDir)
}

// Buffer is a shared-memory payload buffer backed by an mmap'd POSIX file
// segment (page-aligned, so always 64-byte aligned like gusset.Buffer), or
// Go heap memory for small results (ID == 0).
//
// Ownership rules:
//   - The host owns the backing file lifecycle and buffer budget.
//   - Bytes() returns nil once Freed or closed, preventing use-after-unmap.
//   - Free() unmaps the segment, removes any backing file, and returns budget.
//   - A runtime.AddCleanup backstop unmaps and unlinks forgotten buffers.
type Buffer struct {
	mu       sync.Mutex
	id       uint64
	pool     *shmPool
	file     string // relative filename inside pool.dir (empty when unlinked or heap)
	data     []byte
	mapped   bool // true when data is syscall.Mmap-backed
	freed    atomic.Bool
	budgeted int64
	cleanup  runtime.Cleanup
}

type bufferCleanupInfo struct {
	pool     *shmPool
	id       uint64
	file     string
	data     []byte
	mapped   bool
	budgeted int64
}

// Bytes returns the slice view of the buffer's memory, or nil if freed.
func (b *Buffer) Bytes() []byte {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed.Load() {
		return nil
	}
	return b.data
}

// ID returns the buffer's shared-memory id, or 0 for a heap-backed buffer.
func (b *Buffer) ID() uint64 {
	if b == nil || b.freed.Load() {
		return 0
	}
	return b.id
}

// Free unmaps the shared-memory segment, removes its backing file (if still
// present), and returns its byte charge to the host buffer budget. Idempotent.
func (b *Buffer) Free() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.freed.Swap(true) {
		b.mu.Unlock()
		return nil
	}
	if b.mapped {
		b.cleanup.Stop()
	}
	data := b.data
	mapped := b.mapped
	pool := b.pool
	id := b.id
	file := b.file
	charge := b.budgeted
	b.data = nil
	b.file = ""
	b.mu.Unlock()

	var err error
	if mapped && len(data) > 0 {
		err = syscall.Munmap(data)
	}
	if pool != nil {
		pool.releaseSegment(id, file, charge)
	}
	return err
}

func releaseForgottenShmBuffer(info bufferCleanupInfo) {
	slog.Warn("ipc: Buffer was garbage collected without explicit Free()")
	if info.mapped && len(info.data) > 0 {
		_ = syscall.Munmap(info.data)
	}
	if info.pool != nil {
		info.pool.releaseSegment(info.id, info.file, info.budgeted)
	}
}

// shmPool manages host-owned shared-memory segment files inside a private
// temporary directory and enforces the host-side buffer budget.
type shmPool struct {
	dir    string
	budget int64
	used   atomic.Int64
	nextID atomic.Uint64

	mu       sync.Mutex
	closed   bool
	segments map[uint64]string // id -> relative filename
}

func newShmPool(budget int64) (*shmPool, error) {
	dir, err := os.MkdirTemp("", "gusset-ipc-shm-*")
	if err != nil {
		return nil, fmt.Errorf("ipc: create shm dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("ipc: chmod shm dir: %w", err)
	}
	return &shmPool{
		dir:      dir,
		budget:   budget,
		segments: make(map[uint64]string),
	}, nil
}

func (p *shmPool) reserveBudget(n int64) bool {
	if p.budget <= 0 {
		return true
	}
	for {
		cur := p.used.Load()
		if cur+n > p.budget {
			return false
		}
		if p.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (p *shmPool) releaseBudget(n int64) {
	if n > 0 {
		p.used.Add(-n)
	}
}

func (p *shmPool) allocBuffer(n int) (*Buffer, error) {
	if n <= 0 {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: "buffer size must be greater than zero"}
	}
	if n > gusset.MaxBufferBytes {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", gusset.MaxBufferBytes)}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, gusset.ErrClosed
	}
	p.mu.Unlock()

	var charge int64
	if p.budget > 0 {
		if !p.reserveBudget(int64(n)) {
			return nil, gusset.ErrBufferBudget
		}
		charge = int64(n)
	}

	id := p.nextID.Add(1)
	name := fmt.Sprintf("h-%d.shm", id)
	fullPath := filepath.Join(p.dir, name)

	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: create shm segment: %w", err)
	}
	if err := f.Truncate(int64(n)); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: size shm segment: %w", err)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, n, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, fmt.Errorf("ipc: mmap shm segment: %w", err)
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = syscall.Munmap(data)
		_ = os.Remove(fullPath)
		p.releaseBudget(charge)
		return nil, gusset.ErrClosed
	}
	p.segments[id] = name
	p.mu.Unlock()

	buf := &Buffer{
		id:       id,
		pool:     p,
		file:     name,
		data:     data,
		mapped:   true,
		budgeted: charge,
	}
	buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
		pool:     p,
		id:       id,
		file:     name,
		data:     data,
		mapped:   true,
		budgeted: charge,
	})
	return buf, nil
}

// adoptBytes writes raw bytes into a new host-owned shm segment (used when
// bridging an in-process *gusset.Buffer or oversized slice onto IPC).
func (p *shmPool) adoptBytes(src []byte) (*Buffer, error) {
	buf, err := p.allocBuffer(len(src))
	if err != nil {
		return nil, err
	}
	copy(buf.Bytes(), src)
	return buf, nil
}

// openWorkerShm validates a worker-created shmRef, maps its contents into a
// host *Buffer (not charged against NewBuffer budget, matching gusset's
// WaitBuffer rule), and immediately unlinks the file so no orphaned file can
// survive on disk.
func (p *shmPool) openWorkerShm(ref *shmRef) (*Buffer, error) {
	if ref == nil {
		return nil, errors.New("ipc: nil shm reference")
	}
	if err := validateShmName(ref.File); err != nil {
		return nil, err
	}
	if ref.Len < 0 || ref.Len > gusset.MaxBufferBytes {
		return nil, fmt.Errorf("ipc: invalid shm length %d", ref.Len)
	}
	fullPath := filepath.Join(p.dir, ref.File)
	defer func() { _ = os.Remove(fullPath) }()

	if ref.Len == 0 {
		return &Buffer{data: []byte{}}, nil
	}
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: open worker shm %q: %w", ref.File, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: stat worker shm %q: %w", ref.File, err)
	}
	if info.Size() < int64(ref.Len) {
		_ = f.Close()
		return nil, fmt.Errorf("ipc: worker shm %q size %d < declared %d", ref.File, info.Size(), ref.Len)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ref.Len, syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("ipc: mmap worker shm %q: %w", ref.File, err)
	}
	id := p.nextID.Add(1)
	buf := &Buffer{
		id:     id,
		pool:   p,
		data:   data,
		mapped: true,
	}
	buf.cleanup = runtime.AddCleanup(buf, releaseForgottenShmBuffer, bufferCleanupInfo{
		pool:   p,
		id:     id,
		data:   data,
		mapped: true,
	})
	return buf, nil
}

// readWorkerShmBytes reads a worker-created shmRef into a Go []byte slice and
// unlinks the segment file immediately.
func (p *shmPool) readWorkerShmBytes(ref *shmRef) ([]byte, error) {
	buf, err := p.openWorkerShm(ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = buf.Free() }()
	view := buf.Bytes()
	out := make([]byte, len(view))
	copy(out, view)
	return out, nil
}

func (p *shmPool) releaseSegment(id uint64, file string, charge int64) {
	p.mu.Lock()
	if file == "" {
		file = p.segments[id]
	}
	delete(p.segments, id)
	p.mu.Unlock()
	if file != "" {
		_ = os.Remove(filepath.Join(p.dir, file))
	}
	p.releaseBudget(charge)
}

// cleanupWorkerFiles removes any leftover worker-created shm files (prefixed
// "w-<pid>-") without disturbing caller-held host buffers.
func (p *shmPool) cleanupWorkerFiles(prefix string) {
	if p == nil || p.dir == "" || prefix == "" {
		return
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(p.dir, e.Name()))
		}
	}
}

// close removes the entire shm directory and marks the pool closed. Any
// already-mmap'd Buffer keeps valid pages until Munmap (POSIX unlink semantics)
// while zero files remain on disk.
func (p *shmPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.segments = nil
	p.mu.Unlock()
	_ = os.RemoveAll(p.dir)
}

func validateShmName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return fmt.Errorf("ipc: invalid shm segment name %q", name)
	}
	return nil
}

// workerReadShm reads a host-created shm segment inside shmDir.
func workerReadShm(shmDir string, ref *shmRef) ([]byte, error) {
	if shmDir == "" {
		return nil, errors.New("ipc: worker received shm request without GUSSET_IPC_SHM_DIR")
	}
	if err := validateShmName(ref.File); err != nil {
		return nil, err
	}
	if ref.Len < 0 || ref.Len > gusset.MaxBufferBytes {
		return nil, fmt.Errorf("ipc: invalid shm length %d", ref.Len)
	}
	if ref.Len == 0 {
		return nil, nil
	}
	fullPath := filepath.Join(shmDir, ref.File)
	f, err := os.OpenFile(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker open shm %q: %w", ref.File, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ipc: worker stat shm %q: %w", ref.File, err)
	}
	if info.Size() < int64(ref.Len) {
		return nil, fmt.Errorf("ipc: worker shm %q size %d < declared %d", ref.File, info.Size(), ref.Len)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, ref.Len, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker mmap shm %q: %w", ref.File, err)
	}
	out := make([]byte, ref.Len)
	copy(out, data)
	_ = syscall.Munmap(data)
	return out, nil
}

// workerWriteShm writes a large response payload into a new file inside shmDir
// and returns its shmRef. The host unlinks the file upon reading or worker exit.
func workerWriteShm(shmDir string, pid int, seq uint64, payload []byte) (*shmRef, error) {
	name := fmt.Sprintf("w-%d-%d.shm", pid, seq)
	fullPath := filepath.Join(shmDir, name)
	f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ipc: worker create shm: %w", err)
	}
	if len(payload) > 0 {
		if err := f.Truncate(int64(len(payload))); err != nil {
			_ = f.Close()
			_ = os.Remove(fullPath)
			return nil, fmt.Errorf("ipc: worker size shm: %w", err)
		}
		mapped, err := syscall.Mmap(int(f.Fd()), 0, len(payload), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			_ = f.Close()
			_ = os.Remove(fullPath)
			return nil, fmt.Errorf("ipc: worker mmap shm: %w", err)
		}
		copy(mapped, payload)
		_ = syscall.Munmap(mapped)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(fullPath)
		return nil, err
	}
	return &shmRef{File: name, Len: len(payload)}, nil
}

// newHeapBuffer wraps small Go-heap bytes into a *Buffer with ID 0.
func newHeapBuffer(data []byte) *Buffer {
	cp := make([]byte, len(data))
	copy(cp, data)
	return &Buffer{data: cp}
}
