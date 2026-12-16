package gusset

import (
	"math"
	"runtime/debug"
	"runtime/metrics"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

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
// The floor is live-heap-aware: it is at least 16 MiB, and at least the current
// live Go heap (/memory/classes/heap/objects:bytes) plus headroom (50% of live
// heap, minimum 8 MiB). That prevents Go's memory limit from dropping below live
// Go objects and triggering GC thrashing when Rust buffers consume most of total.
//
// It returns the limit that was in force before the call, as
// debug.SetMemoryLimit does. A total of 0, or any total at or below rustLive,
// makes the target negative or zero, which is raised to the floor: 0 does not
// remove the limit.
//
// rustLive is what Gusset's counting allocator and its buffers report. Memory
// allocated outside that — a Metal heap, an mmap the engine made itself — is
// invisible here. Callers that park GPU or file mappings must subtract those
// themselves; this function does not grow an API to observe them.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const (
		minFloor    = int64(16 * 1024 * 1024) // 16 MiB minimum floor
		minHeadroom = int64(8 * 1024 * 1024)  // 8 MiB minimum headroom above live Go heap
	)

	floor := minFloor
	var sample [1]metrics.Sample
	sample[0].Name = "/memory/classes/heap/objects:bytes"
	metrics.Read(sample[:])
	if sample[0].Value.Kind() == metrics.KindUint64 {
		v := sample[0].Value.Uint64()
		var goLive int64
		if v > uint64(math.MaxInt64) {
			goLive = math.MaxInt64
		} else {
			goLive = int64(v)
		}
		headroom := goLive / 2
		if headroom < minHeadroom {
			headroom = minHeadroom
		}
		var heapFloor int64
		if goLive > math.MaxInt64-headroom {
			heapFloor = math.MaxInt64
		} else {
			heapFloor = goLive + headroom
		}
		if heapFloor > floor {
			floor = heapFloor
		}
	}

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
