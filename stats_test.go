package gusset_test

import (
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func TestRegisterHeapObserverUpdatesAdviseMemoryLimit(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	const total = int64(512 << 20) // 512 MiB
	const floor = int64(16 << 20)  // 16 MiB

	// Establish baseline with no observers registered.
	gusset.AdviseMemoryLimit(total)
	baseline := debug.SetMemoryLimit(-1)

	// Register first observer (64 MiB).
	var engineA atomic.Uint64
	engineA.Store(64 << 20)
	unregA := gusset.RegisterHeapObserver(engineA.Load)
	t.Cleanup(unregA)

	gusset.AdviseMemoryLimit(total)
	afterA := debug.SetMemoryLimit(-1)
	if diff := baseline - afterA; diff != 64<<20 {
		t.Fatalf("after observer A: limit=%d, baseline=%d, diff=%d, want %d", afterA, baseline, diff, int64(64<<20))
	}

	// Register second observer (32 MiB) and confirm both sum together.
	var engineB atomic.Uint64
	engineB.Store(32 << 20)
	unregB := gusset.RegisterHeapObserver(engineB.Load)
	t.Cleanup(unregB)

	gusset.AdviseMemoryLimit(total)
	afterAB := debug.SetMemoryLimit(-1)
	if diff := baseline - afterAB; diff != 96<<20 {
		t.Fatalf("after observers A+B: limit=%d, baseline=%d, diff=%d, want %d", afterAB, baseline, diff, int64(96<<20))
	}

	// Dynamic updates from an observer are reflected on the next call.
	engineA.Store(128 << 20)
	gusset.AdviseMemoryLimit(total)
	afterGrow := debug.SetMemoryLimit(-1)
	if diff := baseline - afterGrow; diff != 160<<20 {
		t.Fatalf("after growing A: limit=%d, baseline=%d, diff=%d, want %d", afterGrow, baseline, diff, int64(160<<20))
	}

	// Unregistering A (including double-unregister) removes only A's contribution.
	unregA()
	unregA()
	gusset.AdviseMemoryLimit(total)
	afterUnregA := debug.SetMemoryLimit(-1)
	if diff := baseline - afterUnregA; diff != 32<<20 {
		t.Fatalf("after unregistering A: limit=%d, baseline=%d, diff=%d, want %d", afterUnregA, baseline, diff, int64(32<<20))
	}

	// Unregistering B restores the baseline limit.
	unregB()
	gusset.AdviseMemoryLimit(total)
	afterUnregAll := debug.SetMemoryLimit(-1)
	if afterUnregAll != baseline {
		t.Fatalf("after unregistering all: limit=%d, want baseline=%d", afterUnregAll, baseline)
	}

	// Nil observer is ignored safely.
	unregNil := gusset.RegisterHeapObserver(nil)
	unregNil()
	gusset.AdviseMemoryLimit(total)
	if got := debug.SetMemoryLimit(-1); got != baseline {
		t.Fatalf("after nil observer: limit=%d, want baseline=%d", got, baseline)
	}

	// Saturating overflow clamps to the 16 MiB floor instead of wrapping.
	unregMax1 := gusset.RegisterHeapObserver(func() uint64 { return math.MaxUint64 })
	unregMax2 := gusset.RegisterHeapObserver(func() uint64 { return 1024 })
	t.Cleanup(unregMax1)
	t.Cleanup(unregMax2)
	gusset.AdviseMemoryLimit(total)
	if got := debug.SetMemoryLimit(-1); got != floor {
		t.Fatalf("overflow saturation: limit=%d, want floor=%d", got, floor)
	}
	unregMax1()
	unregMax2()
}

func TestRegisterHeapObserverConcurrentSafety(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				unreg := gusset.RegisterHeapObserver(func() uint64 { return uint64(id+1) << 20 })
				gusset.AdviseMemoryLimit(512 << 20)
				unreg()
			}
		}(i)
	}
	wg.Wait()
}
