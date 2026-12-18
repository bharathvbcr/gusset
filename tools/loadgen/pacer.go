package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// ArrivalSchedule selects how open-loop arrivals are spaced in time.
type ArrivalSchedule string

const (
	ScheduleConstant ArrivalSchedule = "constant"
	ScheduleBurst    ArrivalSchedule = "burst"
)

// PacerConfig controls open-loop or closed-loop request generation.
type PacerConfig struct {
	Mode        string          // "open" or "closed"
	Schedule    ArrivalSchedule // "constant" or "burst" (open-loop only)
	RateRPS     float64         // target requests/sec (open-loop)
	BurstSize   int             // simultaneous requests per burst (burst schedule)
	Concurrency int             // worker goroutines (closed-loop)
	MaxInflight int             // max concurrent in-flight requests (open-loop)
	Duration    time.Duration   // total generation window
}

// RequestOutcome classifies one completed request for telemetry accounting.
type RequestOutcome struct {
	LatencyNS        int64
	Succeeded        bool
	Canceled         bool
	DeadlineExceeded bool
	Panic            bool
	Poisoned         bool
	Recovered        bool
	UnexpectedError  bool
	BytesTransferred int64
}

// WorkFunc executes one unit of workload for worker workerID and sequence seq.
// scheduledAt is the intended arrival timestamp (open-loop) or dispatch time
// (closed-loop).
type WorkFunc func(ctx context.Context, workerID int, seq uint64, scheduledAt time.Time) RequestOutcome

// PacerHooks receives live events from the pacer so telemetry can update
// histograms, counters, and queue-depth gauges without retaining raw samples.
type PacerHooks struct {
	OnOutcome func(RequestOutcome)
	OnDrop    func()
	Inflight  *atomic.Int64
	PeakDepth *atomic.Int64
}

func recordPeak(peak *atomic.Int64, val int64) {
	if peak == nil {
		return
	}
	for {
		cur := peak.Load()
		if val <= cur {
			return
		}
		if peak.CompareAndSwap(cur, val) {
			return
		}
	}
}

// RunPacer executes work according to cfg until cfg.Duration elapses or ctx is
// cancelled. In open-loop mode, request latency is measured from the intended
// arrival timestamp (scheduledAt) to completion, capturing queueing + service
// time without coordinated omission.
func RunPacer(ctx context.Context, cfg PacerConfig, work WorkFunc, hooks PacerHooks) {
	if cfg.Mode == "closed" {
		runClosedLoop(ctx, cfg, work, hooks)
		return
	}
	runOpenLoop(ctx, cfg, work, hooks)
}

func runClosedLoop(ctx context.Context, cfg PacerConfig, work WorkFunc, hooks PacerHooks) {
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	runCtx, cancel := context.WithTimeout(ctx, cfg.Duration)
	defer cancel()

	var seq atomic.Uint64
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for w := 0; w < concurrency; w++ {
		workerID := w
		go func() {
			defer wg.Done()
			for runCtx.Err() == nil {
				s := seq.Add(1)
				start := time.Now()
				if hooks.Inflight != nil {
					d := hooks.Inflight.Add(1)
					recordPeak(hooks.PeakDepth, d)
				}
				out := work(runCtx, workerID, s, start)
				if hooks.Inflight != nil {
					hooks.Inflight.Add(-1)
				}
				if out.LatencyNS <= 0 {
					out.LatencyNS = time.Since(start).Nanoseconds()
				}
				if hooks.OnOutcome != nil {
					hooks.OnOutcome(out)
				}
			}
		}()
	}
	wg.Wait()
}

type scheduledReq struct {
	seq         uint64
	scheduledAt time.Time
}

func runOpenLoop(ctx context.Context, cfg PacerConfig, work WorkFunc, hooks PacerHooks) {
	rate := cfg.RateRPS
	if rate <= 0 {
		rate = 100
	}
	maxInflight := cfg.MaxInflight
	if maxInflight < 1 {
		maxInflight = 1024
	}
	burstSize := cfg.BurstSize
	if burstSize < 1 {
		burstSize = 1
	}
	if cfg.Schedule != ScheduleBurst {
		burstSize = 1
	}

	// Worker pool size equals maxInflight (capped to avoid excessive idle
	// goroutines when a small burst/rate is used) so that queued arrivals can
	// immediately enter Gusset's semaphore and wait there while measuring true
	// queueing + service latency.
	workers := maxInflight
	dispatchCh := make(chan scheduledReq, maxInflight)

	// Drain context allows in-flight requests to finish briefly after the
	// generation window ends without leaking goroutines.
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		workerID := w
		go func() {
			defer wg.Done()
			for req := range dispatchCh {
				out := work(workCtx, workerID, req.seq, req.scheduledAt)
				if hooks.Inflight != nil {
					hooks.Inflight.Add(-1)
				}
				// Always measure full queueing + service latency from the
				// intended arrival timestamp to eliminate coordinated omission.
				out.LatencyNS = time.Since(req.scheduledAt).Nanoseconds()
				if hooks.OnOutcome != nil {
					hooks.OnOutcome(out)
				}
			}
		}()
	}

	start := time.Now()
	end := start.Add(cfg.Duration)
	batchInterval := time.Duration(float64(burstSize) * float64(time.Second) / rate)
	if batchInterval <= 0 {
		batchInterval = time.Nanosecond
	}

	var seq uint64
	var batchIdx int64

	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		scheduledAt := start.Add(time.Duration(float64(batchIdx) * float64(burstSize) * float64(time.Second) / rate))
		if !scheduledAt.Before(end) || ctx.Err() != nil {
			break
		}
		if wait := time.Until(scheduledAt); wait > 0 {
			timer.Reset(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				goto done
			}
		}
		for i := 0; i < burstSize; i++ {
			seq++
			if hooks.Inflight != nil {
				cur := hooks.Inflight.Load()
				if cur >= int64(maxInflight) {
					if hooks.OnDrop != nil {
						hooks.OnDrop()
					}
					continue
				}
				d := hooks.Inflight.Add(1)
				recordPeak(hooks.PeakDepth, d)
			}
			select {
			case dispatchCh <- scheduledReq{seq: seq, scheduledAt: scheduledAt}:
			default:
				if hooks.Inflight != nil {
					hooks.Inflight.Add(-1)
				}
				if hooks.OnDrop != nil {
					hooks.OnDrop()
				}
			}
		}
		batchIdx++
	}

done:
	close(dispatchCh)

	// Give in-flight requests a bounded drain window before cancelling workCtx.
	drainDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(drainDone)
	}()

	drainTimer := time.NewTimer(5 * time.Second)
	defer drainTimer.Stop()
	select {
	case <-drainDone:
	case <-drainTimer.C:
		cancelWork()
		<-drainDone
	}
}
