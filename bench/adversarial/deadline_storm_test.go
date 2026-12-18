package adversarial_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// BenchmarkAdversarialDeadlineStorm drives concurrent multi-goroutine pools
// with staggered deadlines against cooperative mode 5 (checks ctx.check() every
// 10 ms) and non-cooperative mode 9 (sleeps without checking ctx.check()).
// Reports engine-cancel/op, caller-timeout/op, and per-request tail latency.
func BenchmarkAdversarialDeadlineStorm(b *testing.B) {
	ps := poolSize()
	if ps > 8 {
		ps = 8
	}
	conc := ps * 4
	if conc < 16 {
		conc = 16
	}

	// Cooperative mode 5: 20 iterations * 10ms = 200ms full run, well past the
	// staggered 15ms..45ms deadlines. Submit receives the staggered deadline and
	// Wait uses context.Background(), so admitted jobs cancel inside Rust
	// (engine-cancel/op) while queued jobs that expire before admission time out
	// on the caller side (caller-timeout/op).
	b.Run("CooperativeMode5", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		payload := []byte{5, 20}
		var engineCancels atomic.Int64
		var callerTimeouts atomic.Int64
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
					timeout := time.Duration(15+(slot%7)*5) * time.Millisecond
					ctx, cancel := context.WithTimeout(context.Background(), timeout)
					start := time.Now()
					ticket, err := h.Submit(ctx, payload)
					cancel()
					if err != nil {
						batchLatencies[slot] = time.Since(start).Nanoseconds()
						if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
							callerTimeouts.Add(1)
							return
						}
						b.Errorf("Submit unexpected error: %v", err)
						return
					}
					_, err = h.Wait(context.Background(), ticket)
					batchLatencies[slot] = time.Since(start).Nanoseconds()
					if err == nil {
						return
					}
					var ge *gusset.Error
					if errors.As(err, &ge) && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
						engineCancels.Add(1)
						return
					}
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						callerTimeouts.Add(1)
						return
					}
					b.Errorf("Wait unexpected error: %v", err)
				}(j)
			}
			wg.Wait()
			samples = append(samples, batchLatencies...)
		}
		b.StopTimer()

		totalCalls := float64(b.N * conc)
		reportLatencyPercentiles(b, samples)
		b.ReportMetric(float64(engineCancels.Load())/totalCalls, "engine-cancel/op")
		b.ReportMetric(float64(callerTimeouts.Load())/totalCalls, "caller-timeout/op")
	})

	// Non-cooperative mode 9: 4 * 10ms = 40ms sleep with no ctx.check(). Callers
	// pass staggered 10ms..25ms deadlines to h.Call, exercising Go-side timeout,
	// cancellation signaling, and abandoned-ticket reclamation under contention.
	b.Run("NonCooperativeMode9", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		payload := []byte{9, 4}
		var engineCancels atomic.Int64
		var callerTimeouts atomic.Int64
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
					timeout := time.Duration(10+(slot%4)*5) * time.Millisecond
					ctx, cancel := context.WithTimeout(context.Background(), timeout)
					defer cancel()
					start := time.Now()
					_, err := h.Call(ctx, payload)
					batchLatencies[slot] = time.Since(start).Nanoseconds()
					if err == nil {
						return
					}
					var ge *gusset.Error
					if errors.As(err, &ge) && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
						engineCancels.Add(1)
						return
					}
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						callerTimeouts.Add(1)
						return
					}
					b.Errorf("Call unexpected error: %v", err)
				}(j)
			}
			wg.Wait()
			samples = append(samples, batchLatencies...)
		}
		b.StopTimer()

		totalCalls := float64(b.N * conc)
		reportLatencyPercentiles(b, samples)
		b.ReportMetric(float64(engineCancels.Load())/totalCalls, "engine-cancel/op")
		b.ReportMetric(float64(callerTimeouts.Load())/totalCalls, "caller-timeout/op")
	})
}
