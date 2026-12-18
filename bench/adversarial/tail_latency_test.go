package adversarial_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkAdversarialTailLatency measures per-request queueing and tail latency
// percentiles (p50, p95, p99, p99.9) under heavy oversubscription: C concurrent
// callers (64 to 2048) sharing a pool sized to GOMAXPROCS running fixed CPU work
// via diagnostic mode 11.
func BenchmarkAdversarialTailLatency(b *testing.B) {
	const spinIters = 100_000
	concurrencies := []int{64, 256, 512, 2048}

	for _, conc := range concurrencies {
		b.Run(fmt.Sprintf("conc%d", conc), func(b *testing.B) {
			ps := poolSize()
			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			ctx := context.Background()
			payload := spinPayload(spinIters)
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call failed: %v", err)
			}

			baseThreads := gusset.Threads()
			var peakThreads atomic.Int64
			peakThreads.Store(baseThreads)
			stop := make(chan struct{})
			sampler := sampleThreads(stop, &peakThreads)

			samples := make([]int64, 0, b.N*conc)
			batchLatencies := make([]int64, conc)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				wg.Add(conc)
				for j := 0; j < conc; j++ {
					go func(slot int) {
						defer wg.Done()
						start := time.Now()
						if _, err := h.Call(ctx, payload); err != nil {
							b.Errorf("Call failed: %v", err)
							return
						}
						batchLatencies[slot] = time.Since(start).Nanoseconds()
					}(j)
				}
				wg.Wait()
				samples = append(samples, batchLatencies...)
			}
			b.StopTimer()

			close(stop)
			sampler.Wait()

			reportLatencyPercentiles(b, samples)
			b.ReportMetric(float64(conc), "concurrency")
			b.ReportMetric(float64(peakThreads.Load()), "peak-threads")
		})
	}
}
