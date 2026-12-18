package gusset

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// BenchmarkWakeLatency measures p50, p95, and p99 completion latency across
// 10,000 serial idle-to-wake completions and asserts zero lost wakes and zero
// ring overflows.
func BenchmarkWakeLatency(b *testing.B) {
	const samplesPerRun = 10000
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	if h.state.ring.Owner == nil {
		b.Fatal("expected completion ring to be attached")
	}

	ctx := context.Background()
	payload := []byte{0} // diagnostic mode 0: fast echo
	latencies := make([]time.Duration, samplesPerRun)

	b.ResetTimer()
	for run := 0; run < b.N; run++ {
		for i := 0; i < samplesPerRun; i++ {
			start := time.Now()
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("call %d failed: %v", i, err)
			}
			latencies[i] = time.Since(start)
		}
	}
	b.StopTimer()

	overflow := atomic.LoadUint64((*uint64)(unsafe.Add(h.state.ring.Shared, ffi.RingOffOverflow)))
	if overflow != 0 {
		b.Fatalf("ring overflowed %d times; want 0", overflow)
	}

	slices.Sort(latencies)
	p50 := latencies[len(latencies)*50/100]
	p95 := latencies[len(latencies)*95/100]
	p99 := latencies[len(latencies)*99/100]
	b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50-us")
	b.ReportMetric(float64(p95.Nanoseconds())/1e3, "p95-us")
	b.ReportMetric(float64(p99.Nanoseconds())/1e3, "p99-us")
	b.ReportMetric(float64(overflow), "ring-overflow")
}
