package gusset

import (
	"math"
	"runtime/debug"
	"sync"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

var (
	heapObserversMu     sync.Mutex
	heapObserversNextID uint64
	heapObservers       = map[uint64]func() uint64{}
)

// RegisterHeapObserver registers a Go-side callback that reports live heap
// bytes for an external allocator (such as a gussetseal-sealed Rust engine) so
// AdviseMemoryLimit subtracts those bytes alongside libgusset.a's live bytes.
//
// The returned unregister function removes the observer and is safe to call
// multiple times. Passing a nil fn returns a no-op unregister function.
func RegisterHeapObserver(fn func() uint64) (unregister func()) {
	if fn == nil {
		return func() {}
	}
	heapObserversMu.Lock()
	heapObserversNextID++
	id := heapObserversNextID
	heapObservers[id] = fn
	heapObserversMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			heapObserversMu.Lock()
			delete(heapObservers, id)
			heapObserversMu.Unlock()
		})
	}
}

func observedHeapBytes() uint64 {
	heapObserversMu.Lock()
	if len(heapObservers) == 0 {
		heapObserversMu.Unlock()
		return 0
	}
	fns := make([]func() uint64, 0, len(heapObservers))
	for _, fn := range heapObservers {
		fns = append(fns, fn)
	}
	heapObserversMu.Unlock()

	var total uint64
	for _, fn := range fns {
		total = saturatingAddUint64(total, fn())
	}
	return total
}

func saturatingAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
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
// rustLive sums what Gusset's counting allocator and its buffers report plus
// any live bytes reported by callbacks registered via RegisterHeapObserver
// (for example, gussetseal-sealed Rust engines). Memory allocated outside both
// — such as an unregistered Metal heap or mmap — remains invisible here.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	live := saturatingAddUint64(st.LiveBytes, observedHeapBytes())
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
