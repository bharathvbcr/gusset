package main

import (
	"context"
	"flag"
	"fmt"
	"runtime"
	"sync"
	"time"

	"ffibench"

	"github.com/bharathvbcr/gusset"
)

type streamSummary struct {
	Type          string  `json:"type"`
	Subcommand    string  `json:"subcommand"`
	Mode          string  `json:"mode"`
	Transport     string  `json:"transport"`
	Repetition    int     `json:"repetition"`
	PayloadBytes  int     `json:"payload_bytes"`
	ChunkBytes    int     `json:"chunk_bytes"`
	Iters         int     `json:"iters"`
	ThroughputMiB float64 `json:"throughput_mib_s"`
	P50NS         int64   `json:"p50_ns"`
	P95NS         int64   `json:"p95_ns"`
	P99NS         int64   `json:"p99_ns"`
	GoBytesPerOp  float64 `json:"go_bytes_per_op"`
	GoAllocsPerOp float64 `json:"go_allocs_per_op"`
	RustLiveBytes uint64  `json:"rust_live_bytes"`
	RSSBytes      uint64  `json:"rss_bytes"`
}

func runStream(args []string) error {
	fs := flag.NewFlagSet("stream", flag.ContinueOnError)
	transport := fs.String("transport", "gusset-waitbuffer", "transport: gusset-waitbuffer, gusset-wait, rawcgo, or all")
	mode := fs.String("mode", "both", "pipeline mode: singleshot, chunked, or both")
	size := fs.Int("size", 4*1024*1024, "total payload size in bytes per transfer")
	chunkSize := fs.Int("chunk-size", 256*1024, "chunk size in bytes for chunked pipeline")
	inflight := fs.Int("inflight", 4, "max chunks in flight for chunked pipeline")
	iters := fs.Int("iters", 12, "number of full-payload transfers per repetition")
	poolSize := fs.Int("pool-size", 0, "Gusset worker pool size (0 = GOMAXPROCS)")
	count := fs.Int("count", 1, "number of repetitions")
	jsonlPath := fs.String("jsonl", "", "optional path to write JSONL telemetry")
	benchPath := fs.String("benchstat", "", "optional path to write benchstat output (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *transport == "all" {
		return runIsolatedTransports("stream", []string{"gusset-waitbuffer", "gusset-wait", "rawcgo"}, args)
	}
	switch *transport {
	case "gusset-waitbuffer", "gusset-wait", "rawcgo":
	default:
		return fmt.Errorf("unknown transport %q (want gusset-waitbuffer, gusset-wait, rawcgo, or all)", *transport)
	}
	var modes []string
	switch *mode {
	case "singleshot":
		modes = []string{"singleshot"}
	case "chunked":
		modes = []string{"chunked"}
	case "both":
		modes = []string{"singleshot", "chunked"}
	default:
		return fmt.Errorf("unknown mode %q (want singleshot, chunked, or both)", *mode)
	}
	if *size < 4097 {
		return fmt.Errorf("--size must be >= 4097 bytes (multi-KiB/MiB buffer path)")
	}
	if *chunkSize < 4097 || *chunkSize > *size {
		return fmt.Errorf("--chunk-size must be in [4097, --size]")
	}
	if *inflight < 1 {
		return fmt.Errorf("--inflight must be >= 1")
	}
	if *iters < 1 {
		return fmt.Errorf("--iters must be >= 1")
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
	var h *gusset.Handle
	if *transport != "rawcgo" {
		h, err = gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
		if err != nil {
			return fmt.Errorf("gusset.Open: %w", err)
		}
		defer h.Close()
		if _, err := h.Call(context.Background(), []byte{0}); err != nil {
			return fmt.Errorf("warm-up Call: %w", err)
		}
	}

	transportLabel := map[string]string{
		"gusset-waitbuffer": "GussetWaitBuffer",
		"gusset-wait":       "GussetWait",
		"rawcgo":            "RawCgo",
	}[*transport]

	for _, m := range modes {
		modeLabel := "SingleShot"
		if m == "chunked" {
			modeLabel = "Chunked"
		}
		benchName := fmt.Sprintf("BenchmarkAdvStream/%s/%s", transportLabel, modeLabel)

		for rep := 1; rep <= *count; rep++ {
			hist := NewHDRHistogram()
			runtime.GC()
			var msBefore, msAfter runtime.MemStats
			runtime.ReadMemStats(&msBefore)

			t0 := time.Now()
			for it := 0; it < *iters; it++ {
				opStart := time.Now()
				if m == "singleshot" {
					if err := streamSingleShot(h, *transport, *size); err != nil {
						return err
					}
				} else {
					if err := streamChunked(h, *transport, *size, *chunkSize, *inflight); err != nil {
						return err
					}
				}
				hist.Record(time.Since(opStart).Nanoseconds())
			}
			elapsed := time.Since(t0)
			runtime.ReadMemStats(&msAfter)

			sum := hist.Summary()
			snap := sampleProcess()
			totalMiB := float64(*iters) * float64(*size) / (1024 * 1024)
			mibPerSec := totalMiB / elapsed.Seconds()
			goBytesPerOp := float64(msAfter.TotalAlloc-msBefore.TotalAlloc) / float64(*iters)
			goAllocsPerOp := float64(msAfter.Mallocs-msBefore.Mallocs) / float64(*iters)

			_ = jw.Write(streamSummary{
				Type:          "summary",
				Subcommand:    "stream",
				Mode:          m,
				Transport:     *transport,
				Repetition:    rep,
				PayloadBytes:  *size,
				ChunkBytes:    *chunkSize,
				Iters:         *iters,
				ThroughputMiB: mibPerSec,
				P50NS:         sum.P50NS,
				P95NS:         sum.P95NS,
				P99NS:         sum.P99NS,
				GoBytesPerOp:  goBytesPerOp,
				GoAllocsPerOp: goAllocsPerOp,
				RustLiveBytes: snap.RustLiveBytes,
				RSSBytes:      snap.RSSBytes,
			})

			if err := bw.WriteRow(benchName, int64(*iters),
				benchMetric{Value: float64(elapsed.Nanoseconds()) / float64(*iters), Unit: "ns/op"},
				benchMetric{Value: mibPerSec, Unit: "MiB/s"},
				benchMetric{Value: float64(sum.P99NS), Unit: "p99-ns/op"},
				benchMetric{Value: goBytesPerOp, Unit: "B/op"},
				benchMetric{Value: goAllocsPerOp, Unit: "allocs/op"},
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func streamSingleShot(h *gusset.Handle, transport string, size int) error {
	ctx := context.Background()
	switch transport {
	case "gusset-waitbuffer":
		in, err := h.NewBuffer(size)
		if err != nil {
			return fmt.Errorf("NewBuffer(%d): %w", size, err)
		}
		b := in.Bytes()
		b[0] = 0 // diagnostic mode 0: echo
		b[len(b)-1] = 0x5a
		tk, err := h.Submit(ctx, in)
		if err != nil {
			_ = in.Free()
			return fmt.Errorf("Submit: %w", err)
		}
		out, err := h.WaitBuffer(ctx, tk)
		_ = in.Free()
		if err != nil {
			return fmt.Errorf("WaitBuffer: %w", err)
		}
		ob := out.Bytes()
		if len(ob) != size || ob[len(ob)-1] != 0x5a {
			_ = out.Free()
			return fmt.Errorf("WaitBuffer length/byte mismatch: got %d", len(ob))
		}
		return out.Free()

	case "gusset-wait":
		in, err := h.NewBuffer(size)
		if err != nil {
			return fmt.Errorf("NewBuffer(%d): %w", size, err)
		}
		b := in.Bytes()
		b[0] = 0
		b[len(b)-1] = 0x5a
		tk, err := h.Submit(ctx, in)
		if err != nil {
			_ = in.Free()
			return fmt.Errorf("Submit: %w", err)
		}
		out, err := h.Wait(ctx, tk)
		_ = in.Free()
		if err != nil {
			return fmt.Errorf("Wait: %w", err)
		}
		if len(out) != size || out[len(out)-1] != 0x5a {
			return fmt.Errorf("Wait length/byte mismatch: got %d", len(out))
		}
		return nil

	case "rawcgo":
		in := make([]byte, size)
		in[0] = 0
		in[size-1] = 0x5a
		out := make([]byte, size)
		n := ffibench.EchoCopy(in, out)
		if n != size || out[size-1] != 0x5a {
			return fmt.Errorf("EchoCopy mismatch: got %d", n)
		}
		return nil
	}
	return nil
}

func streamChunked(h *gusset.Handle, transport string, totalSize, chunkSize, inflight int) error {
	ctx := context.Background()
	chunks := (totalSize + chunkSize - 1) / chunkSize

	if transport == "rawcgo" {
		// Pipeline chunks across inflight worker goroutines using raw cgo.
		sem := make(chan struct{}, inflight)
		var wg sync.WaitGroup
		var firstErr error
		var errMu sync.Mutex
		for c := 0; c < chunks; c++ {
			sz := chunkSize
			if rem := totalSize - c*chunkSize; rem < sz {
				sz = rem
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				defer func() { <-sem }()
				in := make([]byte, n)
				in[n-1] = 0x5a
				out := make([]byte, n)
				if got := ffibench.EchoCopy(in, out); got != n || out[n-1] != 0x5a {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("rawcgo chunk mismatch: got %d want %d", got, n)
					}
					errMu.Unlock()
				}
			}(sz)
		}
		wg.Wait()
		return firstErr
	}

	// Gusset chunked pipeline: keep up to `inflight` tickets submitted concurrently.
	type inflightItem struct {
		in     *gusset.Buffer
		ticket uint64
		size   int
	}
	queue := make([]inflightItem, 0, inflight)
	drainOne := func() error {
		item := queue[0]
		queue = queue[1:]
		if transport == "gusset-waitbuffer" {
			out, err := h.WaitBuffer(ctx, item.ticket)
			_ = item.in.Free()
			if err != nil {
				return fmt.Errorf("WaitBuffer chunk: %w", err)
			}
			ob := out.Bytes()
			if len(ob) != item.size || ob[len(ob)-1] != 0x5a {
				_ = out.Free()
				return fmt.Errorf("WaitBuffer chunk mismatch: got %d want %d", len(ob), item.size)
			}
			return out.Free()
		}
		out, err := h.Wait(ctx, item.ticket)
		_ = item.in.Free()
		if err != nil {
			return fmt.Errorf("Wait chunk: %w", err)
		}
		if len(out) != item.size || out[len(out)-1] != 0x5a {
			return fmt.Errorf("Wait chunk mismatch: got %d want %d", len(out), item.size)
		}
		return nil
	}

	for c := 0; c < chunks; c++ {
		sz := chunkSize
		if rem := totalSize - c*chunkSize; rem < sz {
			sz = rem
		}
		in, err := h.NewBuffer(sz)
		if err != nil {
			return fmt.Errorf("NewBuffer chunk: %w", err)
		}
		b := in.Bytes()
		b[0] = 0
		b[sz-1] = 0x5a
		tk, err := h.Submit(ctx, in)
		if err != nil {
			_ = in.Free()
			return fmt.Errorf("Submit chunk: %w", err)
		}
		queue = append(queue, inflightItem{in: in, ticket: tk, size: sz})
		if len(queue) >= inflight {
			if err := drainOne(); err != nil {
				return err
			}
		}
	}
	for len(queue) > 0 {
		if err := drainOne(); err != nil {
			return err
		}
	}
	return nil
}
