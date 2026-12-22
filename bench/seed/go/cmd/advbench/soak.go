package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset"
)

type soakSample struct {
	Type          string  `json:"type"`
	Subcommand    string  `json:"subcommand"`
	ElapsedS      float64 `json:"elapsed_s"`
	TotalOps      int64   `json:"total_ops"`
	WindowOps     uint64  `json:"window_ops"`
	Errors        int64   `json:"errors"`
	RSSBytes      uint64  `json:"rss_bytes"`
	GoHeapBytes   uint64  `json:"go_heap_bytes"`
	RustLiveBytes uint64  `json:"rust_live_bytes"`
	RustPeakBytes uint64  `json:"rust_peak_bytes"`
	Goroutines    int     `json:"goroutines"`
	OSThreads     uint64  `json:"os_threads"`
	GCCycles      uint64  `json:"gc_cycles"`
	P50NS         int64   `json:"p50_ns"`
	P95NS         int64   `json:"p95_ns"`
	P99NS         int64   `json:"p99_ns"`
	P999NS        int64   `json:"p999_ns"`
}

func mode16Payload(outLen uint32, seed byte) []byte {
	p := make([]byte, 6)
	p[0] = 16
	binary.LittleEndian.PutUint32(p[1:5], outLen)
	p[5] = seed
	return p
}

func runSoak(args []string) error {
	fs := flag.NewFlagSet("soak", flag.ContinueOnError)
	duration := fs.Duration("duration", 10*time.Second, "total soak duration (e.g. 5m, 30m)")
	interval := fs.Duration("interval", 1*time.Second, "JSONL time-series sample interval")
	workers := fs.Int("workers", 8, "concurrent worker goroutines")
	poolSize := fs.Int("pool-size", 4, "Gusset worker pool size")
	maxRSSDriftMiB := fs.Float64("max-rss-drift-mib", 64, "fail if RSS grows more than this MiB past baseline (0 disables)")
	maxLiveDriftMiB := fs.Float64("max-live-drift-mib", 16, "fail if Rust LiveBytes grows more than this MiB past baseline (0 disables)")
	maxP99DriftRatio := fs.Float64("max-p99-drift-ratio", 4.0, "fail if final window p99 exceeds baseline p99 by this ratio (0 disables)")
	count := fs.Int("count", 1, "number of repetitions")
	jsonlPath := fs.String("jsonl", "", "optional path to write streaming JSONL time-series telemetry")
	benchPath := fs.String("benchstat", "", "optional path to write benchstat output (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *duration <= 0 {
		return fmt.Errorf("--duration must be > 0")
	}
	if *interval <= 0 {
		return fmt.Errorf("--interval must be > 0")
	}
	if *workers < 1 {
		return fmt.Errorf("--workers must be >= 1")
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

	for rep := 1; rep <= *count; rep++ {
		h, err := gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
		if err != nil {
			return fmt.Errorf("gusset.Open: %w", err)
		}

		// Double-buffered fixed-size HDR histograms so the sampler can swap and
		// reset without allocating or holding a lock across workers.
		winHist := NewHDRHistogram()
		totalHist := NewHDRHistogram()
		var totalOps, errCount atomic.Int64

		ctx, cancel := context.WithTimeout(context.Background(), *duration)
		t0 := time.Now()

		// Track baseline (2nd sample after warm-up) and final sample in O(1) memory.
		var (
			sampleNum     int
			baseSet       bool
			baseRSS       uint64
			baseLive      uint64
			baseP99       int64
			lastSample    soakSample
			maxRSS        uint64
			maxLive       uint64
			maxGoroutines int
			maxThreads    uint64
		)

		emitSample := func(now time.Time, typ string) {
			wSum := winHist.Summary()
			winHist.Reset()
			snap := sampleProcess()
			sm := soakSample{
				Type:          typ,
				Subcommand:    "soak",
				ElapsedS:      now.Sub(t0).Seconds(),
				TotalOps:      totalOps.Load(),
				WindowOps:     wSum.Count,
				Errors:        errCount.Load(),
				RSSBytes:      snap.RSSBytes,
				GoHeapBytes:   snap.GoHeapBytes,
				RustLiveBytes: snap.RustLiveBytes,
				RustPeakBytes: snap.RustPeakBytes,
				Goroutines:    snap.Goroutines,
				OSThreads:     snap.OSThreads,
				GCCycles:      snap.GCCycles,
				P50NS:         wSum.P50NS,
				P95NS:         wSum.P95NS,
				P99NS:         wSum.P99NS,
				P999NS:        wSum.P999NS,
			}
			_ = jw.Write(sm)
			sampleNum++
			if !baseSet && sampleNum >= 2 && wSum.Count > 0 {
				baseSet = true
				baseRSS = snap.RSSBytes
				baseLive = snap.RustLiveBytes
				baseP99 = wSum.P99NS
			}
			if snap.RSSBytes > maxRSS {
				maxRSS = snap.RSSBytes
			}
			if snap.RustLiveBytes > maxLive {
				maxLive = snap.RustLiveBytes
			}
			if snap.Goroutines > maxGoroutines {
				maxGoroutines = snap.Goroutines
			}
			if snap.OSThreads > maxThreads {
				maxThreads = snap.OSThreads
			}
			lastSample = sm
		}

		stopSampler := make(chan struct{})
		var samplerWG sync.WaitGroup
		samplerWG.Add(1)
		go func() {
			defer samplerWG.Done()
			tk := time.NewTicker(*interval)
			defer tk.Stop()
			for {
				select {
				case <-stopSampler:
					return
				case now := <-tk.C:
					emitSample(now, "sample")
				}
			}
		}()

		var wg sync.WaitGroup
		for w := 0; w < *workers; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(uint64(rep*1000+id+1), 0xdeadbeef))
				inlineBuf := make([]byte, 128)
				for ctx.Err() == nil {
					opStart := time.Now()
					k := rng.IntN(100)
					var opErr error
					switch {
					case k < 55:
						// Inline echo Call
						n := 8 + rng.IntN(len(inlineBuf)-8)
						inlineBuf[0] = 0
						inlineBuf[1] = byte(k)
						_, opErr = h.Call(context.Background(), inlineBuf[:n])
					case k < 80:
						// Large WaitBuffer (zero-copy Rust result)
						sz := uint32(8192 + rng.IntN(16384))
						tk, err := h.Submit(context.Background(), mode16Payload(sz, byte(id)))
						if err != nil {
							opErr = err
						} else {
							buf, err := h.WaitBuffer(context.Background(), tk)
							if err != nil {
								opErr = err
							} else {
								_ = buf.Free()
							}
						}
					case k < 95:
						// Large Wait (Go heap copy path)
						sz := uint32(8192 + rng.IntN(8192))
						tk, err := h.Submit(context.Background(), mode16Payload(sz, byte(id)))
						if err != nil {
							opErr = err
						} else {
							_, opErr = h.Wait(context.Background(), tk)
						}
					default:
						// Short deadline abandon on a 20ms non-cooperative job
						dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
						_, err := h.Call(dctx, []byte{9, 2, 0, 1, 2})
						dcancel()
						if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
							opErr = err
						}
					}
					d := time.Since(opStart).Nanoseconds()
					winHist.Record(d)
					totalHist.Record(d)
					totalOps.Add(1)
					if opErr != nil {
						errCount.Add(1)
					}
				}
			}(w)
		}

		wg.Wait()
		cancel()
		close(stopSampler)
		samplerWG.Wait()

		// Quiesce and close handle cleanly before final telemetry.
		if err := h.Close(); err != nil {
			return fmt.Errorf("soak Close: %w", err)
		}
		runtime.GC()
		finalSnap := sampleProcess()
		tSum := totalHist.Summary()
		elapsed := time.Since(t0)

		_ = jw.Write(soakSample{
			Type:          "summary",
			Subcommand:    "soak",
			ElapsedS:      elapsed.Seconds(),
			TotalOps:      totalOps.Load(),
			WindowOps:     tSum.Count,
			Errors:        errCount.Load(),
			RSSBytes:      finalSnap.RSSBytes,
			GoHeapBytes:   finalSnap.GoHeapBytes,
			RustLiveBytes: finalSnap.RustLiveBytes,
			RustPeakBytes: finalSnap.RustPeakBytes,
			Goroutines:    finalSnap.Goroutines,
			OSThreads:     finalSnap.OSThreads,
			GCCycles:      finalSnap.GCCycles,
			P50NS:         tSum.P50NS,
			P95NS:         tSum.P95NS,
			P99NS:         tSum.P99NS,
			P999NS:        tSum.P999NS,
		})

		rssDriftMiB := 0.0
		liveDriftMiB := 0.0
		p99DriftRatio := 1.0
		if baseSet {
			if lastSample.RSSBytes > baseRSS {
				rssDriftMiB = float64(lastSample.RSSBytes-baseRSS) / (1024 * 1024)
			}
			if lastSample.RustLiveBytes > baseLive {
				liveDriftMiB = float64(lastSample.RustLiveBytes-baseLive) / (1024 * 1024)
			}
			if baseP99 > 0 && lastSample.P99NS > 0 {
				p99DriftRatio = float64(lastSample.P99NS) / float64(baseP99)
			}
		}

		if err := bw.WriteRow("BenchmarkAdvSoak/Gusset", totalOps.Load(),
			benchMetric{Value: tSum.MeanNS, Unit: "ns/op"},
			benchMetric{Value: float64(tSum.P50NS), Unit: "p50-ns/op"},
			benchMetric{Value: float64(tSum.P99NS), Unit: "p99-ns/op"},
			benchMetric{Value: float64(maxRSS) / (1024 * 1024), Unit: "peak-rss-mib"},
			benchMetric{Value: rssDriftMiB, Unit: "rss-drift-mib"},
			benchMetric{Value: float64(finalSnap.RustLiveBytes), Unit: "final-rust-live-B"},
			benchMetric{Value: float64(maxThreads), Unit: "peak-threads"},
			benchMetric{Value: p99DriftRatio, Unit: "p99-drift-ratio"},
		); err != nil {
			return err
		}

		if errCount.Load() > 0 {
			return fmt.Errorf("soak recorded %d unexpected errors", errCount.Load())
		}
		if baseSet && *maxRSSDriftMiB > 0 && rssDriftMiB > *maxRSSDriftMiB {
			return fmt.Errorf("RSS drift %.2f MiB exceeded threshold %.2f MiB", rssDriftMiB, *maxRSSDriftMiB)
		}
		if baseSet && *maxLiveDriftMiB > 0 && liveDriftMiB > *maxLiveDriftMiB {
			return fmt.Errorf("rust live-byte drift %.2f MiB exceeded threshold %.2f MiB", liveDriftMiB, *maxLiveDriftMiB)
		}
		if baseSet && *maxP99DriftRatio > 0 && p99DriftRatio > *maxP99DriftRatio {
			return fmt.Errorf("p99 latency drift ratio %.2fx exceeded threshold %.2fx", p99DriftRatio, *maxP99DriftRatio)
		}
	}
	return nil
}
