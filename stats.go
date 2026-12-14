package gusset

import (
	"math"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// AllocStats represents memory and diagnostic log statistics exported by the Rust runtime.
type AllocStats struct {
	LiveBytes       uint64
	PeakBytes       uint64
	AllocCount      uint64
	LogDroppedTotal uint64
}

// Stats returns the current memory allocation and dropped-log statistics from Rust.
//
// The figures are process-global: they count the Rust allocations and dropped
// diagnostic log lines of every handle in the process, not of one handle.
func Stats() AllocStats {
	raw := ffi.GetAllocStats()
	return AllocStats{
		LiveBytes:       raw.LiveBytes,
		PeakBytes:       raw.PeakBytes,
		AllocCount:      raw.AllocCount,
		LogDroppedTotal: raw.DroppedLogs,
	}
}

// HandleStats is a point-in-time snapshot of a Handle's pool saturation,
// buffer usage, completion ring state, and lifecycle flags.
type HandleStats struct {
	// PoolSize is the configured worker pool size (cap of the admission semaphore).
	PoolSize int
	// InFlight is the number of currently occupied pool permits.
	InFlight int
	// PendingWaiters is the number of active Wait/WaitBuffer callers.
	PendingWaiters int
	// Uncollected is the number of completed results awaiting Wait, WaitBuffer, or Discard.
	Uncollected int
	// MaxUncollected is the configured uncollected result ceiling (0 means unlimited).
	MaxUncollected int
	// Abandoned is the number of cancelled or discarded jobs still running in Rust.
	Abandoned int
	// BufferBytes is the total live NewBuffer bytes currently charged to this handle.
	BufferBytes int64
	// BufferBudget is the configured buffer budget in bytes (0 means unlimited).
	BufferBudget int64
	// RingAttached reports whether the shared-memory completion ring is active.
	RingAttached bool
	// RingOverflow is the number of completions that spilled from the ring to the pipe.
	RingOverflow uint64
	// Poisoned reports whether a caught Rust panic has poisoned this handle.
	Poisoned bool
	// Closed reports whether Close has been called on this handle.
	Closed bool
}

// Stats returns a point-in-time saturation and lifecycle snapshot for this handle.
// Calling Stats on a nil *Handle returns the zero HandleStats.
func (h *Handle) Stats() HandleStats {
	if h == nil || h.state == nil {
		return HandleStats{}
	}
	st := h.state.stats()
	runtime.KeepAlive(h)
	return st
}

func (s *handleState) stats() HandleStats {
	s.mu.Lock()
	pending := len(s.pending)
	uncollected := len(s.completed)
	abandoned := len(s.abandoned)
	ringAttached := s.ring.Owner != nil
	var ringOverflow uint64
	if ringAttached {
		if s.ringReleased {
			ringOverflow = s.finalRingOverflow
		} else {
			ringOverflow = atomic.LoadUint64((*uint64)(unsafe.Add(s.ring.Shared, ffi.RingOffOverflow)))
		}
	}
	s.mu.Unlock()

	return HandleStats{
		PoolSize:       cap(s.sem),
		InFlight:       len(s.sem),
		PendingWaiters: pending,
		Uncollected:    uncollected,
		MaxUncollected: s.maxUncollected,
		Abandoned:      abandoned,
		BufferBytes:    s.bufBytes.Load(),
		BufferBudget:   s.bufBudget,
		RingAttached:   ringAttached,
		RingOverflow:   ringOverflow,
		Poisoned:       s.poisoned.Load(),
		Closed:         s.closed.Load(),
	}
}

// AdviseMemoryLimit adjusts Go's runtime memory limit based on total budget and Rust live memory.
// Calls debug.SetMemoryLimit(max(total - rustLive, floor)).
// If total < 0, queries the current limit non-destructively.
//
// It returns the limit that was in force before the call, as
// debug.SetMemoryLimit does. A total of 0, or any total at or below rustLive,
// makes the target negative or zero, which is raised to the 16 MiB floor: 0
// sets a 16 MiB limit, it does not remove the limit.
//
// rustLive is what Gusset's counting allocator and its buffers report. Memory
// allocated outside that — a Metal heap, an mmap the engine made itself — is
// invisible here. Callers that park GPU or file mappings must subtract those
// themselves; this function does not grow an API to observe them.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	var rustLive int64
	if st.LiveBytes > uint64(math.MaxInt64) {
		rustLive = math.MaxInt64
	} else {
		rustLive = int64(st.LiveBytes)
	}

	target := total - rustLive
	if target < floor {
		target = floor
	}

	return debug.SetMemoryLimit(target)
}
