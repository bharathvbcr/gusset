package gusset

import (
	"context"
	"runtime"
	"runtime/metrics"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// TestThreadCap_ThousandConcurrentBlockedCalls verifies invariant I4:
// 1,000 concurrent blocked calls on a 4-worker handle must keep peak OS
// threads bounded at <= GOMAXPROCS + pool_size + 16 with zero ring overflows.
func TestThreadCap_ThousandConcurrentBlockedCalls(t *testing.T) {
	const (
		poolSize = 4
		callers  = 1000
	)

	h, err := Open(WithPoolSize(poolSize), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	var peakThreads atomic.Int64
	sampleOnce := func() (int64, bool) {
		s := []metrics.Sample{{Name: "/sched/threads/total:threads"}}
		metrics.Read(s)
		if s[0].Value.Kind() != metrics.KindUint64 {
			return 0, false
		}
		v := int64(s[0].Value.Uint64())
		for {
			cur := peakThreads.Load()
			if v <= cur || peakThreads.CompareAndSwap(cur, v) {
				break
			}
		}
		return v, true
	}
	baseline, ok := sampleOnce()
	if !ok {
		t.Skip("/sched/threads/total:threads is not available in this Go runtime")
	}

	stopSample := make(chan struct{})
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSample:
				return
			case <-ticker.C:
				sampleOnce()
			}
		}
	}()

	// Mode 5 with 1 iteration sleeps 10 ms on the worker thread so all 1,000
	// goroutines pile up concurrently behind the 4-worker semaphore.
	payload := []byte{5, 1}
	ctx := context.Background()
	var wg sync.WaitGroup
	var errCount atomic.Int64
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			if _, callErr := h.Call(ctx, payload); callErr != nil {
				errCount.Add(1)
			}
		}()
	}
	wg.Wait()
	close(stopSample)
	<-sampleDone
	sampleOnce()

	if errs := errCount.Load(); errs != 0 {
		t.Fatalf("%d of %d concurrent calls failed", errs, callers)
	}
	if h.state.ring.Owner != nil {
		ov := atomic.LoadUint64((*uint64)(unsafe.Add(h.state.ring.Shared, ffi.RingOffOverflow)))
		if ov != 0 {
			t.Fatalf("ring overflowed %d times under %d concurrent callers", ov, callers)
		}
	}

	// Go never destroys an OS thread (M), so threads created by earlier tests in
	// the same binary remain in baseline; bound growth above baseline.
	limit := baseline + int64(runtime.GOMAXPROCS(0)+poolSize+16)
	peak := peakThreads.Load()
	t.Logf("1,000 concurrent blocked calls on %d-worker handle: baseline=%d peak=%d (limit <= %d, GOMAXPROCS=%d)",
		poolSize, baseline, peak, limit, runtime.GOMAXPROCS(0))
	if peak > limit {
		t.Fatalf("peak OS threads %d exceeds limit %d (baseline=%d + GOMAXPROCS=%d + pool_size=%d + 16)",
			peak, limit, baseline, runtime.GOMAXPROCS(0), poolSize)
	}
}

// BenchmarkWakeLatency_SerialIdleToWake measures serial completion wake
// latency (run with -benchtime=10000x -count=5) and reports p50/p95/p99
// nanoseconds per completion while asserting zero lost wakes and zero ring
// overflows.
func BenchmarkWakeLatency_SerialIdleToWake(b *testing.B) {
	h, err := Open(WithPoolSize(4), WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			b.Errorf("Close: %v", err)
		}
	}()

	ctx := context.Background()
	payload := []byte{0}
	// Warm up worker pool and drain goroutine.
	if _, err := h.Call(ctx, payload); err != nil {
		b.Fatalf("warmup Call: %v", err)
	}

	latencies := make([]int64, b.N)
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		res, err := h.Call(ctx, payload)
		latencies[i] = time.Since(start).Nanoseconds()
		if err != nil {
			b.Fatalf("Call %d failed: %v", i, err)
		}
		if len(res) != 1 || res[0] != 0 {
			b.Fatalf("Call %d unexpected result %v", i, res)
		}
	}
	b.StopTimer()

	if h.state.ring.Owner != nil {
		ov := atomic.LoadUint64((*uint64)(unsafe.Add(h.state.ring.Shared, ffi.RingOffOverflow)))
		if ov != 0 {
			b.Fatalf("ring overflowed %d times during serial wake benchmark", ov)
		}
	}

	if len(latencies) > 0 {
		slices.Sort(latencies)
		pct := func(p float64) float64 {
			idx := int(float64(len(latencies)-1) * p)
			return float64(latencies[idx])
		}
		b.ReportMetric(pct(0.50), "p50-ns/op")
		b.ReportMetric(pct(0.95), "p95-ns/op")
		b.ReportMetric(pct(0.99), "p99-ns/op")
	}
}
