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

// BenchmarkAdversarialPanicFirewall measures Rust panic-firewall overhead under
// concurrent load across diagnostic modes 1 (plain panic), 12 (1 MiB string
// panic with payload truncation), and 15 (DropBomb destructor panic). Each
// iteration contends multiple goroutines against a shared handle as a panic
// poisons it, then closes the poisoned handle, opens a fresh handle, and
// verifies recovery with a mode-0 call.
func BenchmarkAdversarialPanicFirewall(b *testing.B) {
	modes := []struct {
		name    string
		payload []byte
	}{
		{name: "Mode1Plain", payload: []byte{1}},
		{name: "Mode12Megabyte", payload: []byte{12}},
		{name: "Mode15DropBomb", payload: []byte{15, 2}},
	}

	ps := poolSize()
	if ps > 4 {
		ps = 4
	}
	conc := ps * 2
	if conc < 8 {
		conc = 8
	}

	for _, tc := range modes {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			healthyPayload := []byte{0, 1, 2, 3}

			h, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("initial Open failed: %v", err)
			}
			defer func() {
				if h != nil {
					_ = h.Close()
				}
			}()

			var panicsCaught atomic.Int64
			var poisonedCalls atomic.Int64
			var totalRecoveryNS int64
			cycleSamples := make([]int64, 0, b.N)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cycleStart := time.Now()
				var wg sync.WaitGroup
				wg.Add(conc)
				for j := 0; j < conc; j++ {
					go func(slot int) {
						defer wg.Done()
						req := healthyPayload
						if slot == 0 {
							req = tc.payload
						}
						_, err := h.Call(ctx, req)
						if err == nil {
							return
						}
						if errors.Is(err, gusset.ErrPanic) {
							panicsCaught.Add(1)
							return
						}
						if errors.Is(err, gusset.ErrPoisoned) {
							poisonedCalls.Add(1)
							return
						}
						b.Errorf("Call unexpected error: %v", err)
					}(j)
				}
				wg.Wait()

				// Probe the poisoned fast-fail path explicitly after contention.
				if _, err := h.Call(ctx, healthyPayload); errors.Is(err, gusset.ErrPoisoned) {
					poisonedCalls.Add(1)
				} else if !errors.Is(err, gusset.ErrPanic) {
					b.Fatalf("expected ErrPoisoned on poisoned handle, got %v", err)
				}

				// Time fresh handle recovery: Close poisoned handle, Open fresh handle,
				// and confirm a mode-0 health check succeeds.
				recStart := time.Now()
				if err := h.Close(); err != nil {
					b.Fatalf("Close poisoned handle failed: %v", err)
				}
				h = nil
				fresh, err := gusset.Open(gusset.WithPoolSize(ps), gusset.WithDiagnosticEngine())
				if err != nil {
					b.Fatalf("recovery Open failed: %v", err)
				}
				h = fresh
				if _, err := h.Call(ctx, healthyPayload); err != nil {
					b.Fatalf("recovery health check failed: %v", err)
				}
				totalRecoveryNS += time.Since(recStart).Nanoseconds()
				cycleSamples = append(cycleSamples, time.Since(cycleStart).Nanoseconds())
			}
			b.StopTimer()

			reportLatencyPercentiles(b, cycleSamples)
			b.ReportMetric(float64(totalRecoveryNS)/float64(b.N), "recovery-ns")
			b.ReportMetric(float64(panicsCaught.Load())/float64(b.N), "panic-caught/op")
			b.ReportMetric(float64(poisonedCalls.Load())/float64(b.N), "poisoned/op")
		})
	}
}
