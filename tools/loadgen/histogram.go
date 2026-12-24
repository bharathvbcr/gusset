package main

import (
	"math"
	"math/bits"
)

// Histogram is a fixed-memory log-linear latency histogram in nanoseconds.
//
// Bucket layout:
//   - Buckets [0, 256): exact 1 ns resolution for latencies 0..255 ns.
//   - Buckets [256, 256 + 35*128): 35 power-of-2 decades covering [2^8, 2^43) ns
//     (~256 ns to ~8796 seconds), each subdivided into 128 linear sub-buckets
//     (7 bits of precision, guaranteeing < 0.8% relative error).
//   - Bucket [4736]: overflow bucket for latencies >= 2^43 ns.
//
// Total fixed size is ~38 KiB regardless of how many billions of samples are
// recorded during a multi-hour soak run.
const (
	histSubBucketBits = 7
	histSubBuckets    = 1 << histSubBucketBits // 128
	histExactLimit    = 2 * histSubBuckets     // 256
	histMaxDecades    = 35                     // covers 2^8 .. 2^43 - 1 ns (~2.4 hours)
	histOverflowIdx   = histExactLimit + histMaxDecades*histSubBuckets
	histTotalBuckets  = histOverflowIdx + 1
)

// Histogram records non-negative nanosecond latency samples in fixed memory.
type Histogram struct {
	buckets [histTotalBuckets]uint64
	count   uint64
	sum     float64
	minVal  int64
	maxVal  int64
}

// NewHistogram returns an empty fixed-memory Histogram.
func NewHistogram() *Histogram {
	return &Histogram{minVal: math.MaxInt64}
}

// Record adds a single latency sample in nanoseconds. Negative values are
// clamped to 0.
func (h *Histogram) Record(ns int64) {
	if ns < 0 {
		ns = 0
	}
	idx := histBucketIndex(uint64(ns))
	h.buckets[idx]++
	h.count++
	h.sum += float64(ns)
	if ns < h.minVal {
		h.minVal = ns
	}
	if ns > h.maxVal {
		h.maxVal = ns
	}
}

// Merge folds all samples from other into h.
func (h *Histogram) Merge(other *Histogram) {
	if other == nil || other.count == 0 {
		return
	}
	for i := range h.buckets {
		h.buckets[i] += other.buckets[i]
	}
	h.count += other.count
	h.sum += other.sum
	if other.minVal < h.minVal {
		h.minVal = other.minVal
	}
	if other.maxVal > h.maxVal {
		h.maxVal = other.maxVal
	}
}

// Reset clears all recorded samples without reallocating.
func (h *Histogram) Reset() {
	clear(h.buckets[:])
	h.count = 0
	h.sum = 0
	h.minVal = math.MaxInt64
	h.maxVal = 0
}

// Count returns the total number of recorded samples.
func (h *Histogram) Count() uint64 {
	return h.count
}

// Min returns the smallest recorded sample in nanoseconds, or 0 if empty.
func (h *Histogram) Min() int64 {
	if h.count == 0 {
		return 0
	}
	return h.minVal
}

// Max returns the largest recorded sample in nanoseconds, or 0 if empty.
func (h *Histogram) Max() int64 {
	if h.count == 0 {
		return 0
	}
	return h.maxVal
}

// Mean returns the arithmetic mean of recorded samples in nanoseconds.
func (h *Histogram) Mean() float64 {
	if h.count == 0 {
		return 0
	}
	return h.sum / float64(h.count)
}

// Percentile returns the estimated latency in nanoseconds at quantile q in [0, 1].
func (h *Histogram) Percentile(q float64) int64 {
	if h.count == 0 {
		return 0
	}
	if q <= 0 {
		return h.minVal
	}
	if q >= 1 {
		return h.maxVal
	}
	target := uint64(math.Ceil(q * float64(h.count)))
	if target == 0 {
		target = 1
	}
	var cumulative uint64
	for idx, c := range h.buckets {
		if c == 0 {
			continue
		}
		cumulative += c
		if cumulative >= target {
			val := histBucketValue(idx)
			if val < h.minVal {
				return h.minVal
			}
			if val > h.maxVal {
				return h.maxVal
			}
			return val
		}
	}
	return h.maxVal
}

// Snapshot returns a LatencySummary with min, mean, p50, p95, p99, p99.9, and max.
func (h *Histogram) Snapshot() LatencySummary {
	if h.count == 0 {
		return LatencySummary{}
	}
	return LatencySummary{
		Count: h.count,
		Min:   h.Min(),
		Mean:  math.Round(h.Mean()*100) / 100,
		P50:   h.Percentile(0.50),
		P95:   h.Percentile(0.95),
		P99:   h.Percentile(0.99),
		P999:  h.Percentile(0.999),
		Max:   h.Max(),
	}
}

func histBucketIndex(v uint64) int {
	if v < histExactLimit {
		return int(v)
	}
	msb := bits.Len64(v) - 1 // msb >= 8
	decade := msb - histSubBucketBits
	if decade > histMaxDecades {
		return histOverflowIdx
	}
	sub := int((v >> decade) & (histSubBuckets - 1))
	return histExactLimit + (decade-1)*histSubBuckets + sub
}

func histBucketValue(idx int) int64 {
	if idx < histExactLimit {
		return int64(idx)
	}
	if idx >= histOverflowIdx {
		return int64(1) << (histSubBucketBits + histMaxDecades + 1)
	}
	rel := idx - histExactLimit
	decade := rel/histSubBuckets + 1
	sub := rel % histSubBuckets
	lo := (uint64(histSubBuckets) + uint64(sub)) << decade
	half := uint64(1) << (decade - 1)
	return int64(lo + half)
}
