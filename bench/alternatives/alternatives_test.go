package altbench

import (
	"context"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/tetratelabs/wazero"
)

// workSizes matches bench/seed/go/crossover_test.go so every transport is
// compared on the exact same iteration counts.
var workSizes = []uint32{0, 1_000, 1_450, 10_000, 14_500, 100_000, 1_000_000}

var spinSink uint64

// goSpin is byte-identical to rs_spin in bench/seed/rs/src/lib.rs and
// bench/alternatives/rs/src/lib.rs.
func goSpin(iters uint64) uint64 {
	var acc uint64
	for i := uint64(0); i < iters; i++ {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	return acc
}

var (
	puregoOnce sync.Once
	puregoSpin func(uint64) uint64
	puregoErr  error
)

func loadPuregoSpin(tb testing.TB) func(uint64) uint64 {
	tb.Helper()
	puregoOnce.Do(func() {
		ext := "so"
		if runtime.GOOS == "darwin" {
			ext = "dylib"
		}
		libPath := filepath.Join("rs", "target", "release", "libaltbench."+ext)
		lib, err := purego.Dlopen(libPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			puregoErr = fmt.Errorf("dlopen %s: %w (run `make bench-alternatives` to build the Rust library)", libPath, err)
			return
		}
		purego.RegisterLibFunc(&puregoSpin, lib, "rs_spin")
	})
	if puregoErr != nil {
		tb.Fatal(puregoErr)
	}
	return puregoSpin
}

var (
	wasmOnce  sync.Once
	wasmBytes []byte
	wasmErr   error
)

func loadWasmBytes(tb testing.TB) []byte {
	tb.Helper()
	wasmOnce.Do(func() {
		p := filepath.Join("rs", "target", "wasm32-unknown-unknown", "release", "altbench.wasm")
		wasmBytes, wasmErr = os.ReadFile(p)
		if wasmErr != nil {
			wasmErr = fmt.Errorf("read %s: %w (run `make bench-alternatives` to build the Wasm module)", p, wasmErr)
		}
	})
	if wasmErr != nil {
		tb.Fatal(wasmErr)
	}
	return wasmBytes
}

const (
	calibrateBatch   = time.Millisecond
	calibrateMaxReps = 1 << 22
	burnInProbe      = 20 * time.Millisecond
	burnInMax        = 3 * time.Second
	burnInSettle     = 0.02
)

var burnInOnce sync.Once

func burnIn(spin func(uint64) uint64) {
	burnInOnce.Do(func() {
		deadline := time.Now().Add(burnInMax)
		prev := 0.0
		for time.Now().Before(deadline) {
			reps := 0
			start := time.Now()
			var elapsed time.Duration
			for {
				runtime.KeepAlive(spin(100_000))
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
}

func calibrate(spin func(uint64) uint64, iters uint32) time.Duration {
	if iters == 0 {
		return 0
	}
	burnIn(spin)
	best := time.Duration(1<<63 - 1)
	for i := 0; i < 5; i++ {
		reps := 1
		var elapsed time.Duration
		for {
			start := time.Now()
			for r := 0; r < reps; r++ {
				spin(uint64(iters))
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

func label(spin func(uint64) uint64, iters uint32) string {
	if iters == 0 {
		return "noop"
	}
	d := calibrate(spin, iters)
	if d < time.Microsecond {
		return fmt.Sprintf("%dit-%dns", iters, d.Nanoseconds())
	}
	return fmt.Sprintf("%dit-%dus", iters, d.Microseconds())
}

func labelsFor(spin func(uint64) uint64, sizes []uint32) []string {
	out := make([]string, len(sizes))
	for i, n := range sizes {
		out[i] = label(spin, n)
	}
	return out
}

func TestSpinParity(t *testing.T) {
	pSpin := loadPuregoSpin(t)
	ctx := context.Background()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	mod, err := rt.Instantiate(ctx, loadWasmBytes(t))
	if err != nil {
		t.Fatalf("wazero instantiate: %v", err)
	}
	defer mod.Close(ctx)
	wSpin := mod.ExportedFunction("rs_spin")
	if wSpin == nil {
		t.Fatal("wazero module missing exported function rs_spin")
	}

	for _, n := range []uint64{0, 1, 10, 1000, 10_000} {
		want := goSpin(n)
		if got := pSpin(n); got != want {
			t.Fatalf("purego rs_spin(%d) = %#x, want %#x", n, got, want)
		}
		res, err := wSpin.Call(ctx, n)
		if err != nil {
			t.Fatalf("wazero rs_spin(%d): %v", n, err)
		}
		if len(res) != 1 || res[0] != want {
			t.Fatalf("wazero rs_spin(%d) = %v, want [%#x]", n, res, want)
		}
	}
}

// BenchmarkAlternativesSerial measures one call at a time across pure Go,
// wazero (WebAssembly), and purego (CGO_ENABLED=0 dynamic library) on the same
// rs_spin work sizes as BenchmarkCrossoverSerial.
func BenchmarkAlternativesSerial(b *testing.B) {
	pSpin := loadPuregoSpin(b)
	names := labelsFor(pSpin, workSizes)

	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				acc += goSpin(uint64(iters))
			}
			spinSink = acc
		})

		b.Run("Wazero/"+name, func(b *testing.B) {
			ctx := context.Background()
			rt := wazero.NewRuntime(ctx)
			defer rt.Close(ctx)
			mod, err := rt.Instantiate(ctx, loadWasmBytes(b))
			if err != nil {
				b.Fatalf("wazero instantiate: %v", err)
			}
			defer mod.Close(ctx)
			fn := mod.ExportedFunction("rs_spin")
			if fn == nil {
				b.Fatal("wazero module missing rs_spin")
			}
			// Warm-up call before timing.
			if _, err := fn.Call(ctx, uint64(iters)); err != nil {
				b.Fatalf("wazero warm-up: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				res, err := fn.Call(ctx, uint64(iters))
				if err != nil {
					b.Fatalf("wazero call: %v", err)
				}
				acc += res[0]
			}
			spinSink = acc
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for j := 0; j < b.N; j++ {
				acc += pSpin(uint64(iters))
			}
			spinSink = acc
		})
	}
}

// BenchmarkAlternativesParallel measures GOMAXPROCS concurrent callers across
// pure Go, wazero, and purego on the same work sizes as BenchmarkCrossoverParallel.
func BenchmarkAlternativesParallel(b *testing.B) {
	pSpin := loadPuregoSpin(b)
	names := labelsFor(pSpin, workSizes)

	for i, iters := range workSizes {
		name := names[i]

		b.Run("PureGo/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var sink atomic.Uint64
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += goSpin(uint64(iters))
				}
				sink.Add(acc)
			})
			spinSink = sink.Load()
		})

		b.Run("Wazero/"+name, func(b *testing.B) {
			ctx := context.Background()
			rt := wazero.NewRuntime(ctx)
			defer rt.Close(ctx)
			compiled, err := rt.CompileModule(ctx, loadWasmBytes(b))
			if err != nil {
				b.Fatalf("wazero compile: %v", err)
			}
			defer compiled.Close(ctx)

			var mu sync.Mutex
			var sink atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				mu.Lock()
				mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName(""))
				mu.Unlock()
				if err != nil {
					b.Errorf("wazero instantiate: %v", err)
					return
				}
				defer func() {
					mu.Lock()
					_ = mod.Close(ctx)
					mu.Unlock()
				}()
				fn := mod.ExportedFunction("rs_spin")
				var acc uint64
				for pb.Next() {
					res, err := fn.Call(ctx, uint64(iters))
					if err != nil {
						b.Errorf("wazero call: %v", err)
						return
					}
					acc += res[0]
				}
				sink.Add(acc)
			})
			spinSink = sink.Load()
		})

		b.Run("Purego/"+name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var sink atomic.Uint64
			b.RunParallel(func(pb *testing.PB) {
				var acc uint64
				for pb.Next() {
					acc += pSpin(uint64(iters))
				}
				sink.Add(acc)
			})
			spinSink = sink.Load()
		})
	}
}
