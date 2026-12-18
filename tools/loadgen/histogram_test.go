package main

import (
	"math"
	"testing"
)

func TestHistogram_ExactSmallValues(t *testing.T) {
	h := NewHistogram()
	for i := int64(0); i < 256; i++ {
		h.Record(i)
	}
	if h.Count() != 256 {
		t.Fatalf("Count() = %d, want 256", h.Count())
	}
	if h.Min() != 0 || h.Max() != 255 {
		t.Fatalf("Min/Max = %d/%d, want 0/255", h.Min(), h.Max())
	}
	if got := h.Percentile(0.50); got != 127 {
		t.Errorf("p50 = %d, want 127", got)
	}
	if got := h.Percentile(0.99); got != 253 {
		t.Errorf("p99 = %d, want 253", got)
	}
}

func TestHistogram_PercentileAccuracyAcrossDynamicRange(t *testing.T) {
	h := NewHistogram()
	// 10,000 samples uniformly spanning 1,000 ns (1 us) to 10,000,000 ns (10 ms).
	const n = 10_000
	for i := 1; i <= n; i++ {
		h.Record(int64(i) * 1000)
	}

	checks := []struct {
		q    float64
		want float64
	}{
		{0.50, 5_000_000},
		{0.95, 9_500_000},
		{0.99, 9_900_000},
		{0.999, 9_990_000},
	}
	for _, c := range checks {
		got := float64(h.Percentile(c.q))
		relErr := math.Abs(got-c.want) / c.want
		if relErr > 0.01 {
			t.Errorf("Percentile(%.3f) = %.0f ns, want %.0f ns (relErr=%.4f > 0.01)", c.q, got, c.want, relErr)
		}
	}

	snap := h.Snapshot()
	if snap.Count != n {
		t.Errorf("Snapshot.Count = %d, want %d", snap.Count, n)
	}
	if snap.Min != 1000 || snap.Max != 10_000_000 {
		t.Errorf("Snapshot Min/Max = %d/%d, want 1000/10000000", snap.Min, snap.Max)
	}
}

func TestHistogram_MergeAndReset(t *testing.T) {
	a := NewHistogram()
	b := NewHistogram()
	for i := int64(1); i <= 1000; i++ {
		a.Record(i * 1000)
		b.Record((1000 + i) * 1000)
	}
	a.Merge(b)
	if a.Count() != 2000 {
		t.Fatalf("merged Count() = %d, want 2000", a.Count())
	}
	if a.Min() != 1000 || a.Max() != 2_000_000 {
		t.Fatalf("merged Min/Max = %d/%d, want 1000/2000000", a.Min(), a.Max())
	}
	p50 := float64(a.Percentile(0.50))
	if math.Abs(p50-1_000_000)/1_000_000 > 0.01 {
		t.Errorf("merged p50 = %.0f, want ~1000000", p50)
	}

	a.Reset()
	if a.Count() != 0 || a.Min() != 0 || a.Max() != 0 || a.Percentile(0.99) != 0 {
		t.Fatalf("Reset did not clear histogram: count=%d min=%d max=%d", a.Count(), a.Min(), a.Max())
	}
}

func TestHistogram_NegativeAndOverflowClamping(t *testing.T) {
	h := NewHistogram()
	h.Record(-500)
	h.Record(1 << 50)
	if h.Count() != 2 {
		t.Fatalf("Count() = %d, want 2", h.Count())
	}
	if h.Min() != 0 {
		t.Errorf("Min() = %d, want 0", h.Min())
	}
	if h.Max() != 1<<50 {
		t.Errorf("Max() = %d, want %d", h.Max(), int64(1<<50))
	}
	if p99 := h.Percentile(0.99); p99 <= 0 {
		t.Errorf("p99 = %d, want > 0", p99)
	}
}
