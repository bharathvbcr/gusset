package gusset

import (
	"math"
	"runtime"
	"runtime/debug"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// AllocStats represents memory statistics exported by the Rust allocator.
type AllocStats struct {
	LiveBytes  uint64
	PeakBytes  uint64
	AllocCount uint64
}

// HandleStats is a point-in-time snapshot of a [Handle]'s operational gauges
// and counters.
type HandleStats struct {
	// InFlight is the number of pool permits currently held by active calls.
	InFlight int
	// PoolSize is the configured worker pool size (maximum concurrent in-flight calls).
	PoolSize int
	// Uncollected is the number of completed results waiting in memory for
	// Wait, WaitBuffer, or Discard.
	Uncollected int
	// Abandoned is the number of cancelled, timed-out, or discarded in-flight
	// tickets whose workers have not yet delivered their completion.
	Abandoned int
	// BufBytes is the live bytes of caller-allocated buffers from NewBuffer on
	// this handle.
	BufBytes int64
	// Poisoned reports whether a caught panic has poisoned this handle.
	Poisoned bool
	// Closed reports whether Close has been called on this handle.
	Closed bool
	// Completed is the total number of completed jobs delivered on this handle.
	Completed uint64
	// Errors is the total number of completed jobs that ended with a non-nil error.
	Errors uint64
}

// Stats returns a point-in-time snapshot of this handle's operational gauges
// and counters. Calling Stats on a nil *Handle returns the zero value.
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
	uncollected := len(s.completed)
	abandoned := len(s.abandoned)
	completed := s.completedTotal
	errTotal := s.errorTotal
	s.mu.Unlock()
	return HandleStats{
		InFlight:    len(s.sem),
		PoolSize:    cap(s.sem),
		Uncollected: uncollected,
		Abandoned:   abandoned,
		BufBytes:    s.bufBytes.Load(),
		Poisoned:    s.poisoned.Load(),
		Closed:      s.closed.Load(),
		Completed:   completed,
		Errors:      errTotal,
	}
}

// Stats returns the current memory allocation statistics from Rust.
//
// The figures are process-global: they count the Rust allocations of every
// handle in the process, not of one handle.
func Stats() AllocStats {
	raw := ffi.GetAllocStats()
	return AllocStats{
		LiveBytes:  raw.LiveBytes,
		PeakBytes:  raw.PeakBytes,
		AllocCount: raw.AllocCount,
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

// AdviseMemoryLimitWithExtra adjusts Go's runtime memory limit based on total
// budget, Gusset's Rust live memory, and any caller-supplied extra live byte
// counts (such as heaps from R14 sealed engines whose allocators are invisible
// to Stats).
//
// Calls debug.SetMemoryLimit(max(total - (rustLive + sum(extraLiveBytes)), floor)).
// If total < 0, queries the current limit non-destructively.
//
// Overflow when summing LiveBytes and extraLiveBytes saturates at math.MaxInt64
// so the target clamps safely to the 16 MiB floor instead of wrapping.
func AdviseMemoryLimitWithExtra(total int64, extraLiveBytes ...uint64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	live := st.LiveBytes
	saturated := live > uint64(math.MaxInt64)
	for _, extra := range extraLiveBytes {
		if saturated {
			break
		}
		if extra > uint64(math.MaxInt64)-live {
			saturated = true
			break
		}
		live += extra
	}

	var used int64
	if saturated {
		used = math.MaxInt64
	} else {
		used = int64(live)
	}

	target := total - used
	if target < floor {
		target = floor
	}

	return debug.SetMemoryLimit(target)
}
