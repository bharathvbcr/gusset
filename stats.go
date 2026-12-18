package gusset

import (
	"math"
	"runtime/debug"
	"sync"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

var (
	heapObserverMu   sync.RWMutex
	heapObserverNext uint64
	heapObservers    map[uint64]func() uint64
)

// RegisterHeapObserver registers a callback returning live heap bytes for a
// foreign or sealed allocator (for example a sealed Rust engine under R14) so
// that AdviseMemoryLimit accounts for it alongside Gusset's own Rust allocator.
//
// The returned unregister function removes the observer and is safe to call
// multiple times or concurrently. Passing a nil fn is a no-op and returns a
// no-op unregister function.
func RegisterHeapObserver(fn func() uint64) (unregister func()) {
	if fn == nil {
		return func() {}
	}
	heapObserverMu.Lock()
	if heapObservers == nil {
		heapObservers = make(map[uint64]func() uint64)
	}
	heapObserverNext++
	id := heapObserverNext
	heapObservers[id] = fn
	heapObserverMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			heapObserverMu.Lock()
			delete(heapObservers, id)
			heapObserverMu.Unlock()
		})
	}
}

func observedHeapBytes() uint64 {
	heapObserverMu.RLock()
	if len(heapObservers) == 0 {
		heapObserverMu.RUnlock()
		return 0
	}
	fns := make([]func() uint64, 0, len(heapObservers))
	for _, fn := range heapObservers {
		fns = append(fns, fn)
	}
	heapObserverMu.RUnlock()

	var total uint64
	for _, fn := range fns {
		n := fn()
		if n > math.MaxUint64-total {
			return math.MaxUint64
		}
		total += n
	}
	return total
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
// rustLive is what Gusset's counting allocator, its buffers, and any callbacks
// registered via RegisterHeapObserver report. Memory allocated outside those
// sources — such as a Metal heap or an untracked mmap — must still be
// subtracted by the caller.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	live := st.LiveBytes
	if extra := observedHeapBytes(); extra > math.MaxUint64-live {
		live = math.MaxUint64
	} else {
		live += extra
	}
	var rustLive int64
	if live > uint64(math.MaxInt64) {
		rustLive = math.MaxInt64
	} else {
		rustLive = int64(live)
	}

	target := total - rustLive
	if target < floor {
		target = floor
	}

	return debug.SetMemoryLimit(target)
}
