package gusset

import (
	"math"
	"runtime/debug"
	"sync/atomic"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

const (
	adviseMemoryLimitFloor     = int64(16 * 1024 * 1024) // 16 MiB floor
	adviseMemoryLimitDeltaByte = int64(1 << 20)          // 1 MiB change threshold
)

var (
	advisedActive   atomic.Bool
	advisedTotal    atomic.Int64
	advisedLastLive atomic.Int64
)

func currentRustLiveBytes() int64 {
	st := Stats()
	if st.LiveBytes > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(st.LiveBytes)
}

func computeMemoryLimitTarget(total, rustLive int64) int64 {
	target := total - rustLive
	if target < adviseMemoryLimitFloor {
		target = adviseMemoryLimitFloor
	}
	return target
}

// maybeAdviseMemoryLimit automatically updates Go's runtime memory limit after
// Rust buffer lifecycle events (NewBuffer, WaitBuffer, Free) whenever
// AdviseMemoryLimit has been configured with a finite budget and
// Stats().LiveBytes has changed by more than 1 MiB since the last adjustment.
func maybeAdviseMemoryLimit() {
	if !advisedActive.Load() {
		return
	}
	rustLive := currentRustLiveBytes()
	for {
		last := advisedLastLive.Load()
		diff := rustLive - last
		if diff < 0 {
			diff = -diff
		}
		if diff <= adviseMemoryLimitDeltaByte {
			return
		}
		if advisedLastLive.CompareAndSwap(last, rustLive) {
			total := advisedTotal.Load()
			if advisedActive.Load() {
				debug.SetMemoryLimit(computeMemoryLimitTarget(total, rustLive))
			}
			return
		}
	}
}

// AllocStats represents memory statistics exported by the Rust allocator.
type AllocStats struct {
	LiveBytes  uint64
	PeakBytes  uint64
	AllocCount uint64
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

	rustLive := currentRustLiveBytes()
	if total == math.MaxInt64 {
		advisedActive.Store(false)
	} else {
		advisedTotal.Store(total)
		advisedLastLive.Store(rustLive)
		advisedActive.Store(true)
	}

	return debug.SetMemoryLimit(computeMemoryLimitTarget(total, rustLive))
}
