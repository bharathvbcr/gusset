package main

import (
	"math"
	"math/bits"
	"sync"
)

// HDRHistogram is a fixed-memory, allocation-free logarithmic-linear latency
// histogram inspired by HdrHistogram. It tracks integer nanosecond values in
// [0, maxTrackableNS] with 3 significant digits of precision (subBucketBits=10,
// i.e. <= 0.1% relative quantization error across the entire dynamic range).
//
// Memory footprint is fixed at ~256 KiB per instance, making it safe for
// multi-hour soak runs without any heap growth.
type HDRHistogram struct {
	mu      sync.Mutex
	counts  []uint64
	total   uint64
	minVal  int64
	maxVal  int64
	sumVal  float64
	dropped uint64
}

const (
	hdrSubBucketHalfBits = 10
	hdrSubBucketHalf     = 1 << hdrSubBucketHalfBits // 1024
	hdrSubBucketCount    = 2 * hdrSubBucketHalf      // 2048
	hdrSubBucketMask     = hdrSubBucketCount - 1
	// 28 buckets cover up to 2^(27+11) ns = 2^38 ns ~= 274.8 seconds.
	hdrBucketCount = 28
	hdrTotalSlots  = (hdrBucketCount + 1) * hdrSubBucketHalf
	hdrMaxValueNS  = int64(1) << (hdrBucketCount + hdrSubBucketHalfBits)
)

// NewHDRHistogram allocates a fixed-size HDR histogram.
func NewHDRHistogram() *HDRHistogram {
	return &HDRHistogram{
		counts: make([]uint64, hdrTotalSlots),
		minVal: math.MaxInt64,
	}
}

// Reset clears all recorded counts without allocating.
func (h *HDRHistogram) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.counts)
	h.total = 0
	h.minVal = math.MaxInt64
	h.maxVal = 0
	h.sumVal = 0
	h.dropped = 0
}

// Record records a single latency sample in nanoseconds.
func (h *HDRHistogram) Record(ns int64) {
	if ns < 0 {
		ns = 0
	}
	if ns >= hdrMaxValueNS {
		ns = hdrMaxValueNS - 1
	}
	idx := hdrIndex(uint64(ns))

	h.mu.Lock()
	h.counts[idx]++
	h.total++
	if ns < h.minVal {
		h.minVal = ns
	}
	if ns > h.maxVal {
		h.maxVal = ns
	}
	h.sumVal += float64(ns)
	h.mu.Unlock()
}

// Merge adds all counts from other into h.
func (h *HDRHistogram) Merge(other *HDRHistogram) {
	if other == nil {
		return
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	if other.total == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, c := range other.counts {
		h.counts[i] += c
	}
	h.total += other.total
	if other.minVal < h.minVal {
		h.minVal = other.minVal
	}
	if other.maxVal > h.maxVal {
		h.maxVal = other.maxVal
	}
	h.sumVal += other.sumVal
	h.dropped += other.dropped
}

// HDRSummary holds quantile summaries in nanoseconds.
type HDRSummary struct {
	Count  uint64  `json:"count"`
	MinNS  int64   `json:"min_ns"`
	P50NS  int64   `json:"p50_ns"`
	P95NS  int64   `json:"p95_ns"`
	P99NS  int64   `json:"p99_ns"`
	P999NS int64   `json:"p999_ns"`
	MaxNS  int64   `json:"max_ns"`
	MeanNS float64 `json:"mean_ns"`
}

// Summary returns the current quantile snapshot.
func (h *HDRHistogram) Summary() HDRSummary {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.total == 0 {
		return HDRSummary{}
	}
	return HDRSummary{
		Count:  h.total,
		MinNS:  h.minVal,
		P50NS:  h.percentileLocked(50.0),
		P95NS:  h.percentileLocked(95.0),
		P99NS:  h.percentileLocked(99.0),
		P999NS: h.percentileLocked(99.9),
		MaxNS:  h.maxVal,
		MeanNS: h.sumVal / float64(h.total),
	}
}

// Percentile returns the value at percentile p in [0, 100], in nanoseconds.
func (h *HDRHistogram) Percentile(p float64) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.percentileLocked(p)
}

func (h *HDRHistogram) percentileLocked(p float64) int64 {
	if h.total == 0 {
		return 0
	}
	if p <= 0 {
		return h.minVal
	}
	if p >= 100 {
		return h.maxVal
	}
	target := uint64(math.Ceil((p / 100.0) * float64(h.total)))
	if target < 1 {
		target = 1
	}
	var seen uint64
	for idx, c := range h.counts {
		if c == 0 {
			continue
		}
		seen += c
		if seen >= target {
			val := hdrValue(idx)
			if val > h.maxVal {
				return h.maxVal
			}
			if val < h.minVal {
				return h.minVal
			}
			return val
		}
	}
	return h.maxVal
}

func hdrIndex(v uint64) int {
	if v < hdrSubBucketCount {
		return int(v)
	}
	// Find bucket such that v fits in [2^(bucket+10), 2^(bucket+11)).
	msb := 63 - bits.LeadingZeros64(v)
	bucket := msb - hdrSubBucketHalfBits
	if bucket >= hdrBucketCount {
		bucket = hdrBucketCount - 1
	}
	sub := int(v >> uint(bucket))
	idx := (bucket+1)*hdrSubBucketHalf + (sub - hdrSubBucketHalf)
	if idx >= hdrTotalSlots {
		idx = hdrTotalSlots - 1
	}
	return idx
}

func hdrValue(idx int) int64 {
	if idx < hdrSubBucketCount {
		return int64(idx)
	}
	bucket := (idx / hdrSubBucketHalf) - 1
	sub := (idx % hdrSubBucketHalf) + hdrSubBucketHalf
	// Return midpoint of the bucket interval for balanced accuracy.
	low := uint64(sub) << uint(bucket)
	step := uint64(1) << uint(bucket)
	return int64(low + step/2)
}
