package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"time"

	"ffibench"

	"github.com/bharathvbcr/gusset"
)

type panicSummary struct {
	Type          string  `json:"type"`
	Subcommand    string  `json:"subcommand"`
	Transport     string  `json:"transport"`
	Repetition    int     `json:"repetition"`
	Ops           int     `json:"ops"`
	PanicRate     float64 `json:"panic_rate"`
	PanicsCaught  int     `json:"panics_caught"`
	Reopens       int     `json:"reopens"`
	NormalP50NS   int64   `json:"normal_p50_ns"`
	NormalP99NS   int64   `json:"normal_p99_ns"`
	PanicP50NS    int64   `json:"panic_p50_ns"`
	PanicP99NS    int64   `json:"panic_p99_ns"`
	OverallNSOp   float64 `json:"overall_ns_op"`
	OSThreads     uint64  `json:"os_threads"`
	Goroutines    int     `json:"goroutines"`
	RustLiveBytes uint64  `json:"rust_live_bytes"`
}

func runPanic(args []string) error {
	fs := flag.NewFlagSet("panic", flag.ContinueOnError)
	transport := fs.String("transport", "gusset", "transport: gusset, rawcgo, or all")
	panicRate := fs.Float64("panic-rate", 0.05, "fraction of calls that inject a Rust panic [0,1]")
	ops := fs.Int("ops", 500, "total operations per repetition")
	poolSize := fs.Int("pool-size", 4, "Gusset worker pool size")
	count := fs.Int("count", 1, "number of repetitions")
	jsonlPath := fs.String("jsonl", "", "optional path to write JSONL telemetry")
	benchPath := fs.String("benchstat", "", "optional path to write benchstat output (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *transport == "all" {
		return runIsolatedTransports("panic", []string{"gusset", "rawcgo"}, args)
	}
	if *transport != "gusset" && *transport != "rawcgo" {
		return fmt.Errorf("unknown transport %q (want gusset, rawcgo, or all)", *transport)
	}
	if *panicRate < 0 || *panicRate > 1 {
		return fmt.Errorf("--panic-rate must be in [0, 1]")
	}
	if *ops < 1 {
		return fmt.Errorf("--ops must be >= 1")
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
	armName := "BenchmarkAdvPanic/Gusset"
	if *transport == "rawcgo" {
		armName = "BenchmarkAdvPanic/RawCgo"
	}

	for rep := 1; rep <= *count; rep++ {
		normalHist := NewHDRHistogram()
		panicHist := NewHDRHistogram()
		rng := rand.New(rand.NewPCG(99, uint64(rep)))
		panicsCaught := 0
		reopens := 0

		var h *gusset.Handle
		if *transport == "gusset" {
			h, err = gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
			if err != nil {
				return fmt.Errorf("gusset.Open: %w", err)
			}
		}

		ctx := context.Background()
		normalPayload := []byte{0, 1, 2, 3}
		panicPayload := []byte{1} // diagnostic mode 1: plain panic

		t0 := time.Now()
		for i := 0; i < *ops; i++ {
			injectPanic := rng.Float64() < *panicRate
			opStart := time.Now()

			if *transport == "gusset" {
				if injectPanic {
					_, callErr := h.Call(ctx, panicPayload)
					if !errors.Is(callErr, gusset.ErrPanic) {
						_ = h.Close()
						return fmt.Errorf("expected ErrPanic, got: %v", callErr)
					}
					panicsCaught++
					// Verify poison latch (R10), then close and reopen fresh handle.
					if _, pErr := h.Call(ctx, normalPayload); !errors.Is(pErr, gusset.ErrPoisoned) {
						_ = h.Close()
						return fmt.Errorf("expected ErrPoisoned after panic, got: %v", pErr)
					}
					if err := h.Close(); err != nil {
						return fmt.Errorf("Close poisoned handle: %w", err)
					}
					h, err = gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
					if err != nil {
						return fmt.Errorf("reopen handle: %w", err)
					}
					reopens++
					panicHist.Record(time.Since(opStart).Nanoseconds())
				} else {
					if _, callErr := h.Call(ctx, normalPayload); callErr != nil {
						_ = h.Close()
						return fmt.Errorf("normal Call: %w", callErr)
					}
					normalHist.Record(time.Since(opStart).Nanoseconds())
				}
			} else {
				if injectPanic {
					_, callErr := ffibench.Guarded(1)
					if callErr == nil {
						return fmt.Errorf("expected guarded cgo panic error, got nil")
					}
					panicsCaught++
					panicHist.Record(time.Since(opStart).Nanoseconds())
				} else {
					if _, callErr := ffibench.Guarded(0); callErr != nil {
						return fmt.Errorf("guarded cgo normal call failed: %w", callErr)
					}
					normalHist.Record(time.Since(opStart).Nanoseconds())
				}
			}
		}
		elapsed := time.Since(t0)

		if h != nil {
			if err := h.Close(); err != nil {
				return fmt.Errorf("final Close: %w", err)
			}
		}

		nSum := normalHist.Summary()
		pSum := panicHist.Summary()
		snap := sampleProcess()
		overallNS := float64(elapsed.Nanoseconds()) / float64(*ops)

		_ = jw.Write(panicSummary{
			Type:          "summary",
			Subcommand:    "panic",
			Transport:     *transport,
			Repetition:    rep,
			Ops:           *ops,
			PanicRate:     *panicRate,
			PanicsCaught:  panicsCaught,
			Reopens:       reopens,
			NormalP50NS:   nSum.P50NS,
			NormalP99NS:   nSum.P99NS,
			PanicP50NS:    pSum.P50NS,
			PanicP99NS:    pSum.P99NS,
			OverallNSOp:   overallNS,
			OSThreads:     snap.OSThreads,
			Goroutines:    snap.Goroutines,
			RustLiveBytes: snap.RustLiveBytes,
		})

		if err := bw.WriteRow(armName, int64(*ops),
			benchMetric{Value: overallNS, Unit: "ns/op"},
			benchMetric{Value: float64(nSum.P99NS), Unit: "normal-p99-ns"},
			benchMetric{Value: float64(pSum.P99NS), Unit: "panic-p99-ns"},
			benchMetric{Value: float64(panicsCaught), Unit: "panics"},
			benchMetric{Value: float64(reopens), Unit: "reopens"},
		); err != nil {
			return err
		}
	}
	return nil
}
