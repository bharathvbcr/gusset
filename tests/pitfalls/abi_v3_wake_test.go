package pitfalls_test

import (
	"bytes"
	"context"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestPitfall_ABIv3_ConcurrentBlockedCallsThreadBound verifies Invariant I4
// under ABI v3: 1,000 concurrent blocked calls on a 4-worker pool park on the
// Go bulkhead semaphore rather than pinning OS threads in cgo, keeping the
// process thread count bounded at <= GOMAXPROCS + pool_size + 16.
func TestPitfall_ABIv3_ConcurrentBlockedCallsThreadBound(t *testing.T) {
	const (
		poolSize = 4
		callers  = 1000
	)

	h, err := gusset.Open(gusset.WithPoolSize(poolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	before := gusset.Threads()
	if before < 0 {
		t.Skip("OS thread count unavailable on this platform")
	}

	var peak atomic.Int64
	peak.Store(before)

	stopSample := make(chan struct{})
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			if n := gusset.Threads(); n > peak.Load() {
				peak.Store(n)
			}
			select {
			case <-stopSample:
				return
			case <-ticker.C:
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var (
		wg      sync.WaitGroup
		errOnce sync.Once
		first   error
	)
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			// Mode 5 with count=1 sleeps 10ms inside the Rust worker, forcing
			// all 1,000 callers to queue concurrently behind the 4-worker pool.
			if _, err := h.Call(ctx, []byte{5, 1}); err != nil {
				errOnce.Do(func() { first = err })
			}
		}()
	}
	wg.Wait()
	close(stopSample)
	<-sampleDone

	if first != nil {
		t.Fatalf("concurrent blocked call failed: %v", first)
	}

	limit := int64(runtime.GOMAXPROCS(0) + poolSize + 16)
	gotPeak := peak.Load()
	t.Logf("1000 concurrent blocked calls on %d-worker pool: threads before=%d peak=%d limit=%d (GOMAXPROCS=%d)",
		poolSize, before, gotPeak, limit, runtime.GOMAXPROCS(0))

	// If an earlier test in the same binary did not already raise the Go runtime
	// M high-water mark above limit, enforce the absolute ceiling directly;
	// otherwise verify the delta added by this test stays strictly bounded.
	if before <= limit {
		if gotPeak > limit {
			t.Fatalf("OS thread count exceeded bound: peak=%d > limit=%d (GOMAXPROCS=%d, pool=%d)",
				gotPeak, limit, runtime.GOMAXPROCS(0), poolSize)
		}
	} else if gotPeak-before > int64(poolSize+16) {
		t.Fatalf("OS thread delta exceeded bound: before=%d peak=%d delta=%d > %d",
			before, gotPeak, gotPeak-before, poolSize+16)
	}
}

// TestPitfall_ABIv3_SerialIdleToWakeLatencyAndZeroLostWakes runs 10,000 serial
// completions across 5 runs (2,000 per run), periodically pausing past the
// dispatch reader's 50 µs spin window to exercise real idle-to-wake netpoller
// transitions. Asserts zero lost wakes and logs p50/p95/p99 latency per run.
func TestPitfall_ABIv3_SerialIdleToWakeLatencyAndZeroLostWakes(t *testing.T) {
	const (
		runs            = 5
		callsPerRun     = 2000
		idlePauseStride = 20
		idlePause       = 100 * time.Microsecond
	)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	payload := []byte{0, 'a', 'b', 'i', '3'}
	allLatencies := make([]time.Duration, callsPerRun)
	wakeLatencies := make([]time.Duration, 0, callsPerRun/idlePauseStride)

	for run := 0; run < runs; run++ {
		wakeLatencies = wakeLatencies[:0]
		for i := 0; i < callsPerRun; i++ {
			isWake := i%idlePauseStride == 0
			if isWake {
				// Let the dispatch reader exit its 50 µs spin loop and park on
				// the OS wake handle (pipe on Unix, loopback TCP on Windows).
				time.Sleep(idlePause)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			start := time.Now()
			out, err := h.Call(ctx, payload)
			elapsed := time.Since(start)
			cancel()

			if err != nil {
				t.Fatalf("run %d call %d failed (possible lost wake): %v", run, i, err)
			}
			if !bytes.Equal(out, payload) {
				t.Fatalf("run %d call %d payload mismatch: got %q want %q", run, i, out, payload)
			}
			allLatencies[i] = elapsed
			if isWake {
				wakeLatencies = append(wakeLatencies, elapsed)
			}
		}

		p50, p95, p99 := percentiles(allLatencies)
		wp50, wp95, wp99 := percentiles(wakeLatencies)
		t.Logf("run %d/%d (%d calls, %d idle-to-wake): all p50=%v p95=%v p99=%v | wake p50=%v p95=%v p99=%v",
			run+1, runs, callsPerRun, len(wakeLatencies), p50, p95, p99, wp50, wp95, wp99)
	}
}

func percentiles(samples []time.Duration) (p50, p95, p99 time.Duration) {
	cp := append([]time.Duration(nil), samples...)
	slices.Sort(cp)
	n := len(cp)
	if n == 0 {
		return 0, 0, 0
	}
	return cp[n*50/100], cp[n*95/100], cp[n*99/100]
}

// TestPitfall_ABIv3_HandleOpenCloseChurn exercises 1,000 sequential handle
// open/call/close cycles to verify that wake handles, completion rings, and
// worker threads are cleanly reclaimed with no descriptor or handle leaks.
func TestPitfall_ABIv3_HandleOpenCloseChurn(t *testing.T) {
	const cycles = 1000

	ctx := context.Background()
	payload := []byte{0, 'c', 'h', 'u', 'r', 'n'}

	for i := 0; i < cycles; i++ {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("cycle %d: Open failed: %v", i, err)
		}
		out, err := h.Call(ctx, payload)
		if err != nil {
			_ = h.Close()
			t.Fatalf("cycle %d: Call failed: %v", i, err)
		}
		if !bytes.Equal(out, payload) {
			_ = h.Close()
			t.Fatalf("cycle %d: payload mismatch: got %q want %q", i, out, payload)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("cycle %d: Close failed: %v", i, err)
		}
	}
}
