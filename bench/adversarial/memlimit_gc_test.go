package adversarial_test

import (
	"context"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkAdversarialMemLimitGC measures Go GC interaction with GOMEMLIMIT
// (debug.SetMemoryLimit) and gusset.AdviseMemoryLimit under concurrent Go heap
// allocations and Rust NewBuffer/WaitBuffer churn. Reports p99-gc-pause-ns,
// peak-rss-mib, and rust-live-bytes alongside per-op latency percentiles.
func BenchmarkAdversarialMemLimitGC(b *testing.B) {
	const (
		totalBudget  = 128 << 20 // 128 MiB combined Go+Rust soft budget
		rustBufBytes = 2 << 20   // 2 MiB per Rust round-trip buffer
		goChurnBytes = 512 << 10 // 512 KiB Go heap allocation per op
	)

	ps := poolSize()
	if ps > 4 {
		ps = 4
	}

	modes := []struct {
		name   string
		advise bool
	}{
		{name: "AdviseMemoryLimit", advise: true},
		{name: "StaticMemoryLimit", advise: false},
	}

	for _, tc := range modes {
		b.Run(tc.name, func(b *testing.B) {
			prevLimit := debug.SetMemoryLimit(totalBudget)
			defer debug.SetMemoryLimit(prevLimit)

			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			// Stabilize heap before measurement.
			runtime.GC()

			var peakRSS atomic.Int64
			peakRSS.Store(readRSSKiB())
			stop := make(chan struct{})
			rssSampler := sampleRSS(stop, &peakRSS)

			// Capture GC pauses during the benchmark window.
			var gcMu sync.Mutex
			var gcPauses []int64
			var lastNumGC int64
			var initialGC debug.GCStats
			debug.ReadGCStats(&initialGC)
			lastNumGC = initialGC.NumGC
			benchStart := time.Now()

			var gcWG sync.WaitGroup
			gcWG.Add(1)
			go func() {
				defer gcWG.Done()
				var st debug.GCStats
				st.Pause = make([]time.Duration, 256)
				st.PauseEnd = make([]time.Time, 256)
				for {
					select {
					case <-stop:
						return
					default:
					}
					debug.ReadGCStats(&st)
					if st.NumGC > lastNumGC {
						newCount := int(st.NumGC - lastNumGC)
						if newCount > len(st.Pause) {
							newCount = len(st.Pause)
						}
						gcMu.Lock()
						for k := 0; k < newCount; k++ {
							if k < len(st.PauseEnd) && !st.PauseEnd[k].Before(benchStart) {
								gcPauses = append(gcPauses, st.Pause[k].Nanoseconds())
							}
						}
						gcMu.Unlock()
						lastNumGC = st.NumGC
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()

			ctx := context.Background()
			samples := make([]int64, 0, b.N)
			var peakLiveBytes atomic.Uint64

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				start := time.Now()

				// Concurrent Go heap pressure alongside Rust buffer churn.
				var wg sync.WaitGroup
				wg.Add(2)
				go func(iter int) {
					defer wg.Done()
					buf := make([]byte, goChurnBytes)
					buf[0] = byte(iter)
					buf[len(buf)-1] = byte(iter >> 8)
					runtime.KeepAlive(buf)
				}(i)
				go func(iter int) {
					defer wg.Done()
					inBuf, err := h.NewBuffer(rustBufBytes)
					if err != nil {
						b.Errorf("NewBuffer failed: %v", err)
						return
					}
					if err := fillEcho(inBuf, byte(iter)); err != nil {
						_ = inBuf.Free()
						b.Errorf("Buffer.Write failed: %v", err)
						return
					}

					if tc.advise {
						gusset.AdviseMemoryLimit(totalBudget)
					}
					if live := gusset.Stats().LiveBytes; live > peakLiveBytes.Load() {
						peakLiveBytes.Store(live)
					}

					ticket, err := h.Submit(ctx, inBuf)
					if err != nil {
						_ = inBuf.Free()
						b.Errorf("Submit failed: %v", err)
						return
					}
					outBuf, err := h.WaitBuffer(ctx, ticket)
					if err != nil {
						_ = inBuf.Free()
						b.Errorf("WaitBuffer failed: %v", err)
						return
					}
					if live := gusset.Stats().LiveBytes; live > peakLiveBytes.Load() {
						peakLiveBytes.Store(live)
					}
					_ = outBuf.Free()
					_ = inBuf.Free()
				}(i)
				wg.Wait()

				if tc.advise {
					gusset.AdviseMemoryLimit(totalBudget)
				}
				samples = append(samples, time.Since(start).Nanoseconds())
			}
			b.StopTimer()

			close(stop)
			rssSampler.Wait()
			gcWG.Wait()

			// Final GCStats read to catch any pause that landed right at stop.
			var finalGC debug.GCStats
			finalGC.Pause = make([]time.Duration, 256)
			finalGC.PauseEnd = make([]time.Time, 256)
			debug.ReadGCStats(&finalGC)
			if finalGC.NumGC > lastNumGC {
				newCount := int(finalGC.NumGC - lastNumGC)
				if newCount > len(finalGC.Pause) {
					newCount = len(finalGC.Pause)
				}
				for k := 0; k < newCount; k++ {
					if k < len(finalGC.PauseEnd) && !finalGC.PauseEnd[k].Before(benchStart) {
						gcPauses = append(gcPauses, finalGC.Pause[k].Nanoseconds())
					}
				}
			}

			gcSummary := computePercentiles(gcPauses)
			reportLatencyPercentiles(b, samples)
			b.ReportMetric(gcSummary.p99, "p99-gc-pause-ns")
			b.ReportMetric(float64(peakRSS.Load())/1024.0, "peak-rss-mib")
			b.ReportMetric(float64(peakLiveBytes.Load()), "rust-live-bytes")
		})
	}
}
