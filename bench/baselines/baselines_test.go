package baselines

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

func TestMain(m *testing.M) {
	if os.Getenv(isolateWorkerEnv) == "1" {
		os.Exit(runIsolateWorker())
	}
	os.Exit(m.Run())
}

// spinPayload encodes an iteration count for Gusset diagnostic mode 11.
func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

// workSizes spans a noop to ~1 ms of identical rs_spin work across all eight
// transports.
var workSizes = []uint32{0, 1_000, 10_000, 100_000, 1_000_000}

const (
	calibrateBatch   = time.Millisecond
	calibrateMaxReps = 1 << 22
	burnInProbe      = 20 * time.Millisecond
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
			runtime.KeepAlive(cgoSpin(100_000))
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
	for i := 0; i < 10; i++ {
		reps := 1
		var elapsed time.Duration
		for {
			start := time.Now()
			for r := 0; r < reps; r++ {
				cgoSpin(uint64(iters))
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

func label(iters uint32) string {
	if iters == 0 {
		return "noop"
	}
	d := calibrate(iters)
	if d < time.Microsecond {
		return fmt.Sprintf("%dit-%dns", iters, d.Nanoseconds())
	}
	return fmt.Sprintf("%dit-%dus", iters, d.Microseconds())
}

func labelsFor(sizes []uint32) []string {
	out := make([]string, len(sizes))
	for i, n := range sizes {
		out[i] = label(n)
	}
	return out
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

// TestAllTransportsAgreeOnSpin verifies that all eight transports execute the
// exact same rs_spin arithmetic and return identical uint64 outputs.
func TestAllTransportsAgreeOnSpin(t *testing.T) {
	ctx := context.Background()

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	iso, err := openIsolateProc(2)
	if err != nil {
		t.Fatalf("openIsolateProc: %v", err)
	}
	defer iso.Close()

	pffi, err := openPuregoFFI()
	if err != nil {
		t.Fatalf("openPuregoFFI: %v", err)
	}
	defer pffi.Close()

	wasm, err := openWasmWazero(ctx, 2)
	if err != nil {
		t.Fatalf("openWasmWazero: %v", err)
	}
	defer wasm.Close(ctx)

	sidecar, err := openGrpcSidecar()
	if err != nil {
		t.Fatalf("openGrpcSidecar: %v", err)
	}
	defer sidecar.Close()

	for _, iters := range []uint32{0, 1, 10, 1_000, 10_000} {
		want := cgoSpin(uint64(iters))

		if got := pureGoSpin(uint64(iters)); got != want {
			t.Errorf("PureGo(%d) = %#x, want %#x", iters, got, want)
		}

		gOut, err := h.Call(ctx, spinPayload(iters))
		if err != nil || len(gOut) != 8 {
			t.Fatalf("Gusset(%d): out=%v err=%v", iters, gOut, err)
		}
		if got := binary.LittleEndian.Uint64(gOut); got != want {
			t.Errorf("Gusset(%d) = %#x, want %#x", iters, got, want)
		}

		iOut, err := iso.Call(ctx, spinPayload(iters))
		if err != nil || len(iOut) != 8 {
			t.Fatalf("IsolateIPC(%d): out=%v err=%v", iters, iOut, err)
		}
		if got := binary.LittleEndian.Uint64(iOut); got != want {
			t.Errorf("IsolateIPC(%d) = %#x, want %#x", iters, got, want)
		}

		if got := pffi.Spin(uint64(iters)); got != want {
			t.Errorf("PuregoFFI(%d) = %#x, want %#x", iters, got, want)
		}

		wGot, err := wasm.Spin(ctx, uint64(iters))
		if err != nil {
			t.Fatalf("WasmWazero(%d): %v", iters, err)
		}
		if wGot != want {
			t.Errorf("WasmWazero(%d) = %#x, want %#x", iters, wGot, want)
		}

		sGot, err := sidecar.Spin(ctx, uint64(iters))
		if err != nil {
			t.Fatalf("GrpcSidecar(%d): %v", iters, err)
		}
		if sGot != want {
			t.Errorf("GrpcSidecar(%d) = %#x, want %#x", iters, sGot, want)
		}
	}
}

// BenchmarkBaselinesSerial measures fixed single-caller latency and allocations
// across all eight transports on the identical rs_spin workload.
func BenchmarkBaselinesSerial(b *testing.B) {
	names := labelsFor(workSizes)
	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += pureGoSpin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("RawCgo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += cgoSpin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("SemCgo/"+name, func(b *testing.B) {
			sem := make(chan struct{}, poolSize())
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				sem <- struct{}{}
				acc += cgoSpin(uint64(iters))
				<-sem
			}
			runtime.KeepAlive(acc)
		})

		b.Run("Gusset/"+name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
			if err != nil {
				b.Fatalf("gusset.Open: %v", err)
			}
			defer h.Close()
			ctx := context.Background()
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

		b.Run("IsolateIPC/"+name, func(b *testing.B) {
			p, err := openIsolateProc(poolSize())
			if err != nil {
				b.Fatalf("openIsolateProc: %v", err)
			}
			defer p.Close()
			ctx := context.Background()
			payload := spinPayload(iters)
			if _, err := p.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := p.Call(ctx, payload); err != nil {
					b.Fatalf("Call: %v", err)
				}
			}
		})

		b.Run("PuregoFFI/"+name, func(b *testing.B) {
			pffi, err := openPuregoFFI()
			if err != nil {
				b.Fatalf("openPuregoFFI: %v", err)
			}
			defer pffi.Close()
			runtime.KeepAlive(pffi.Spin(uint64(iters)))
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += pffi.Spin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("WasmWazero/"+name, func(b *testing.B) {
			ctx := context.Background()
			wasm, err := openWasmWazero(ctx, 1)
			if err != nil {
				b.Fatalf("openWasmWazero: %v", err)
			}
			defer wasm.Close(ctx)
			if _, err := wasm.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Spin: %v", err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				v, err := wasm.Spin(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("Spin: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})

		b.Run("GrpcSidecar/"+name, func(b *testing.B) {
			sidecar, err := openGrpcSidecar()
			if err != nil {
				b.Fatalf("openGrpcSidecar: %v", err)
			}
			defer sidecar.Close()
			ctx := context.Background()
			if _, err := sidecar.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Spin: %v", err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				v, err := sidecar.Spin(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("Spin: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})
	}
}

// BenchmarkBaselinesParallel measures throughput under GOMAXPROCS concurrent
// callers across all eight transports, reporting Δthreads and allocations.
func BenchmarkBaselinesParallel(b *testing.B) {
	names := labelsFor(workSizes)
	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += pureGoSpin(uint64(iters))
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
					acc += cgoSpin(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("SemCgo/"+name, func(b *testing.B) {
			sem := make(chan struct{}, poolSize())
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					sem <- struct{}{}
					acc += cgoSpin(uint64(iters))
					<-sem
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
			ctx := context.Background()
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

		b.Run("IsolateIPC/"+name, func(b *testing.B) {
			p, err := openIsolateProc(poolSize())
			if err != nil {
				b.Fatalf("openIsolateProc: %v", err)
			}
			defer p.Close()
			ctx := context.Background()
			payload := spinPayload(iters)
			if _, err := p.Call(ctx, payload); err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := p.Call(ctx, payload); err != nil {
						b.Errorf("Call: %v", err)
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("PuregoFFI/"+name, func(b *testing.B) {
			pffi, err := openPuregoFFI()
			if err != nil {
				b.Fatalf("openPuregoFFI: %v", err)
			}
			defer pffi.Close()
			runtime.KeepAlive(pffi.Spin(uint64(iters)))
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += pffi.Spin(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("WasmWazero/"+name, func(b *testing.B) {
			ctx := context.Background()
			wasm, err := openWasmWazero(ctx, poolSize())
			if err != nil {
				b.Fatalf("openWasmWazero: %v", err)
			}
			defer wasm.Close(ctx)
			if _, err := wasm.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Spin: %v", err)
			}
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := wasm.Spin(ctx, uint64(iters))
					if err != nil {
						b.Errorf("Spin: %v", err)
						return
					}
					acc += v
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("GrpcSidecar/"+name, func(b *testing.B) {
			sidecar, err := openGrpcSidecar()
			if err != nil {
				b.Fatalf("openGrpcSidecar: %v", err)
			}
			defer sidecar.Close()
			ctx := context.Background()
			if _, err := sidecar.Spin(ctx, uint64(iters)); err != nil {
				b.Fatalf("warm-up Spin: %v", err)
			}
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := sidecar.Spin(ctx, uint64(iters))
					if err != nil {
						b.Errorf("Spin: %v", err)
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

const threadPressureConcurrency = 512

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
		b.Logf("absolute peakThreads withheld: this process already measured %s, so "+
			"%s would report %s's threads as its own; run one transport per process (`make bench-baselines`)",
			owner, transport, owner)
		return
	}
	b.ReportMetric(float64(peak), "peakThreads")
}

func runThreadPressure(b *testing.B, transport string, call func() error) {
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
		for j := 0; j < threadPressureConcurrency; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := call(); err != nil {
					b.Errorf("%s failed: %v", transport, err)
				}
			}()
		}
		wg.Wait()
	}
	b.StopTimer()
	close(stop)
	sampler.Wait()
	memSampler.Wait()
	reportPeakThreads(b, transport, peak.Load(), base)
	b.ReportMetric(float64(peakRSS.Load())/1024, "peakRSSmib")
}

// BenchmarkBaselinesThreadPressure dispatches 512 concurrent calls of
// 10_000_000 iterations (~7 ms of work) across each of the eight transports.
// Must be run one transport per process (`make bench-baselines`) because Go
// never destroys an M once created.
func BenchmarkBaselinesThreadPressure(b *testing.B) {
	const iters = 10_000_000
	sub := fmt.Sprintf("conc%d", threadPressureConcurrency)

	b.Run("PureGo/"+sub, func(b *testing.B) {
		runThreadPressure(b, "PureGo", func() error {
			runtime.KeepAlive(pureGoSpin(iters))
			return nil
		})
	})

	b.Run("RawCgo/"+sub, func(b *testing.B) {
		runThreadPressure(b, "RawCgo", func() error {
			runtime.KeepAlive(cgoSpin(iters))
			return nil
		})
	})

	b.Run("SemCgo/"+sub, func(b *testing.B) {
		sem := make(chan struct{}, poolSize())
		runThreadPressure(b, "SemCgo", func() error {
			sem <- struct{}{}
			runtime.KeepAlive(cgoSpin(iters))
			<-sem
			return nil
		})
	})

	b.Run("Gusset/"+sub, func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("gusset.Open: %v", err)
		}
		defer h.Close()
		ctx := context.Background()
		payload := spinPayload(iters)
		if _, err := h.Call(ctx, payload); err != nil {
			b.Fatalf("warm-up Call: %v", err)
		}
		runThreadPressure(b, "Gusset", func() error {
			_, err := h.Call(ctx, payload)
			return err
		})
	})

	b.Run("IsolateIPC/"+sub, func(b *testing.B) {
		p, err := openIsolateProc(poolSize())
		if err != nil {
			b.Fatalf("openIsolateProc: %v", err)
		}
		defer p.Close()
		ctx := context.Background()
		payload := spinPayload(iters)
		if _, err := p.Call(ctx, payload); err != nil {
			b.Fatalf("warm-up Call: %v", err)
		}
		runThreadPressure(b, "IsolateIPC", func() error {
			_, err := p.Call(ctx, payload)
			return err
		})
	})

	b.Run("PuregoFFI/"+sub, func(b *testing.B) {
		pffi, err := openPuregoFFI()
		if err != nil {
			b.Fatalf("openPuregoFFI: %v", err)
		}
		defer pffi.Close()
		runtime.KeepAlive(pffi.Spin(iters))
		runThreadPressure(b, "PuregoFFI", func() error {
			runtime.KeepAlive(pffi.Spin(iters))
			return nil
		})
	})

	b.Run("WasmWazero/"+sub, func(b *testing.B) {
		ctx := context.Background()
		wasm, err := openWasmWazero(ctx, poolSize())
		if err != nil {
			b.Fatalf("openWasmWazero: %v", err)
		}
		defer wasm.Close(ctx)
		if _, err := wasm.Spin(ctx, iters); err != nil {
			b.Fatalf("warm-up Spin: %v", err)
		}
		runThreadPressure(b, "WasmWazero", func() error {
			_, err := wasm.Spin(ctx, iters)
			return err
		})
	})

	b.Run("GrpcSidecar/"+sub, func(b *testing.B) {
		sidecar, err := openGrpcSidecar()
		if err != nil {
			b.Fatalf("openGrpcSidecar: %v", err)
		}
		defer sidecar.Close()
		ctx := context.Background()
		if _, err := sidecar.Spin(ctx, iters); err != nil {
			b.Fatalf("warm-up Spin: %v", err)
		}
		runThreadPressure(b, "GrpcSidecar", func() error {
			_, err := sidecar.Spin(ctx, iters)
			return err
		})
	})
}
