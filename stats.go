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

// MemoryLimitStatus describes the inputs and outcome of [AdviseMemoryLimitStatus].
type MemoryLimitStatus struct {
	// PreviousLimit is the Go memory limit that was in force before the call,
	// matching the return value of debug.SetMemoryLimit.
	PreviousLimit int64
	// AppliedLimit is the Go memory limit applied by this call, or the current
	// limit when queried non-destructively with total < 0.
	AppliedLimit int64
	// RustLive is the current live Rust heap bytes reported by [Stats].
	RustLive int64
	// LiveGoHeap is the live Go heap bytes read from runtime/metrics
	// (/memory/classes/heap/objects:bytes).
	LiveGoHeap int64
	// Floor is the dynamic floor enforced for Go's memory limit:
	// max(16 MiB, LiveGoHeap + headroom).
	Floor int64
	// Oversubscribed is true when total >= 0 and total - RustLive is below
	// LiveGoHeap, meaning Go's live heap plus Rust's live bytes exceed the
	// container budget and the caller should alert or shed load.
	Oversubscribed bool
}

// minMemoryLimitFloor is the minimum Go memory limit floor (16 MiB).
const minMemoryLimitFloor = int64(16 * 1024 * 1024)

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

func readLiveGoHeap() int64 {
	samples := [1]metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
	}
	metrics.Read(samples[:])
	if samples[0].Value.Kind() == metrics.KindUint64 {
		v := samples[0].Value.Uint64()
		if v > uint64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(v)
	}
	return 0
}

// memoryLimitFloor computes max(16 MiB, liveGoHeap + headroom), where headroom
// is max(16 MiB, liveGoHeap/2), saturating at math.MaxInt64. Keeping the floor
// above liveGoHeap + headroom prevents Go's GC pacer from thrashing when Rust
// plus Go live memory oversubscribes the container budget.
func memoryLimitFloor(liveGoHeap int64) int64 {
	if liveGoHeap <= 0 {
		return minMemoryLimitFloor
	}
	headroom := liveGoHeap / 2
	if headroom < minMemoryLimitFloor {
		headroom = minMemoryLimitFloor
	}
	if liveGoHeap > math.MaxInt64-headroom {
		return math.MaxInt64
	}
	floor := liveGoHeap + headroom
	if floor < minMemoryLimitFloor {
		return minMemoryLimitFloor
	}
	return floor
}

// AdviseMemoryLimit adjusts Go's runtime memory limit based on total container
// budget, Rust live memory, and Go's live heap size.
// Calls debug.SetMemoryLimit(max(total - rustLive, floor)), where floor is
// max(16 MiB, liveGoHeap + headroom) so Go's memory limit is never clamped
// below the live Go heap.
// If total < 0, queries the current limit non-destructively.
//
// It returns the limit that was in force before the call, as
// debug.SetMemoryLimit does. A total of 0, or any total where total - rustLive
// falls below the dynamic floor, clamps to that floor rather than removing the
// limit. Use [AdviseMemoryLimitStatus] to inspect the applied limit, live Go
// heap, Rust live bytes, and whether the container budget is oversubscribed.
//
// rustLive is what Gusset's counting allocator and its buffers report. Memory
// allocated outside that — a Metal heap, an mmap the engine made itself — is
// invisible here. Callers that park GPU or file mappings must subtract those
// themselves; this function does not grow an API to observe them.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}
	return AdviseMemoryLimitStatus(total).PreviousLimit
}

// AdviseMemoryLimitStatus adjusts Go's runtime memory limit like
// [AdviseMemoryLimit] and returns a [MemoryLimitStatus] detailing the previous
// and applied Go limits, live Rust bytes, live Go heap bytes, enforced dynamic
// floor, and whether total - rustLive is below liveGoHeap (Oversubscribed).
//
// If total < 0, the current Go memory limit is queried non-destructively and
// Oversubscribed is false.
func AdviseMemoryLimitStatus(total int64) MemoryLimitStatus {
	st := Stats()
	var rustLive int64
	if st.LiveBytes > uint64(math.MaxInt64) {
		rustLive = math.MaxInt64
	} else {
		rustLive = int64(st.LiveBytes)
	}
	liveGoHeap := readLiveGoHeap()
	floor := memoryLimitFloor(liveGoHeap)

	if total < 0 {
		cur := debug.SetMemoryLimit(-1)
		return MemoryLimitStatus{
			PreviousLimit: cur,
			AppliedLimit:  cur,
			RustLive:      rustLive,
			LiveGoHeap:    liveGoHeap,
			Floor:         floor,
		}
	}

	target := total - rustLive
	oversubscribed := target < liveGoHeap
	applied := target
	if applied < floor {
		applied = floor
	}
	prev := debug.SetMemoryLimit(applied)
	return MemoryLimitStatus{
		PreviousLimit:  prev,
		AppliedLimit:   applied,
		RustLive:       rustLive,
		LiveGoHeap:     liveGoHeap,
		Floor:          floor,
		Oversubscribed: oversubscribed,
	}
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
