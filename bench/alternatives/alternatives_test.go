package alternatives

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// workSizes matches bench/seed/go/crossover_test.go so every transport runs
// the identical iteration counts from noop to ~1 ms.
var workSizes = []uint32{0, 1_000, 1_450, 10_000, 14_500, 100_000, 1_000_000}

// threadScalingConcurrency matches bench/seed/go/crossover_test.go.
var threadScalingConcurrency = []int{32, 128, 512, 2048}

func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func poolSize() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		n = 1
	}
	if n > gusset.MaxPoolSize {
		n = gusset.MaxPoolSize
	}
	return n
}

// Calibration matches bench/seed/go/crossover_test.go so all arms label the
// identical rs_spin loop consistently across separate OS processes.
const (
	calibrateBatch   = 2 * time.Millisecond
	calibrateSamples = 25
	calibrateMaxReps = 1 << 22
	burnInProbe      = 50 * time.Millisecond
	burnInMax        = 3 * time.Second
	burnInSettle     = 0.02
)

var burnIn = sync.OnceFunc(func() {
	deadline := time.Now().Add(burnInMax)
	prev := 0.0
	for time.Now().Before(deadline) {
		reps := 0
		start := time.Now()
		var elapsed time.Duration
		for {
			runtime.KeepAlive(RawCgoSpin(100_000))
			reps++
			if elapsed = time.Since(start); elapsed >= burnInProbe {
				break
			}
		}
		rate := float64(elapsed) / float64(reps)
		if prev > 0 {
			delta := rate - prev
			if delta < 0 {
				delta = -delta
			}
			if delta/prev <= burnInSettle {
				return
			}
		}
		prev = rate
	}
})

func calibrate(iters uint32) time.Duration {
	if iters == 0 {
		return 0
	}
	burnIn()
	best := time.Duration(1<<63 - 1)
	for i := 0; i < calibrateSamples; i++ {
		reps := 1
		var elapsed time.Duration
		for {
			start := time.Now()
			for r := 0; r < reps; r++ {
				RawCgoSpin(uint64(iters))
			}
			elapsed = time.Since(start)
			if elapsed >= calibrateBatch || reps >= calibrateMaxReps {
				break
			}
			next := reps * 2
			if elapsed > 0 {
				if want := int(float64(reps) * float64(calibrateBatch) / float64(elapsed)); want > next {
					next = want
				}
			}
			if next > calibrateMaxReps {
				next = calibrateMaxReps
			}
			reps = next
		}
		if per := elapsed / time.Duration(reps); per < best {
			best = per
		}
	}
	return best
}

func formatDurLabel(iters uint32, d time.Duration) string {
	if iters == 0 {
		return "noop"
	}
	if d < time.Microsecond {
		return fmt.Sprintf("%dit-%dns", iters, d.Nanoseconds())
	}
	return fmt.Sprintf("%dit-%dus", iters, d.Microseconds())
}

func labelsFor(sizes []uint32) []string {
	const refIters = 1_000_000
	refDur := calibrate(refIters)
	out := make([]string, len(sizes))
	for i, n := range sizes {
		if n == 0 {
			out[i] = "noop"
			continue
		}
		d := time.Duration(float64(refDur) * float64(n) / float64(refIters))
		out[i] = formatDurLabel(n, d)
	}
	return out
}

// TestSpinParity verifies that every alternative transport returns the exact
// uint64 checksum of Rust's rs_spin across all workSizes.
func TestSpinParity(t *testing.T) {
	ctx := context.Background()

	pg, err := OpenPurego("")
	if err != nil {
		t.Fatalf("OpenPurego: %v", err)
	}
	defer pg.Close()

	h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	wm, err := OpenWasm(ctx, "", 2)
	if err != nil {
		t.Fatalf("OpenWasm: %v", err)
	}
	defer wm.Close(ctx)

	gc, err := StartGRPC(ctx, "")
	if err != nil {
		t.Fatalf("StartGRPC: %v", err)
	}
	defer gc.Close()

	ic, err := StartIsolate(ctx, "", poolSize())
	if err != nil {
		t.Fatalf("StartIsolate: %v", err)
	}
	defer ic.Close()

	for _, iters := range workSizes {
		want := RawCgoSpin(uint64(iters))

		if got := PureGoSpin(uint64(iters)); got != want {
			t.Errorf("PureGoSpin(%d) = %#x, want %#x", iters, got, want)
		}
		if got := pg.Spin(uint64(iters)); got != want {
			t.Errorf("Purego.Spin(%d) = %#x, want %#x", iters, got, want)
		}

		payload := spinPayload(iters)
		out, err := h.Call(ctx, payload)
		if err != nil {
			t.Fatalf("Gusset.Call(%d): %v", iters, err)
		}
		if len(out) != 8 {
			t.Fatalf("Gusset.Call(%d) len = %d, want 8", iters, len(out))
		}
		if got := binary.LittleEndian.Uint64(out); got != want {
			t.Errorf("Gusset(%d) = %#x, want %#x", iters, got, want)
		}

		gotWasm, err := wm.Spin(ctx, uint64(iters))
		if err != nil {
			t.Fatalf("Wasm.Spin(%d): %v", iters, err)
		}
		if gotWasm != want {
			t.Errorf("Wasm.Spin(%d) = %#x, want %#x", iters, gotWasm, want)
		}

		gotGRPC, err := gc.Spin(ctx, uint64(iters))
		if err != nil {
			t.Fatalf("GRPC.Spin(%d): %v", iters, err)
		}
		if gotGRPC != want {
			t.Errorf("GRPC.Spin(%d) = %#x, want %#x", iters, gotGRPC, want)
		}

		gotIso, err := ic.Spin(ctx, payload)
		if err != nil {
			t.Fatalf("IsolateJSON.Spin(%d): %v", iters, err)
		}
		if gotIso != want {
			t.Errorf("IsolateJSON.Spin(%d) = %#x, want %#x", iters, gotIso, want)
		}
	}
}

func BenchmarkCrossoverSerial(b *testing.B) {
	names := labelsFor(workSizes)
	ctx := context.Background()

	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += PureGoSpin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("RawCgo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += RawCgoSpin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			pg, err := OpenPurego("")
			if err != nil {
				b.Fatalf("OpenPurego: %v", err)
			}
			defer pg.Close()
			runtime.KeepAlive(pg.Spin(uint64(iters)))

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += pg.Spin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("Gusset/"+name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("gusset.Open: %v", err)
			}
			defer h.Close()
			payload := spinPayload(iters)
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := h.Call(ctx, payload); err != nil {
					b.Fatalf("Call: %v", err)
				}
			}
		})

		b.Run("Wasm/"+name, func(b *testing.B) {
			wm, err := OpenWasm(ctx, "", 1)
			if err != nil {
				b.Fatalf("OpenWasm: %v", err)
			}
			defer wm.Close(ctx)
			if _, err := wm.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Wasm: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				v, err := wm.Spin(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("Wasm.Spin: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})

		b.Run("GRPC/"+name, func(b *testing.B) {
			gc, err := StartGRPC(ctx, "")
			if err != nil {
				b.Fatalf("StartGRPC: %v", err)
			}
			defer gc.Close()

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				v, err := gc.Spin(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("GRPC.Spin: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})

		b.Run("IsolateJSON/"+name, func(b *testing.B) {
			ic, err := StartIsolate(ctx, "", poolSize())
			if err != nil {
				b.Fatalf("StartIsolate: %v", err)
			}
			defer ic.Close()
			payload := spinPayload(iters)
			if _, err := ic.Spin(ctx, payload); err != nil {
				b.Fatalf("warm-up IsolateJSON: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				v, err := ic.Spin(ctx, payload)
				if err != nil {
					b.Fatalf("IsolateJSON.Spin: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})
	}
}

func BenchmarkCrossoverParallel(b *testing.B) {
	names := labelsFor(workSizes)
	ctx := context.Background()

	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += PureGoSpin(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("RawCgo/"+name, func(b *testing.B) {
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += RawCgoSpin(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			pg, err := OpenPurego("")
			if err != nil {
				b.Fatalf("OpenPurego: %v", err)
			}
			defer pg.Close()
			runtime.KeepAlive(pg.Spin(uint64(iters)))

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += pg.Spin(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("Gusset/"+name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("gusset.Open: %v", err)
			}
			defer h.Close()
			payload := spinPayload(iters)
			if _, err := h.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := h.Call(ctx, payload); err != nil {
						b.Errorf("Call: %v", err)
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("Wasm/"+name, func(b *testing.B) {
			wm, err := OpenWasm(ctx, "", poolSize())
			if err != nil {
				b.Fatalf("OpenWasm: %v", err)
			}
			defer wm.Close(ctx)
			if _, err := wm.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Wasm: %v", err)
			}

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := wm.Spin(ctx, uint64(iters))
					if err != nil {
						b.Errorf("Wasm.Spin: %v", err)
						return
					}
					acc += v
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("GRPC/"+name, func(b *testing.B) {
			gc, err := StartGRPC(ctx, "")
			if err != nil {
				b.Fatalf("StartGRPC: %v", err)
			}
			defer gc.Close()

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := gc.Spin(ctx, uint64(iters))
					if err != nil {
						b.Errorf("GRPC.Spin: %v", err)
						return
					}
					acc += v
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("IsolateJSON/"+name, func(b *testing.B) {
			ic, err := StartIsolate(ctx, "", poolSize())
			if err != nil {
				b.Fatalf("StartIsolate: %v", err)
			}
			defer ic.Close()
			payload := spinPayload(iters)
			if _, err := ic.Spin(ctx, payload); err != nil {
				b.Fatalf("warm-up IsolateJSON: %v", err)
			}

			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := ic.Spin(ctx, payload)
					if err != nil {
						b.Errorf("IsolateJSON.Spin: %v", err)
						return
					}
					acc += v
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})
	}
}

func sampleThreads(stop <-chan struct{}, peak *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n := gusset.Threads(); n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return &wg
}

func processMemKiB() (rss, vsz int64) {
	out, err := exec.Command("ps", "-o", "rss=,vsz=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		return 0, 0
	}
	rss, _ = strconv.ParseInt(fields[0], 10, 64)
	vsz, _ = strconv.ParseInt(fields[1], 10, 64)
	return rss, vsz
}

func sampleMemory(stop <-chan struct{}, peakRSS, peakVSZ *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			rss, vsz := processMemKiB()
			if rss > peakRSS.Load() {
				peakRSS.Store(rss)
			}
			if vsz > peakVSZ.Load() {
				peakVSZ.Store(vsz)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()
	return &wg
}

var (
	threadOwnerMu sync.Mutex
	threadOwner   string
)

func claimThreadMeasurement(transport string) (ok bool, owner string) {
	threadOwnerMu.Lock()
	defer threadOwnerMu.Unlock()
	if threadOwner == "" {
		threadOwner = transport
	}
	return threadOwner == transport, threadOwner
}

func reportPeakThreads(b *testing.B, transport string, peak, base int64) {
	b.ReportMetric(float64(peak-base), "peakDthreads")
	ok, owner := claimThreadMeasurement(transport)
	if !ok {
		b.Logf("absolute peakThreads withheld: this process already measured %s; run one transport per process (`make bench-alternatives`)", owner)
		return
	}
	b.ReportMetric(float64(peak), "peakThreads")
}

func runThreadScalingArm(b *testing.B, transport string, conc int, fn func() error) {
	base := gusset.Threads()
	var peak atomic.Int64
	peak.Store(base)
	stop := make(chan struct{})
	sampler := sampleThreads(stop, &peak)
	var peakRSS, peakVSZ atomic.Int64
	memSampler := sampleMemory(stop, &peakRSS, &peakVSZ)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		for j := 0; j < conc; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := fn(); err != nil {
					b.Errorf("%s: %v", transport, err)
				}
			}()
		}
		wg.Wait()
	}
	b.StopTimer()
	close(stop)
	sampler.Wait()
	memSampler.Wait()
	b.ReportMetric(float64(conc), "concurrency")
	reportPeakThreads(b, transport, peak.Load(), base)
	b.ReportMetric(float64(peakRSS.Load())/1024, "peakRSSmib")
	b.ReportMetric(float64(peakVSZ.Load())/1024, "peakVSZmib")
}

// BenchmarkThreadScaling sweeps concurrency at a fixed ~7 ms of work (10M iters),
// one transport per OS process via `make bench-alternatives`.
func BenchmarkThreadScaling(b *testing.B) {
	const iters = 10_000_000
	ctx := context.Background()
	payload := spinPayload(iters)

	for _, conc := range threadScalingConcurrency {
		b.Run(fmt.Sprintf("PureGo/conc%d", conc), func(b *testing.B) {
			runThreadScalingArm(b, "PureGo", conc, func() error {
				runtime.KeepAlive(PureGoSpin(iters))
				return nil
			})
		})

		b.Run(fmt.Sprintf("RawCgo/conc%d", conc), func(b *testing.B) {
			runThreadScalingArm(b, "RawCgo", conc, func() error {
				runtime.KeepAlive(RawCgoSpin(iters))
				return nil
			})
		})

		b.Run(fmt.Sprintf("Purego/conc%d", conc), func(b *testing.B) {
			pg, err := OpenPurego("")
			if err != nil {
				b.Fatalf("OpenPurego: %v", err)
			}
			defer pg.Close()
			runtime.KeepAlive(pg.Spin(1000))

			runThreadScalingArm(b, "Purego", conc, func() error {
				runtime.KeepAlive(pg.Spin(iters))
				return nil
			})
		})

		b.Run(fmt.Sprintf("Gusset/conc%d", conc), func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("gusset.Open: %v", err)
			}
			defer h.Close()
			if _, err := h.Call(ctx, spinPayload(1000)); err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}

			runThreadScalingArm(b, "Gusset", conc, func() error {
				_, err := h.Call(ctx, payload)
				return err
			})
		})

		b.Run(fmt.Sprintf("Wasm/conc%d", conc), func(b *testing.B) {
			wm, err := OpenWasm(ctx, "", poolSize())
			if err != nil {
				b.Fatalf("OpenWasm: %v", err)
			}
			defer wm.Close(ctx)
			if _, err := wm.Spin(ctx, 1000); err != nil {
				b.Fatalf("warm-up Wasm: %v", err)
			}

			runThreadScalingArm(b, "Wasm", conc, func() error {
				_, err := wm.Spin(ctx, iters)
				return err
			})
		})

		b.Run(fmt.Sprintf("GRPC/conc%d", conc), func(b *testing.B) {
			gc, err := StartGRPC(ctx, "")
			if err != nil {
				b.Fatalf("StartGRPC: %v", err)
			}
			defer gc.Close()

			runThreadScalingArm(b, "GRPC", conc, func() error {
				_, err := gc.Spin(ctx, iters)
				return err
			})
		})

		b.Run(fmt.Sprintf("IsolateJSON/conc%d", conc), func(b *testing.B) {
			ic, err := StartIsolate(ctx, "", poolSize())
			if err != nil {
				b.Fatalf("StartIsolate: %v", err)
			}
			defer ic.Close()
			if _, err := ic.Spin(ctx, spinPayload(1000)); err != nil {
				b.Fatalf("warm-up IsolateJSON: %v", err)
			}

			runThreadScalingArm(b, "IsolateJSON", conc, func() error {
				_, err := ic.Spin(ctx, payload)
				return err
			})
		})
	}
}
