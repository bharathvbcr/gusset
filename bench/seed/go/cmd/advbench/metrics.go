package main

import (
	"math"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset"
)

// ProcessSnapshot captures point-in-time runtime, OS, and Rust allocator telemetry.
type ProcessSnapshot struct {
	OSThreads      uint64 `json:"os_threads"`
	Goroutines     int    `json:"goroutines"`
	RSSBytes       uint64 `json:"rss_bytes"`
	GoHeapBytes    uint64 `json:"go_heap_bytes"`
	RustLiveBytes  uint64 `json:"rust_live_bytes"`
	RustPeakBytes  uint64 `json:"rust_peak_bytes"`
	RustAllocCount uint64 `json:"rust_alloc_count"`
	GCCycles       uint64 `json:"gc_cycles"`
}

// GCPauseSummary summarizes GC STW pauses from runtime/metrics /gc/pauses:seconds.
type GCPauseSummary struct {
	Cycles uint64 `json:"gc_cycles"`
	Count  uint64 `json:"pause_count"`
	P50NS  int64  `json:"p50_ns"`
	P95NS  int64  `json:"p95_ns"`
	P99NS  int64  `json:"p99_ns"`
	MaxNS  int64  `json:"max_ns"`
}

// sampleProcess reads runtime/metrics, RSS, and gusset.Stats().
func sampleProcess() ProcessSnapshot {
	samples := []metrics.Sample{
		{Name: "/sched/threads/total:threads"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)

	var threads, heapBytes, gcCycles uint64
	if samples[0].Value.Kind() == metrics.KindUint64 {
		threads = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		heapBytes = samples[1].Value.Uint64()
	}
	if samples[2].Value.Kind() == metrics.KindUint64 {
		gcCycles = samples[2].Value.Uint64()
	}
	st := gusset.Stats()
	return ProcessSnapshot{
		OSThreads:      threads,
		Goroutines:     runtime.NumGoroutine(),
		RSSBytes:       readRSSBytes(),
		GoHeapBytes:    heapBytes,
		RustLiveBytes:  st.LiveBytes,
		RustPeakBytes:  st.PeakBytes,
		RustAllocCount: st.AllocCount,
		GCCycles:       gcCycles,
	}
}

// gcMetricsSnapshot captures raw /gc/pauses:seconds histogram and cycle counter
// so a delta can be computed across a benchmark window.
type gcMetricsSnapshot struct {
	cycles  uint64
	buckets []float64
	counts  []uint64
}

func readGCMetrics() gcMetricsSnapshot {
	samples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/pauses:seconds"},
	}
	metrics.Read(samples)
	var out gcMetricsSnapshot
	if samples[0].Value.Kind() == metrics.KindUint64 {
		out.cycles = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindFloat64Histogram {
		h := samples[1].Value.Float64Histogram()
		out.buckets = append([]float64(nil), h.Buckets...)
		out.counts = append([]uint64(nil), h.Counts...)
	}
	return out
}

func diffGCMetrics(before, after gcMetricsSnapshot) GCPauseSummary {
	res := GCPauseSummary{}
	if after.cycles >= before.cycles {
		res.Cycles = after.cycles - before.cycles
	}
	if len(after.counts) == 0 || len(after.buckets) < 2 {
		return res
	}
	delta := make([]uint64, len(after.counts))
	var total uint64
	for i := range after.counts {
		var prev uint64
		if i < len(before.counts) {
			prev = before.counts[i]
		}
		if after.counts[i] >= prev {
			delta[i] = after.counts[i] - prev
			total += delta[i]
		}
	}
	res.Count = total
	if total == 0 {
		return res
	}
	quantile := func(p float64) int64 {
		target := uint64(math.Ceil((p / 100.0) * float64(total)))
		if target < 1 {
			target = 1
		}
		var seen uint64
		for i, c := range delta {
			if c == 0 {
				continue
			}
			seen += c
			if seen >= target {
				hi := after.buckets[i+1]
				if math.IsInf(hi, 1) || math.IsNaN(hi) {
					hi = after.buckets[i]
				}
				return int64(hi * 1e9)
			}
		}
		return 0
	}
	res.P50NS = quantile(50.0)
	res.P95NS = quantile(95.0)
	res.P99NS = quantile(99.0)
	res.MaxNS = quantile(100.0)
	return res
}

// peakMonitor polls OS threads, goroutines, and RSS in the background to
// capture high-water marks during a workload.
type peakMonitor struct {
	peakThreads    atomic.Uint64
	peakGoroutines atomic.Int64
	peakRSS        atomic.Uint64
	stop           chan struct{}
	wg             sync.WaitGroup
}

func startPeakMonitor(interval time.Duration) *peakMonitor {
	if interval <= 0 {
		interval = 10 * time.Millisecond
	}
	m := &peakMonitor{stop: make(chan struct{})}
	m.recordOnce()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-tk.C:
				m.recordOnce()
			}
		}
	}()
	return m
}

func (m *peakMonitor) recordOnce() {
	snap := sampleProcess()
	for {
		cur := m.peakThreads.Load()
		if snap.OSThreads <= cur || m.peakThreads.CompareAndSwap(cur, snap.OSThreads) {
			break
		}
	}
	g := int64(snap.Goroutines)
	for {
		cur := m.peakGoroutines.Load()
		if g <= cur || m.peakGoroutines.CompareAndSwap(cur, g) {
			break
		}
	}
	for {
		cur := m.peakRSS.Load()
		if snap.RSSBytes <= cur || m.peakRSS.CompareAndSwap(cur, snap.RSSBytes) {
			break
		}
	}
}

func (m *peakMonitor) Stop() (peakThreads uint64, peakGoroutines int64, peakRSS uint64) {
	close(m.stop)
	m.wg.Wait()
	m.recordOnce()
	return m.peakThreads.Load(), m.peakGoroutines.Load(), m.peakRSS.Load()
}
