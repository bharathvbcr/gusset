package bench_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkCoLocatedWakeup measures how late a co-located 200 us sleeper wakes
// beside Gusset call streams at 0 (Idle), 1 (Serial), and 2 (TwoCallers)
// concurrent callers. Run with `-cpu=2,3,4,8` to verify that GOMAXPROCS=2 does
// not starve co-located goroutines and GOMAXPROCS >= 3 stays within idle
// baselines.
func BenchmarkCoLocatedWakeup(b *testing.B) {
	const nap = 200 * time.Microsecond

	runWakeup := func(b *testing.B, callers int) {
		var h *gusset.Handle
		var stop atomic.Bool
		var wg sync.WaitGroup
		var callErr atomic.Pointer[error]

		if callers > 0 {
			var err error
			h, err = gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			payload := []byte{0}
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}

			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !stop.Load() {
						if _, err := h.Call(ctx, payload); err != nil {
							callErr.CompareAndSwap(nil, &err)
							return
						}
					}
				}()
			}
			// Let gomaxprocsRefresh and worker spin settle before timing.
			time.Sleep(15 * time.Millisecond)
		}

		late := make([]int64, b.N)
		b.ResetTimer()
		cpuStart := cpuTimeNs()
		for i := 0; i < b.N; i++ {
			t0 := time.Now()
			time.Sleep(nap)
			d := time.Since(t0) - nap
			if d < 0 {
				d = 0
			}
			late[i] = d.Nanoseconds()
		}
		b.StopTimer()
		reportCPUTime(b, cpuStart)

		if callers > 0 {
			stop.Store(true)
			wg.Wait()
			if errPtr := callErr.Load(); errPtr != nil {
				b.Fatalf("background Call failed: %v", *errPtr)
			}
		}

		if len(late) > 0 {
			slices.Sort(late)
			b.ReportMetric(float64(late[len(late)/2]), "wake-late-p50-ns")
			b.ReportMetric(float64(late[(len(late)*99)/100]), "wake-late-p99-ns")
		}
	}

	b.Run("Idle", func(b *testing.B) { runWakeup(b, 0) })
	b.Run("Serial", func(b *testing.B) { runWakeup(b, 1) })
	b.Run("TwoCallers", func(b *testing.B) { runWakeup(b, 2) })
}
