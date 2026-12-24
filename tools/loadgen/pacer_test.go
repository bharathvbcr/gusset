package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenLoopPacer_ConstantRateAccuracy(t *testing.T) {
	const (
		targetRate = 200.0
		duration   = 300 * time.Millisecond
	)
	var count atomic.Int64
	var inflight atomic.Int64
	var peak atomic.Int64

	RunPacer(context.Background(), PacerConfig{
		Mode:        "open",
		Schedule:    ScheduleConstant,
		RateRPS:     targetRate,
		MaxInflight: 64,
		Duration:    duration,
	}, func(_ context.Context, _ int, _ uint64, _ time.Time) RequestOutcome {
		count.Add(1)
		return RequestOutcome{Succeeded: true}
	}, PacerHooks{
		Inflight:  &inflight,
		PeakDepth: &peak,
	})

	// Expect ~60 requests (200 * 0.3s), allow generous scheduler tolerance.
	got := count.Load()
	if got < 40 || got > 80 {
		t.Fatalf("constant-rate open-loop dispatched %d requests in %v at %.0f rps (want ~60)", got, duration, targetRate)
	}
	if inflight.Load() != 0 {
		t.Errorf("inflight = %d after pacer returned, want 0", inflight.Load())
	}
}

func TestOpenLoopPacer_CapturesQueueingLatencyWithoutCoordinatedOmission(t *testing.T) {
	// Service capacity: 1 serialized server taking 15ms per request (~66 req/s).
	// Arrival rate: 200 req/s for 200ms (~40 requests).
	// Because arrival rate (200/s) >> service rate (66/s), later requests must
	// queue and record latencies far above the 15ms service time!
	var serverMu sync.Mutex
	var mu sync.Mutex
	hist := NewHistogram()
	var inflight atomic.Int64
	var peak atomic.Int64

	RunPacer(context.Background(), PacerConfig{
		Mode:        "open",
		Schedule:    ScheduleConstant,
		RateRPS:     200,
		MaxInflight: 128,
		Duration:    200 * time.Millisecond,
	}, func(_ context.Context, _ int, _ uint64, _ time.Time) RequestOutcome {
		serverMu.Lock()
		time.Sleep(15 * time.Millisecond)
		serverMu.Unlock()
		return RequestOutcome{Succeeded: true}
	}, PacerHooks{
		OnOutcome: func(out RequestOutcome) {
			mu.Lock()
			hist.Record(out.LatencyNS)
			mu.Unlock()
		},
		Inflight:  &inflight,
		PeakDepth: &peak,
	})

	p99 := time.Duration(hist.Percentile(0.99))
	// With ~30+ requests queued behind a 15ms single server, p99 must easily
	// exceed 100ms (proving queueing delay from scheduledAt is recorded).
	if p99 < 80*time.Millisecond {
		t.Fatalf("p99 = %v, want >= 80ms under 3x oversubscription (coordinated omission check)", p99)
	}
	if peak.Load() < 5 {
		t.Errorf("peak inflight = %d, want >= 5 under oversubscription", peak.Load())
	}
}

func TestOpenLoopPacer_BurstSchedule(t *testing.T) {
	var count atomic.Int64
	var inflight atomic.Int64
	var peak atomic.Int64

	RunPacer(context.Background(), PacerConfig{
		Mode:        "open",
		Schedule:    ScheduleBurst,
		RateRPS:     200,
		BurstSize:   10,
		MaxInflight: 64,
		Duration:    250 * time.Millisecond,
	}, func(_ context.Context, _ int, _ uint64, _ time.Time) RequestOutcome {
		time.Sleep(10 * time.Millisecond)
		count.Add(1)
		return RequestOutcome{Succeeded: true}
	}, PacerHooks{
		Inflight:  &inflight,
		PeakDepth: &peak,
	})

	if count.Load() < 20 {
		t.Fatalf("burst schedule dispatched only %d requests, want >= 20", count.Load())
	}
	if peak.Load() < 5 {
		t.Errorf("burst schedule peak inflight = %d, want >= 5", peak.Load())
	}
}

func TestClosedLoopPacer(t *testing.T) {
	var count atomic.Int64
	var inflight atomic.Int64
	var peak atomic.Int64

	RunPacer(context.Background(), PacerConfig{
		Mode:        "closed",
		Concurrency: 4,
		Duration:    100 * time.Millisecond,
	}, func(_ context.Context, _ int, _ uint64, _ time.Time) RequestOutcome {
		time.Sleep(5 * time.Millisecond)
		count.Add(1)
		return RequestOutcome{Succeeded: true}
	}, PacerHooks{
		Inflight:  &inflight,
		PeakDepth: &peak,
	})

	if count.Load() < 10 {
		t.Fatalf("closed-loop dispatched only %d requests", count.Load())
	}
	if peak.Load() > 4 {
		t.Errorf("closed-loop peak inflight = %d, exceeded concurrency 4", peak.Load())
	}
}
