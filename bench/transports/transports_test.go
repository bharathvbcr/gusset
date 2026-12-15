package transportbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/bits"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// spinReference is the Go mirror of transportbench::spin_work / Gusset
// diagnostic mode 11, used solely by TestTransportParity to verify every
// transport returns byte-identical 8-byte little-endian outputs.
func spinReference(iters uint64) [8]byte {
	var acc uint64
	for i := uint64(0); i < iters; i++ {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	var out [8]byte
	binary.LittleEndian.PutUint64(out[:], acc)
	return out
}

func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func u64LE(v uint64) [8]byte {
	var out [8]byte
	binary.LittleEndian.PutUint64(out[:], v)
	return out
}

// TestTransportParity confirms all five Go-to-Rust transports return
// byte-identical 8-byte outputs on shared deterministic test vectors.
// `make bench-transports` runs this gate before `bench/record.sh` records any
// timing samples.
func TestTransportParity(t *testing.T) {
	ctx := context.Background()
	vectors := []uint32{0, 1, 7, 100, 1_000, 10_000, 100_000, 1_000_000}

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	wp, err := newWazeroPool(ctx, 2)
	if err != nil {
		t.Fatalf("newWazeroPool: %v", err)
	}
	defer wp.Close(ctx)

	ip, err := newIPCPool(2)
	if err != nil {
		t.Fatalf("newIPCPool: %v", err)
	}
	defer ip.Close()

	for _, iters := range vectors {
		want := spinReference(uint64(iters))

		gotCgo := u64LE(SpinCgo(uint64(iters)))
		if !bytes.Equal(gotCgo[:], want[:]) {
			t.Fatalf("iters=%d: RawCgo %x != want %x", iters, gotCgo, want)
		}

		vPure, err := SpinPurego(uint64(iters))
		if err != nil {
			t.Fatalf("iters=%d: Purego: %v", iters, err)
		}
		gotPure := u64LE(vPure)
		if !bytes.Equal(gotPure[:], want[:]) {
			t.Fatalf("iters=%d: Purego %x != want %x", iters, gotPure, want)
		}

		gotGus, err := h.Call(ctx, spinPayload(iters))
		if err != nil {
			t.Fatalf("iters=%d: Gusset: %v", iters, err)
		}
		if !bytes.Equal(gotGus, want[:]) {
			t.Fatalf("iters=%d: Gusset %x != want %x", iters, gotGus, want)
		}

		vWasm, err := wp.Call(ctx, uint64(iters))
		if err != nil {
			t.Fatalf("iters=%d: Wazero: %v", iters, err)
		}
		gotWasm := u64LE(vWasm)
		if !bytes.Equal(gotWasm[:], want[:]) {
			t.Fatalf("iters=%d: Wazero %x != want %x", iters, gotWasm, want)
		}

		vIPC, err := ip.Call(uint64(iters))
		if err != nil {
			t.Fatalf("iters=%d: UnixIPC: %v", iters, err)
		}
		gotIPC := u64LE(vIPC)
		if !bytes.Equal(gotIPC[:], want[:]) {
			t.Fatalf("iters=%d: UnixIPC %x != want %x", iters, gotIPC, want)
		}
	}
}

// workSizes spans a no-op through ~1 ms of native Rust work.
var workSizes = []uint32{0, 1_000, 10_000, 100_000, 1_000_000}

const (
	calibrateBatch   = time.Millisecond
	calibrateMaxReps = 1 << 22
	burnInProbe      = 20 * time.Millisecond
	burnInMax        = 3 * time.Second
	burnInSettle     = 0.02
)

// burnIn brings the process's CPU clock up before calibrating work-size labels,
// matching bench/seed/go/crossover_test.go so tools/benchplot's 10% calibration
// gate validates equal machine conditions across all 10 transport arms.
var burnIn = sync.OnceFunc(func() {
	deadline := time.Now().Add(burnInMax)
	prev := 0.0
	for time.Now().Before(deadline) {
		reps := 0
		start := time.Now()
		var elapsed time.Duration
		for {
			runtime.KeepAlive(SpinCgo(100_000))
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
	for i := 0; i < 5; i++ {
		reps := 1
		var elapsed time.Duration
		for {
			start := time.Now()
			for r := 0; r < reps; r++ {
				SpinCgo(uint64(iters))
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

func BenchmarkTransportSerial(b *testing.B) {
	names := labelsFor(workSizes)
	ctx := context.Background()

	for i, iters := range workSizes {
		name := names[i]
		ref := spinReference(uint64(iters))
		want := binary.LittleEndian.Uint64(ref[:])

		b.Run("RawCgo/"+name, func(b *testing.B) {
			if got := SpinCgo(uint64(iters)); got != want {
				b.Fatalf("RawCgo parity: got %d want %d", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				acc += SpinCgo(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			fn, err := loadPurego()
			if err != nil {
				b.Fatalf("loadPurego: %v", err)
			}
			if got := fn(uint64(iters)); got != want {
				b.Fatalf("Purego parity: got %d want %d", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				acc += fn(uint64(iters))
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
			out, err := h.Call(ctx, payload)
			if err != nil {
				b.Fatalf("warm-up Call: %v", err)
			}
			if len(out) != 8 || binary.LittleEndian.Uint64(out) != want {
				b.Fatalf("Gusset parity mismatch")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for j := 0; j < b.N; j++ {
				out, err := h.Call(ctx, payload)
				if err != nil {
					b.Fatalf("Call: %v", err)
				}
				if len(out) != 8 || binary.LittleEndian.Uint64(out) != want {
					b.Fatalf("Gusset output mismatch")
				}
			}
		})

		b.Run("Wazero/"+name, func(b *testing.B) {
			wp, err := newWazeroPool(ctx, 1)
			if err != nil {
				b.Fatalf("newWazeroPool: %v", err)
			}
			defer wp.Close(ctx)
			got, err := wp.Call(ctx, uint64(iters))
			if err != nil {
				b.Fatalf("warm-up wazero: %v", err)
			}
			if got != want {
				b.Fatalf("Wazero parity: got %d want %d", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				v, err := wp.Call(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("wazero Call: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})

		b.Run("UnixIPC/"+name, func(b *testing.B) {
			ip, err := newIPCPool(1)
			if err != nil {
				b.Fatalf("newIPCPool: %v", err)
			}
			defer ip.Close()
			got, err := ip.Call(uint64(iters))
			if err != nil {
				b.Fatalf("warm-up ipc: %v", err)
			}
			if got != want {
				b.Fatalf("UnixIPC parity: got %d want %d", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				v, err := ip.Call(uint64(iters))
				if err != nil {
					b.Fatalf("ipc Call: %v", err)
				}
				acc += v
			}
			runtime.KeepAlive(acc)
		})
	}
}

func BenchmarkTransportParallel(b *testing.B) {
	names := labelsFor(workSizes)
	ctx := context.Background()

	for i, iters := range workSizes {
		name := names[i]
		ref := spinReference(uint64(iters))
		want := binary.LittleEndian.Uint64(ref[:])

		b.Run("RawCgo/"+name, func(b *testing.B) {
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += SpinCgo(uint64(iters))
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			fn, err := loadPurego()
			if err != nil {
				b.Fatalf("loadPurego: %v", err)
			}
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += fn(uint64(iters))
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
			out, err := h.Call(ctx, payload)
			if err != nil || len(out) != 8 || binary.LittleEndian.Uint64(out) != want {
				b.Fatalf("warm-up Call failed: err=%v", err)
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

		b.Run("Wazero/"+name, func(b *testing.B) {
			wp, err := newWazeroPool(ctx, poolSize())
			if err != nil {
				b.Fatalf("newWazeroPool: %v", err)
			}
			defer wp.Close(ctx)
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := wp.Call(ctx, uint64(iters))
					if err != nil {
						b.Errorf("wazero Call: %v", err)
						return
					}
					acc += v
				}
				runtime.KeepAlive(acc)
			})
			b.StopTimer()
			b.ReportMetric(float64(gusset.Threads()-before), "Δthreads")
		})

		b.Run("UnixIPC/"+name, func(b *testing.B) {
			ip, err := newIPCPool(poolSize())
			if err != nil {
				b.Fatalf("newIPCPool: %v", err)
			}
			defer ip.Close()
			before := gusset.Threads()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					v, err := ip.Call(uint64(iters))
					if err != nil {
						b.Errorf("ipc Call: %v", err)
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

var (
	threadOwnerMu sync.Mutex
	threadOwner   string
)

func reportPeakThreads(b *testing.B, transport string, peak, base int64) {
	b.ReportMetric(float64(peak-base), "peakDthreads")
	threadOwnerMu.Lock()
	if threadOwner == "" {
		threadOwner = transport
	}
	ok := threadOwner == transport
	owner := threadOwner
	threadOwnerMu.Unlock()
	if !ok {
		b.Logf("absolute peakThreads withheld: process already measured %s (not %s)", owner, transport)
		return
	}
	b.ReportMetric(float64(peak), "peakThreads")
}

// BenchmarkTransportThreads measures peak OS threads and batch wall time when
// 128 concurrent goroutines each invoke ~1 ms of Rust work (1,000,000 iters,
// well past Go sysmon's 20 µs P-retake threshold).
// Run each transport in isolated processes via `RECORD_ISOLATE_REPS=1`.
func BenchmarkTransportThreads(b *testing.B) {
	const (
		conc  = 128
		iters = uint32(1_000_000)
	)
	ctx := context.Background()

	runConc := func(b *testing.B, transport string, call func() error) {
		base := gusset.Threads()
		var peak atomic.Int64
		peak.Store(base)
		stop := make(chan struct{})
		sampler := sampleThreads(stop, &peak)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var wg sync.WaitGroup
			for j := 0; j < conc; j++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := call(); err != nil {
						b.Errorf("%s call failed: %v", transport, err)
					}
				}()
			}
			wg.Wait()
		}
		b.StopTimer()
		close(stop)
		sampler.Wait()
		reportPeakThreads(b, transport, peak.Load(), base)
	}

	b.Run("RawCgo/conc128", func(b *testing.B) {
		runConc(b, "RawCgo", func() error {
			runtime.KeepAlive(SpinCgo(uint64(iters)))
			return nil
		})
	})

	b.Run("Purego/conc128", func(b *testing.B) {
		fn, err := loadPurego()
		if err != nil {
			b.Fatalf("loadPurego: %v", err)
		}
		runConc(b, "Purego", func() error {
			runtime.KeepAlive(fn(uint64(iters)))
			return nil
		})
	})

	b.Run("Gusset/conc128", func(b *testing.B) {
		h, err := gusset.Open(gusset.WithPoolSize(poolSize()), gusset.WithDiagnosticEngine())
		if err != nil {
			b.Fatalf("gusset.Open: %v", err)
		}
		defer h.Close()
		payload := spinPayload(iters)
		if _, err := h.Call(ctx, payload); err != nil {
			b.Fatalf("warm-up Call: %v", err)
		}
		runConc(b, "Gusset", func() error {
			_, err := h.Call(ctx, payload)
			return err
		})
	})

	b.Run("Wazero/conc128", func(b *testing.B) {
		wp, err := newWazeroPool(ctx, poolSize())
		if err != nil {
			b.Fatalf("newWazeroPool: %v", err)
		}
		defer wp.Close(ctx)
		runConc(b, "Wazero", func() error {
			_, err := wp.Call(ctx, uint64(iters))
			return err
		})
	})

	b.Run("UnixIPC/conc128", func(b *testing.B) {
		ip, err := newIPCPool(poolSize())
		if err != nil {
			b.Fatalf("newIPCPool: %v", err)
		}
		defer ip.Close()
		runConc(b, "UnixIPC", func() error {
			_, err := ip.Call(uint64(iters))
			return err
		})
	})
}
