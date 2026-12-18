// Package ipcbridge provides internal hooks between package gusset and
// internal/isolate without adding public exports to package gusset or using
// go:linkname (R13).
package ipcbridge

import (
	"math"
	"sync"
	"sync/atomic"
)

// ExternalBuffer describes a non-FFI backing (such as an mmap'd memfd or
// unlinked temporary file) wrapped by a *gusset.Buffer.
type ExternalBuffer struct {
	Data     []byte
	FD       int // underlying file descriptor, or -1 if none
	FreeFn   func() error
	IsClosed func() bool
}

var (
	adapterMu    sync.RWMutex
	wrapBuffer   func(*ExternalBuffer) any
	unwrapBuffer func(any) *ExternalBuffer
)

// RegisterBufferAdapter is called by package gusset's init to wire the
// *gusset.Buffer constructor and accessor for ExternalBuffer.
func RegisterBufferAdapter(wrap func(*ExternalBuffer) any, unwrap func(any) *ExternalBuffer) {
	adapterMu.Lock()
	wrapBuffer = wrap
	unwrapBuffer = unwrap
	adapterMu.Unlock()
}

// WrapBuffer wraps ext in a *gusset.Buffer (returned as any to avoid an import
// cycle).
func WrapBuffer(ext *ExternalBuffer) any {
	adapterMu.RLock()
	fn := wrapBuffer
	adapterMu.RUnlock()
	if fn == nil {
		panic("ipcbridge: buffer adapter not registered")
	}
	return fn(ext)
}

// UnwrapBuffer returns the ExternalBuffer backing buf if buf is an
// externally-backed *gusset.Buffer, or nil otherwise.
func UnwrapBuffer(buf any) *ExternalBuffer {
	adapterMu.RLock()
	fn := unwrapBuffer
	adapterMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(buf)
}

// Remote worker live-byte accounting for gusset.AdviseMemoryLimit.
var (
	nextWorkerID atomic.Uint64
	statsMu      sync.RWMutex
	workerLive   = make(map[uint64]uint64)
)

// RegisterWorker allocates a unique id for a live worker process.
func RegisterWorker() uint64 {
	return nextWorkerID.Add(1)
}

// SetRemoteLiveBytes records the latest Rust LiveBytes reported by worker id.
func SetRemoteLiveBytes(id uint64, live uint64) {
	if id == 0 {
		return
	}
	statsMu.Lock()
	workerLive[id] = live
	statsMu.Unlock()
}

// RemoveWorker removes worker id's contribution once the worker exits or closes.
func RemoveWorker(id uint64) {
	if id == 0 {
		return
	}
	statsMu.Lock()
	delete(workerLive, id)
	statsMu.Unlock()
}

// RemoteLiveBytes returns the saturating sum of LiveBytes across all live
// isolated workers.
func RemoteLiveBytes() uint64 {
	statsMu.RLock()
	defer statsMu.RUnlock()
	var total uint64
	for _, n := range workerLive {
		if math.MaxUint64-total < n {
			return math.MaxUint64
		}
		total += n
	}
	return total
}
