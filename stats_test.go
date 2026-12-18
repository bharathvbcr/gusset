package gusset

import (
	"math"
	"runtime/debug"
	"sync/atomic"
	"testing"
)

func TestRegisterHeapObserver_AddsAndRemovesBytesInAdviseMemoryLimit(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	const total = int64(256 * 1024 * 1024) // 256 MiB
	const sealedA = uint64(32 * 1024 * 1024)
	const sealedB = uint64(16 * 1024 * 1024)

	AdviseMemoryLimit(total)
	baseLimit := debug.SetMemoryLimit(-1)

	var aLive atomic.Uint64
	aLive.Store(sealedA)
	unregA := RegisterHeapObserver(func() uint64 { return aLive.Load() })
	defer unregA()

	AdviseMemoryLimit(total)
	withALimit := debug.SetMemoryLimit(-1)
	if delta := baseLimit - withALimit; delta < int64(sealedA)-4096 || delta > int64(sealedA)+4096 {
		t.Fatalf("with observer A (%d bytes): limit went from %d to %d (delta %d)", sealedA, baseLimit, withALimit, delta)
	}

	unregB := RegisterHeapObserver(func() uint64 { return sealedB })
	defer unregB()

	AdviseMemoryLimit(total)
	withBothLimit := debug.SetMemoryLimit(-1)
	wantBoth := int64(sealedA + sealedB)
	if delta := baseLimit - withBothLimit; delta < wantBoth-4096 || delta > wantBoth+4096 {
		t.Fatalf("with observers A+B (%d bytes): limit went from %d to %d (delta %d)", wantBoth, baseLimit, withBothLimit, delta)
	}

	// Unregistering A must remove A's contribution while keeping B's.
	unregA()
	unregA() // idempotent

	AdviseMemoryLimit(total)
	withBLimit := debug.SetMemoryLimit(-1)
	if delta := baseLimit - withBLimit; delta < int64(sealedB)-4096 || delta > int64(sealedB)+4096 {
		t.Fatalf("after unregistering A (keeping B=%d): limit went from %d to %d (delta %d)", sealedB, baseLimit, withBLimit, delta)
	}

	// Unregistering B must restore the baseline limit.
	unregB()
	AdviseMemoryLimit(total)
	restoredLimit := debug.SetMemoryLimit(-1)
	if delta := baseLimit - restoredLimit; delta < -4096 || delta > 4096 {
		t.Fatalf("after unregistering all observers: limit=%d, want near baseline %d", restoredLimit, baseLimit)
	}
}

func TestRegisterHeapObserver_NilAndOverflowSaturation(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	// Nil observer returns a safe no-op unregister.
	unregNil := RegisterHeapObserver(nil)
	unregNil()

	// Saturating sum must clamp to the 16 MiB floor instead of wrapping.
	unreg1 := RegisterHeapObserver(func() uint64 { return math.MaxUint64 - 10 })
	defer unreg1()
	unreg2 := RegisterHeapObserver(func() uint64 { return 100 })
	defer unreg2()

	AdviseMemoryLimit(256 * 1024 * 1024)
	got := debug.SetMemoryLimit(-1)
	const floor = int64(16 * 1024 * 1024)
	if got != floor {
		t.Fatalf("saturated observers gave limit %d, want floor %d", got, floor)
	}
}
