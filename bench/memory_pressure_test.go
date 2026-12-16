package bench_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/bench/internal/rawcgo"
)

// readRSSMiB returns the process's current resident set size in MiB on Linux
// (/proc/self/statm), or 0 when unavailable.
func readRSSMiB() float64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return float64(pages*int64(os.Getpagesize())) / (1 << 20)
}

func callBufferDropResult(h *gusset.Handle, ctx context.Context, in *gusset.Buffer) error {
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return err
	}
	_ = len(out.Bytes())
	return nil
}

func rawCgoDropResult(in []byte, live *atomic.Int64) {
	b := rawcgo.AllocEcho(in, live)
	_ = b
}

func pureGoDropResult(in []byte) byte {
	out := make([]byte, len(in))
	copy(out, in)
	return out[0]
}

// BenchmarkMemoryPressureUnfreedResults compares Gusset (with WithBufferBudget
// and AdviseMemoryLimit), raw cgo (unbudgeted off-heap mmap with AddCleanup),
// and pure Go under 128 unfreed 1 MiB result allocations per op with a 4 MiB
// buffer budget and 32 MiB memory limit.
//
// Run across 6 repetitions with:
//
//	go test -run '^$' -bench BenchmarkMemoryPressureUnfreedResults -benchtime=1x -count=6 ./bench/
func BenchmarkMemoryPressureUnfreedResults(b *testing.B) {
	const (
		budget   = 4 << 20  // 4 MiB
		memLimit = 32 << 20 // 32 MiB
		bufSize  = 1 << 20  // 1 MiB
		burst    = 128
	)

	b.Run("Gusset", func(b *testing.B) {
		origLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(origLog)

		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)

		h, err := gusset.Open(
			gusset.WithPoolSize(4),
			gusset.WithBufferBudget(budget),
			gusset.WithDiagnosticEngine(),
		)
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		in, err := h.NewBuffer(bufSize)
		if err != nil {
			b.Fatalf("NewBuffer failed: %v", err)
		}
		defer in.Free()
		in.Bytes()[0] = 0 // diagnostic echo

		gusset.AdviseMemoryLimit(memLimit)
		runtime.GC()
		baseLive := gusset.Stats().LiveBytes

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		var peakForeign uint64
		var peakRSS float64

		ctx := context.Background()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := 0; j < burst; j++ {
				if err := callBufferDropResult(h, ctx, in); err != nil {
					b.Fatalf("CallBuffer failed at %d: %v", j, err)
				}
				if live := gusset.Stats().LiveBytes; live > baseLive {
					if d := live - baseLive; d > peakForeign {
						peakForeign = d
					}
				}
			}
			if rss := readRSSMiB(); rss > peakRSS {
				peakRSS = rss
			}
		}
		b.StopTimer()
		runtime.ReadMemStats(&afterGC)

		b.ReportMetric(float64(peakForeign)/(1<<20), "peak_foreign_MiB")
		b.ReportMetric(peakRSS, "rss_MiB")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")

		runtime.GC()
	})

	b.Run("RawCgo", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)
		debug.SetMemoryLimit(memLimit)

		in := make([]byte, bufSize)
		var live atomic.Int64
		runtime.GC()

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		var peakForeign int64
		var peakRSS float64

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := 0; j < burst; j++ {
				rawCgoDropResult(in, &live)
				if cur := live.Load(); cur > peakForeign {
					peakForeign = cur
				}
			}
			if rss := readRSSMiB(); rss > peakRSS {
				peakRSS = rss
			}
		}
		b.StopTimer()
		runtime.ReadMemStats(&afterGC)

		b.ReportMetric(float64(peakForeign)/(1<<20), "peak_foreign_MiB")
		b.ReportMetric(peakRSS, "rss_MiB")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")

		// Reclaim C buffers before subsequent sub-benchmarks.
		for k := 0; k < 5 && live.Load() > 0; k++ {
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
	})

	b.Run("PureGo", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)
		debug.SetMemoryLimit(memLimit)

		in := make([]byte, bufSize)
		runtime.GC()

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		var peakRSS float64
		var sink byte

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := 0; j < burst; j++ {
				sink ^= pureGoDropResult(in)
			}
			if rss := readRSSMiB(); rss > peakRSS {
				peakRSS = rss
			}
		}
		b.StopTimer()
		_ = sink
		runtime.ReadMemStats(&afterGC)

		b.ReportMetric(0, "peak_foreign_MiB")
		b.ReportMetric(peakRSS, "rss_MiB")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")

		runtime.GC()
	})
}

// BenchmarkMemoryPressureMixedHeap compares Gusset (AdviseMemoryLimit(32 MiB)
// vs 1 GiB baseline), raw cgo, and pure Go under a 20 MiB live Go heap beside
// 24 MiB of live foreign (or Go) buffers, running 1,000 calls per op.
//
// Run across 6 repetitions with:
//
//	go test -run '^$' -bench BenchmarkMemoryPressureMixedHeap -benchtime=1x -count=6 ./bench/
func BenchmarkMemoryPressureMixedHeap(b *testing.B) {
	const (
		goHeapBytes   = 20 << 20 // 20 MiB live Go heap
		rustBufBytes  = 24 << 20 // 24 MiB live foreign/extra buffers
		tightLimit    = 32 << 20 // 32 MiB container budget (oversubscribed)
		baselineLimit = 1 << 30  // 1 GiB baseline
		callsPerOp    = 1000
	)

	makeLiveHeap := func(n int) []byte {
		buf := make([]byte, n)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = byte(i)
		}
		return buf
	}

	b.Run("Gusset_32MiB", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)

		liveGo := makeLiveHeap(goHeapBytes)
		defer runtime.KeepAlive(liveGo)

		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		rustBuf, err := h.NewBuffer(rustBufBytes)
		if err != nil {
			b.Fatalf("NewBuffer failed: %v", err)
		}
		defer rustBuf.Free()

		runtime.GC()
		status := gusset.AdviseMemoryLimitStatus(tightLimit)

		ctx := context.Background()
		payload := make([]byte, 64)
		latencies := make([]time.Duration, callsPerOp)

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		startWall := time.Now()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			for j := 0; j < callsPerOp; j++ {
				t0 := time.Now()
				if _, err := h.Call(ctx, payload); err != nil {
					b.Fatalf("Call failed: %v", err)
				}
				latencies[j] = time.Since(t0)
			}
		}

		b.StopTimer()
		wall := time.Since(startWall)
		runtime.ReadMemStats(&afterGC)
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]

		b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50_us")
		b.ReportMetric(float64(wall.Nanoseconds())/1e6/float64(b.N), "wall_ms")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")
		b.ReportMetric(float64(status.AppliedLimit)/(1<<20), "limit_MiB")
	})

	b.Run("Gusset_1GiB", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)

		liveGo := makeLiveHeap(goHeapBytes)
		defer runtime.KeepAlive(liveGo)

		h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open failed: %v", err)
		}
		defer h.Close()

		rustBuf, err := h.NewBuffer(rustBufBytes)
		if err != nil {
			b.Fatalf("NewBuffer failed: %v", err)
		}
		defer rustBuf.Free()

		runtime.GC()
		status := gusset.AdviseMemoryLimitStatus(baselineLimit)

		ctx := context.Background()
		payload := make([]byte, 64)
		latencies := make([]time.Duration, callsPerOp)

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		startWall := time.Now()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			for j := 0; j < callsPerOp; j++ {
				t0 := time.Now()
				if _, err := h.Call(ctx, payload); err != nil {
					b.Fatalf("Call failed: %v", err)
				}
				latencies[j] = time.Since(t0)
			}
		}

		b.StopTimer()
		wall := time.Since(startWall)
		runtime.ReadMemStats(&afterGC)
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]

		b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50_us")
		b.ReportMetric(float64(wall.Nanoseconds())/1e6/float64(b.N), "wall_ms")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")
		b.ReportMetric(float64(status.AppliedLimit)/(1<<20), "limit_MiB")
	})

	b.Run("RawCgo_32MiB", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)

		liveGo := makeLiveHeap(goHeapBytes)
		defer runtime.KeepAlive(liveGo)

		var live atomic.Int64
		foreignBuf := rawcgo.AllocEcho(make([]byte, rustBufBytes), &live)
		defer foreignBuf.Free()

		runtime.GC()
		// Raw cgo without Gusset's heap-aware advisory sets GOMEMLIMIT=32 MiB
		// directly, unaware of the 24 MiB C allocation.
		debug.SetMemoryLimit(tightLimit)

		payload := make([]byte, 64)
		latencies := make([]time.Duration, callsPerOp)

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		startWall := time.Now()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			for j := 0; j < callsPerOp; j++ {
				t0 := time.Now()
				out := rawcgo.EchoCall(payload)
				_ = out
				latencies[j] = time.Since(t0)
			}
		}

		b.StopTimer()
		wall := time.Since(startWall)
		runtime.ReadMemStats(&afterGC)
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]

		b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50_us")
		b.ReportMetric(float64(wall.Nanoseconds())/1e6/float64(b.N), "wall_ms")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")
		b.ReportMetric(float64(tightLimit)/(1<<20), "limit_MiB")
	})

	b.Run("PureGo_32MiB", func(b *testing.B) {
		orig := debug.SetMemoryLimit(-1)
		defer debug.SetMemoryLimit(orig)

		// Pure Go holds both the 20 MiB app heap and the 24 MiB data buffers on
		// the Go heap (44 MiB live > 32 MiB limit).
		liveGo := makeLiveHeap(goHeapBytes + rustBufBytes)
		defer runtime.KeepAlive(liveGo)

		runtime.GC()
		debug.SetMemoryLimit(tightLimit)

		payload := make([]byte, 64)
		latencies := make([]time.Duration, callsPerOp)

		var beforeGC, afterGC runtime.MemStats
		runtime.ReadMemStats(&beforeGC)
		startWall := time.Now()
		b.ResetTimer()

		for i := 0; i < b.N; i++ {
			for j := 0; j < callsPerOp; j++ {
				t0 := time.Now()
				out := make([]byte, len(payload))
				copy(out, payload)
				_ = out
				latencies[j] = time.Since(t0)
			}
		}

		b.StopTimer()
		wall := time.Since(startWall)
		runtime.ReadMemStats(&afterGC)
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]

		b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50_us")
		b.ReportMetric(float64(wall.Nanoseconds())/1e6/float64(b.N), "wall_ms")
		b.ReportMetric(float64(afterGC.NumGC-beforeGC.NumGC)/float64(b.N), "gcs/op")
		b.ReportMetric(float64(tightLimit)/(1<<20), "limit_MiB")
	})
}
