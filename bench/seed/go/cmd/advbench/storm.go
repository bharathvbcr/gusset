package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"ffibench"

	"github.com/bharathvbcr/gusset"
)

type stormEvent struct {
	Type           string  `json:"type"`
	Subcommand     string  `json:"subcommand"`
	Transport      string  `json:"transport"`
	Repetition     int     `json:"repetition"`
	ElapsedS       float64 `json:"elapsed_s"`
	Dispatched     int64   `json:"dispatched"`
	Completed      int64   `json:"completed"`
	TimedOut       int64   `json:"timed_out"`
	InFlight       int64   `json:"in_flight"`
	OSThreads      uint64  `json:"os_threads"`
	Goroutines     int     `json:"goroutines"`
	RSSBytes       uint64  `json:"rss_bytes"`
	RustLiveBytes  uint64  `json:"rust_live_bytes"`
	P50NS          int64   `json:"p50_ns,omitempty"`
	P95NS          int64   `json:"p95_ns,omitempty"`
	P99NS          int64   `json:"p99_ns,omitempty"`
	P999NS         int64   `json:"p999_ns,omitempty"`
	MaxNS          int64   `json:"max_ns,omitempty"`
	PeakOSThreads  uint64  `json:"peak_os_threads,omitempty"`
	PeakGoroutines int64   `json:"peak_goroutines,omitempty"`
	PeakRSSBytes   uint64  `json:"peak_rss_bytes,omitempty"`
}

func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func runStorm(args []string) error {
	fs := flag.NewFlagSet("storm", flag.ContinueOnError)
	transport := fs.String("transport", "gusset", "transport: gusset, rawcgo, or all (runs each in a fresh child process)")
	rate := fs.Float64("rate", 200, "open-loop arrival rate in requests/sec")
	duration := fs.Duration("duration", 3*time.Second, "load generation duration")
	deadline := fs.Duration("deadline", 30*time.Millisecond, "per-request caller deadline")
	slowRate := fs.Float64("slow-rate", 0.25, "fraction of requests that are pathological slow calls [0,1]")
	slowMS := fs.Int("slow-ms", 250, "duration of each pathological slow call in milliseconds (10..2550)")
	fastIters := fs.Uint("fast-iters", 10000, "spin iterations for fast requests")
	poolSize := fs.Int("pool-size", 0, "Gusset worker pool size (0 = GOMAXPROCS)")
	sampleInterval := fs.Duration("sample-interval", 250*time.Millisecond, "JSONL telemetry sample interval")
	count := fs.Int("count", 1, "number of repetitions")
	jsonlPath := fs.String("jsonl", "", "optional path to write streaming JSONL telemetry")
	benchPath := fs.String("benchstat", "", "optional path to write benchstat output (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *transport == "all" {
		return runIsolatedTransports("storm", []string{"gusset", "rawcgo"}, args)
	}
	if *transport != "gusset" && *transport != "rawcgo" {
		return fmt.Errorf("unknown transport %q (want gusset, rawcgo, or all)", *transport)
	}
	if *rate <= 0 {
		return fmt.Errorf("--rate must be > 0")
	}
	if *duration <= 0 {
		return fmt.Errorf("--duration must be > 0")
	}
	if *deadline <= 0 {
		return fmt.Errorf("--deadline must be > 0")
	}
	if *slowMS < 10 || *slowMS > 2550 {
		return fmt.Errorf("--slow-ms must be in [10, 2550] (diagnostic mode 9 unit range)")
	}
	if *slowRate < 0 || *slowRate > 1 {
		return fmt.Errorf("--slow-rate must be in [0, 1]")
	}
	if *count < 1 {
		return fmt.Errorf("--count must be >= 1")
	}

	jw, err := newJSONLWriter(*jsonlPath)
	if err != nil {
		return err
	}
	defer jw.Close()

	bw, err := newBenchWriter(*benchPath)
	if err != nil {
		return err
	}
	defer bw.Close()

	pool := defaultPoolSize(*poolSize)
	slowUnits := byte(*slowMS / 10)
	if slowUnits == 0 {
		slowUnits = 1
	}
	actualSlowMS := uint64(slowUnits) * 10
	fastPayload := spinPayload(uint32(*fastIters))
	slowPayload := []byte{9, slowUnits}

	var h *gusset.Handle
	if *transport == "gusset" {
		h, err = gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
		if err != nil {
			return fmt.Errorf("gusset.Open: %w", err)
		}
		defer h.Close()
		// Warm-up call so workers and ring are live.
		if _, err := h.Call(context.Background(), fastPayload); err != nil {
			return fmt.Errorf("warm-up Call: %w", err)
		}
	}

	armName := "BenchmarkAdvStorm/Gusset"
	if *transport == "rawcgo" {
		armName = "BenchmarkAdvStorm/RawCgo"
	}

	interArrival := time.Duration(float64(time.Second) / *rate)
	if interArrival < time.Microsecond {
		interArrival = time.Microsecond
	}

	for rep := 1; rep <= *count; rep++ {
		hist := NewHDRHistogram()
		var dispatched, completed, timedOut, inFlight atomic.Int64
		rng := rand.New(rand.NewPCG(42, uint64(rep)))

		mon := startPeakMonitor(5 * time.Millisecond)
		t0 := time.Now()
		stopSample := make(chan struct{})
		var sampleWG sync.WaitGroup
		if jw != nil && *sampleInterval > 0 {
			sampleWG.Add(1)
			go func() {
				defer sampleWG.Done()
				tk := time.NewTicker(*sampleInterval)
				defer tk.Stop()
				for {
					select {
					case <-stopSample:
						return
					case now := <-tk.C:
						snap := sampleProcess()
						_ = jw.Write(stormEvent{
							Type:          "sample",
							Subcommand:    "storm",
							Transport:     *transport,
							Repetition:    rep,
							ElapsedS:      now.Sub(t0).Seconds(),
							Dispatched:    dispatched.Load(),
							Completed:     completed.Load(),
							TimedOut:      timedOut.Load(),
							InFlight:      inFlight.Load(),
							OSThreads:     snap.OSThreads,
							Goroutines:    snap.Goroutines,
							RSSBytes:      snap.RSSBytes,
							RustLiveBytes: snap.RustLiveBytes,
						})
					}
				}
			}()
		}

		// Open-loop rate generator: schedule every request's ideal arrival time
		// `sched` up front and pass it into the worker goroutine so caller
		// release latency `time.Since(sched)` is free of coordinated omission.
		endTime := t0.Add(*duration)
		var wg sync.WaitGroup
		const maxInFlight = 4096

		for i := int64(0); ; i++ {
			sched := t0.Add(time.Duration(i) * interArrival)
			if !sched.Before(endTime) {
				break
			}
			if wait := time.Until(sched); wait > 0 {
				time.Sleep(wait)
			}
			isSlow := rng.Float64() < *slowRate

			// Safety valve so an extreme raw-cgo overload cannot crash the harness
			// past Go's 10,000-thread ceiling.
			if inFlight.Load() >= maxInFlight {
				hist.Record(int64(*deadline))
				timedOut.Add(1)
				continue
			}

			dispatched.Add(1)
			inFlight.Add(1)
			wg.Add(1)
			go func(scheduledAt time.Time, slow bool) {
				defer wg.Done()
				defer inFlight.Add(-1)

				if *transport == "gusset" {
					ctx, cancel := context.WithDeadline(context.Background(), scheduledAt.Add(*deadline))
					var payload []byte
					if slow {
						payload = slowPayload
					} else {
						payload = fastPayload
					}
					_, callErr := h.Call(ctx, payload)
					cancel()
					rel := time.Since(scheduledAt)
					hist.Record(rel.Nanoseconds())
					if callErr != nil {
						if errors.Is(callErr, context.DeadlineExceeded) || errors.Is(callErr, context.Canceled) {
							timedOut.Add(1)
						}
					} else {
						completed.Add(1)
					}
				} else {
					// Raw blocking cgo: cannot be cancelled by context.
					if slow {
						_ = ffibench.SleepMS(actualSlowMS)
					} else {
						_ = ffibench.Spin(uint64(*fastIters))
					}
					rel := time.Since(scheduledAt)
					hist.Record(rel.Nanoseconds())
					if rel > *deadline {
						timedOut.Add(1)
					} else {
						completed.Add(1)
					}
				}
			}(sched, isSlow)
		}

		wg.Wait()
		close(stopSample)
		sampleWG.Wait()

		peakThreads, peakGoroutines, peakRSS := mon.Stop()
		sum := hist.Summary()
		snap := sampleProcess()

		_ = jw.Write(stormEvent{
			Type:           "summary",
			Subcommand:     "storm",
			Transport:      *transport,
			Repetition:     rep,
			ElapsedS:       time.Since(t0).Seconds(),
			Dispatched:     dispatched.Load(),
			Completed:      completed.Load(),
			TimedOut:       timedOut.Load(),
			InFlight:       0,
			OSThreads:      snap.OSThreads,
			Goroutines:     snap.Goroutines,
			RSSBytes:       snap.RSSBytes,
			RustLiveBytes:  snap.RustLiveBytes,
			P50NS:          sum.P50NS,
			P95NS:          sum.P95NS,
			P99NS:          sum.P99NS,
			P999NS:         sum.P999NS,
			MaxNS:          sum.MaxNS,
			PeakOSThreads:  peakThreads,
			PeakGoroutines: peakGoroutines,
			PeakRSSBytes:   peakRSS,
		})

		timeoutPct := 0.0
		if d := dispatched.Load(); d > 0 {
			timeoutPct = 100.0 * float64(timedOut.Load()) / float64(d)
		}
		if err := bw.WriteRow(armName, dispatched.Load(),
			benchMetric{Value: sum.MeanNS, Unit: "ns/op"},
			benchMetric{Value: float64(sum.P50NS), Unit: "p50-ns/op"},
			benchMetric{Value: float64(sum.P95NS), Unit: "p95-ns/op"},
			benchMetric{Value: float64(sum.P99NS), Unit: "p99-ns/op"},
			benchMetric{Value: float64(sum.P999NS), Unit: "p999-ns/op"},
			benchMetric{Value: float64(peakThreads), Unit: "peak-threads"},
			benchMetric{Value: float64(peakRSS) / (1024 * 1024), Unit: "peak-rss-mib"},
			benchMetric{Value: timeoutPct, Unit: "timeout-pct"},
		); err != nil {
			return err
		}
	}
	return nil
}
