package main

import (
	"context"
	"flag"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"ffibench"

	"github.com/bharathvbcr/gusset"
)

type gcSummary struct {
	Type          string         `json:"type"`
	Subcommand    string         `json:"subcommand"`
	Transport     string         `json:"transport"`
	Repetition    int            `json:"repetition"`
	DurationS     float64        `json:"duration_s"`
	Ops           int64          `json:"ops"`
	CallP50NS     int64          `json:"call_p50_ns"`
	CallP99NS     int64          `json:"call_p99_ns"`
	CallP999NS    int64          `json:"call_p999_ns"`
	GC            GCPauseSummary `json:"gc"`
	PeakOSThreads uint64         `json:"peak_os_threads"`
	PeakRSSBytes  uint64         `json:"peak_rss_bytes"`
	RustLiveBytes uint64         `json:"rust_live_bytes"`
}

func runGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	transport := fs.String("transport", "gusset", "transport: gusset, rawcgo, or all")
	duration := fs.Duration("duration", 3*time.Second, "benchmark duration")
	workers := fs.Int("workers", 0, "concurrent worker goroutines (0 = 2 * GOMAXPROCS)")
	allocKB := fs.Int("alloc-kb", 64, "Go heap garbage allocated per call in KiB to drive GC cycles")
	workIters := fs.Uint("work-iters", 100000, "Rust spin iterations per call")
	poolSize := fs.Int("pool-size", 0, "Gusset worker pool size (0 = GOMAXPROCS)")
	count := fs.Int("count", 1, "number of repetitions")
	jsonlPath := fs.String("jsonl", "", "optional path to write JSONL telemetry")
	benchPath := fs.String("benchstat", "", "optional path to write benchstat output (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *transport == "all" {
		return runIsolatedTransports("gc", []string{"gusset", "rawcgo"}, args)
	}
	if *transport != "gusset" && *transport != "rawcgo" {
		return fmt.Errorf("unknown transport %q (want gusset, rawcgo, or all)", *transport)
	}
	if *duration <= 0 {
		return fmt.Errorf("--duration must be > 0")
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
	numWorkers := *workers
	if numWorkers <= 0 {
		numWorkers = runtime.GOMAXPROCS(0) * 2
		if numWorkers < 2 {
			numWorkers = 2
		}
	}

	payload := spinPayload(uint32(*workIters))
	var h *gusset.Handle
	if *transport == "gusset" {
		h, err = gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
		if err != nil {
			return fmt.Errorf("gusset.Open: %w", err)
		}
		defer h.Close()
		if _, err := h.Call(context.Background(), payload); err != nil {
			return fmt.Errorf("warm-up Call: %w", err)
		}
	}

	armName := "BenchmarkAdvGC/Gusset"
	if *transport == "rawcgo" {
		armName = "BenchmarkAdvGC/RawCgo"
	}

	allocBytes := *allocKB * 1024

	for rep := 1; rep <= *count; rep++ {
		runtime.GC()
		gcBefore := readGCMetrics()
		mon := startPeakMonitor(10 * time.Millisecond)
		hist := NewHDRHistogram()
		var ops atomic.Int64
		var errCount atomic.Int64

		ctx, cancel := context.WithTimeout(context.Background(), *duration)
		t0 := time.Now()
		var wg sync.WaitGroup
		for w := 0; w < numWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Retain a tiny ring of Go heap slices to give the GC real live
				// pointers to scan alongside short-lived garbage.
				ring := make([][]byte, 16)
				idx := 0
				for ctx.Err() == nil {
					if allocBytes > 0 {
						buf := make([]byte, allocBytes)
						buf[0] = byte(idx)
						buf[len(buf)-1] = 1
						ring[idx%len(ring)] = buf
						idx++
					}
					opStart := time.Now()
					if *transport == "gusset" {
						if _, err := h.Call(context.Background(), payload); err != nil {
							errCount.Add(1)
							continue
						}
					} else {
						_ = ffibench.Spin(uint64(*workIters))
					}
					hist.Record(time.Since(opStart).Nanoseconds())
					ops.Add(1)
				}
				runtime.KeepAlive(ring)
			}()
		}
		wg.Wait()
		cancel()
		elapsed := time.Since(t0)

		peakThreads, _, peakRSS := mon.Stop()
		gcAfter := readGCMetrics()
		gcSum := diffGCMetrics(gcBefore, gcAfter)
		sum := hist.Summary()
		snap := sampleProcess()

		if errCount.Load() > 0 {
			return fmt.Errorf("encountered %d call errors during gc workload", errCount.Load())
		}

		_ = jw.Write(gcSummary{
			Type:          "summary",
			Subcommand:    "gc",
			Transport:     *transport,
			Repetition:    rep,
			DurationS:     elapsed.Seconds(),
			Ops:           ops.Load(),
			CallP50NS:     sum.P50NS,
			CallP99NS:     sum.P99NS,
			CallP999NS:    sum.P999NS,
			GC:            gcSum,
			PeakOSThreads: peakThreads,
			PeakRSSBytes:  peakRSS,
			RustLiveBytes: snap.RustLiveBytes,
		})

		if err := bw.WriteRow(armName, ops.Load(),
			benchMetric{Value: sum.MeanNS, Unit: "ns/op"},
			benchMetric{Value: float64(sum.P99NS), Unit: "call-p99-ns"},
			benchMetric{Value: float64(gcSum.P99NS), Unit: "gc-pause-p99-ns"},
			benchMetric{Value: float64(gcSum.MaxNS), Unit: "gc-pause-max-ns"},
			benchMetric{Value: float64(gcSum.Cycles), Unit: "gc-cycles"},
			benchMetric{Value: float64(peakThreads), Unit: "peak-threads"},
		); err != nil {
			return err
		}
	}
	return nil
}
