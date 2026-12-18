package remotestats

import (
	"math"
	"testing"
)

func TestRegistryAggregateAndUnregister(t *testing.T) {
	base := Aggregate()

	s1 := Register()
	s2 := Register()
	defer s1.Unregister()
	defer s2.Unregister()

	s1.Update(10<<20, 15<<20, 8)
	s2.Update(22<<20, 25<<20, 12)

	got := Aggregate()
	if got.LiveBytes-base.LiveBytes != 32<<20 {
		t.Fatalf("LiveBytes delta = %d, want %d", got.LiveBytes-base.LiveBytes, 32<<20)
	}
	if got.PeakBytes-base.PeakBytes != 40<<20 {
		t.Fatalf("PeakBytes delta = %d, want %d", got.PeakBytes-base.PeakBytes, 40<<20)
	}
	if got.AllocCount-base.AllocCount != 20 {
		t.Fatalf("AllocCount delta = %d, want 20", got.AllocCount-base.AllocCount)
	}

	s1.Unregister()
	s1.Unregister() // idempotent

	after := Aggregate()
	if after.LiveBytes-base.LiveBytes != 22<<20 {
		t.Fatalf("LiveBytes after unregister = %d, want %d", after.LiveBytes-base.LiveBytes, 22<<20)
	}

	s2.Unregister()
	end := Aggregate()
	if end.LiveBytes != base.LiveBytes {
		t.Fatalf("LiveBytes after all unregistered = %d, want %d", end.LiveBytes, base.LiveBytes)
	}
}

func TestAddSat(t *testing.T) {
	if got := AddSat(math.MaxUint64-5, 10); got != math.MaxUint64 {
		t.Fatalf("AddSat overflow = %d, want MaxUint64", got)
	}
	if got := AddSat(100, 250); got != 350 {
		t.Fatalf("AddSat(100, 250) = %d, want 350", got)
	}
}
