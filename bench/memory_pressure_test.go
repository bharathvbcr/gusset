package bench_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"runtime/debug"
	"testing"
	"unsafe"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/bench/internal/rawcgo"
)

func mode16Input(n int) []byte {
	in := make([]byte, 6)
	in[0] = 16 // DIAG_MODE_ALLOCATED (BufferAlloc)
	binary.LittleEndian.PutUint32(in[1:5], uint32(n))
	in[5] = 1
	return in
}

// BenchmarkMemoryPressure_Unfreed1MiB compares Gusset (with WithBufferBudget(4 MiB)),
// raw cgo (uncapped C heap), and pure Go (uncapped Go heap) when a workload
// attempts 16 unfreed 1 MiB buffer allocations per iteration.
//
// Run with -count=6 to collect 6 repetitions and compute median and min-max spread:
//
//	go test -bench=BenchmarkMemoryPressure_Unfreed1MiB -count=6 ./bench
func BenchmarkMemoryPressure_Unfreed1MiB(b *testing.B) {
	const (
		oneMiB   = 1 << 20
		budget   = 4 * oneMiB
		attempts = 16
	)

	b.Run("Gusset_Budget4MiB", func(b *testing.B) {
		h, err := gusset.Open(
			gusset.WithPoolSize(2),
			gusset.WithDiagnosticEngine(),
			gusset.WithBufferBudget(budget),
		)
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer h.Close()

		ctx := context.Background()
		in := mode16Input(oneMiB)
		held := make([]*gusset.Buffer, 0, attempts)

		var totalAccepted, totalRefused int64
		var peakMiB float64

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			held = held[:0]
			var liveBytes int64
			for range attempts {
				tkt, err := h.Submit(ctx, in)
				if err != nil {
					b.Fatalf("Submit: %v", err)
				}
				buf, err := h.WaitBuffer(ctx, tkt)
				if err != nil {
					if errors.Is(err, gusset.ErrBufferBudget) {
						totalRefused++
						continue
					}
					b.Fatalf("WaitBuffer: %v", err)
				}
				totalAccepted++
				liveBytes += int64(len(buf.Bytes()))
				held = append(held, buf)
			}
			if mib := float64(liveBytes) / float64(oneMiB); mib > peakMiB {
				peakMiB = mib
			}
			for _, buf := range held {
				_ = buf.Free()
			}
		}
		b.StopTimer()
		b.ReportMetric(peakMiB, "peak-buf-MiB")
		b.ReportMetric(float64(totalAccepted)/float64(b.N), "accepted/op")
		b.ReportMetric(float64(totalRefused)/float64(b.N), "refused/op")
	})

	b.Run("RawCgo_Uncapped", func(b *testing.B) {
		held := make([]unsafe.Pointer, 0, attempts)
		var totalAccepted int64
		var peakMiB float64

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			held = held[:0]
			var liveBytes int64
			for range attempts {
				p := rawcgo.Alloc(oneMiB)
				if p == nil {
					b.Fatal("rawcgo.Alloc returned nil")
				}
				totalAccepted++
				liveBytes += oneMiB
				held = append(held, p)
			}
			if mib := float64(liveBytes) / float64(oneMiB); mib > peakMiB {
				peakMiB = mib
			}
			for _, p := range held {
				rawcgo.Free(p)
			}
		}
		b.StopTimer()
		b.ReportMetric(peakMiB, "peak-buf-MiB")
		b.ReportMetric(float64(totalAccepted)/float64(b.N), "accepted/op")
		b.ReportMetric(0, "refused/op")
	})

	b.Run("PureGo_Uncapped", func(b *testing.B) {
		held := make([][]byte, 0, attempts)
		var totalAccepted int64
		var peakMiB float64

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			held = held[:0]
			var liveBytes int64
			for range attempts {
				buf := make([]byte, oneMiB)
				for off := 0; off < oneMiB; off += 4096 {
					buf[off] = 1
				}
				totalAccepted++
				liveBytes += oneMiB
				held = append(held, buf)
			}
			if mib := float64(liveBytes) / float64(oneMiB); mib > peakMiB {
				peakMiB = mib
			}
			clear(held)
		}
		b.StopTimer()
		b.ReportMetric(peakMiB, "peak-buf-MiB")
		b.ReportMetric(float64(totalAccepted)/float64(b.N), "accepted/op")
		b.ReportMetric(0, "refused/op")
	})
}

// heapSink prevents the compiler from stack-allocating transient benchmark chunks.
var heapSink []byte

// BenchmarkMemoryPressure_Mixed20MiBGo24MiBRust compares Gusset's live-heap-aware
// AdviseMemoryLimit(32 MiB) against a fixed 16 MiB floor (raw cgo / pre-fix
// behavior) and pure Go (44 MiB combined Go heap under a 32 MiB limit) while
// holding 20 MiB live Go heap + 24 MiB Rust/native buffer memory and doing
// steady Go allocations.
//
// Run with -count=6 to collect 6 repetitions and compute median and min-max spread:
//
//	go test -bench=BenchmarkMemoryPressure_Mixed20MiBGo24MiBRust -count=6 ./bench
func BenchmarkMemoryPressure_Mixed20MiBGo24MiBRust(b *testing.B) {
	const (
		oneMiB      = 1 << 20
		goRetain    = 20 * oneMiB
		rustHold    = 24 * oneMiB
		totalBudget = 32 * oneMiB
		burstChunks = 64
		chunkBytes  = 32 << 10 // 2 MiB transient Go allocs per op
	)

	makeBallast := func(n int) []byte {
		buf := make([]byte, n)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = byte(i)
		}
		return buf
	}

	b.Run("Gusset_Advise32MiB", func(b *testing.B) {
		prev := debug.SetMemoryLimit(math.MaxInt64)
		defer debug.SetMemoryLimit(prev)

		ballast := makeBallast(goRetain)
		defer runtime.KeepAlive(ballast)

		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer h.Close()

		rustBuf, err := h.NewBuffer(rustHold)
		if err != nil {
			b.Fatalf("NewBuffer(24 MiB): %v", err)
		}
		defer rustBuf.Free()

		_ = gusset.AdviseMemoryLimit(totalBudget)
		appliedLimit := gusset.AdviseMemoryLimit(-1)

		ctx := context.Background()
		payload := []byte{0}
		var msBefore, msAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&msBefore)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for range burstChunks {
				tmp := make([]byte, chunkBytes)
				tmp[0] = byte(i)
				heapSink = tmp
			}
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("Call: %v", err)
			}
		}
		b.StopTimer()
		runtime.ReadMemStats(&msAfter)
		b.ReportMetric(float64(appliedLimit)/float64(oneMiB), "go-limit-MiB")
		b.ReportMetric(float64(msAfter.NumGC-msBefore.NumGC)/float64(b.N), "gc-cycles/op")
	})

	b.Run("RawCgo_Fixed16MiBFloor", func(b *testing.B) {
		prev := debug.SetMemoryLimit(math.MaxInt64)
		defer debug.SetMemoryLimit(prev)

		ballast := makeBallast(goRetain)
		defer runtime.KeepAlive(ballast)

		nativeBuf := rawcgo.Alloc(rustHold)
		if nativeBuf == nil {
			b.Fatal("rawcgo.Alloc(24 MiB) returned nil")
		}
		defer rawcgo.Free(nativeBuf)

		// Emulates the naive fixed 16 MiB floor: max(32 MiB - 24 MiB, 16 MiB) = 16 MiB,
		// which sits below the 20 MiB live Go heap and forces continuous GC cycles.
		const fixedFloor = 16 * oneMiB
		debug.SetMemoryLimit(fixedFloor)

		var msBefore, msAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&msBefore)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for range burstChunks {
				tmp := make([]byte, chunkBytes)
				tmp[0] = byte(i)
				heapSink = tmp
			}
		}
		b.StopTimer()
		runtime.ReadMemStats(&msAfter)
		b.ReportMetric(float64(fixedFloor)/float64(oneMiB), "go-limit-MiB")
		b.ReportMetric(float64(msAfter.NumGC-msBefore.NumGC)/float64(b.N), "gc-cycles/op")
	})

	b.Run("PureGo_44MiBHeapLimit32MiB", func(b *testing.B) {
		prev := debug.SetMemoryLimit(math.MaxInt64)
		defer debug.SetMemoryLimit(prev)

		ballast := makeBallast(goRetain + rustHold)
		defer runtime.KeepAlive(ballast)

		debug.SetMemoryLimit(totalBudget)

		var msBefore, msAfter runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&msBefore)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for range burstChunks {
				tmp := make([]byte, chunkBytes)
				tmp[0] = byte(i)
				heapSink = tmp
			}
		}
		b.StopTimer()
		runtime.ReadMemStats(&msAfter)
		b.ReportMetric(float64(totalBudget)/float64(oneMiB), "go-limit-MiB")
		b.ReportMetric(float64(msAfter.NumGC-msBefore.NumGC)/float64(b.N), "gc-cycles/op")
	})
}
