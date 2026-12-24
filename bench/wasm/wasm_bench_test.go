package wasmbench

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/gusset"
	"github.com/tetratelabs/wazero"
)

// workSizes matches bench/seed/go/crossover_test.go so the Wasm comparison
// sweeps the exact same iteration counts from noop to ~1 ms of native work.
var workSizes = []uint32{0, 1_000, 1_450, 10_000, 14_500, 100_000, 1_000_000}

func workLabel(iters uint32) string {
	if iters == 0 {
		return "noop"
	}
	return fmt.Sprintf("%dit", iters)
}

// spinPayload encodes an iteration count for Gusset diagnostic mode 11.
func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func loadWasmFixture(tb testing.TB) []byte {
	tb.Helper()
	path := filepath.Join("rs", "target", "wasm32-unknown-unknown", "release", "wasm_spin.wasm")
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("read %s: %v (run `make bench-wasm` or build bench/wasm/rs for wasm32-unknown-unknown)", path, err)
	}
	return data
}

// TestSpinParity verifies that RawCgo, Gusset diagnostic mode 11, and the
// wasm32-unknown-unknown wazero fixture compute the exact same rs_spin result.
func TestSpinParity(t *testing.T) {
	ctx := context.Background()
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	wasmBin := loadWasmFixture(t)
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	compiled, err := r.CompileModule(ctx, wasmBin)
	if err != nil {
		t.Fatalf("wazero CompileModule: %v", err)
	}
	mod, err := r.InstantiateModule(ctx, compiled, wazero.NewModuleConfig())
	if err != nil {
		t.Fatalf("wazero InstantiateModule: %v", err)
	}
	fn := mod.ExportedFunction("rs_spin")
	if fn == nil {
		t.Fatal("wazero module missing exported function rs_spin")
	}

	for _, iters := range []uint32{0, 1, 100, 1_000, 10_000} {
		raw := Spin(uint64(iters))

		out, err := h.Call(ctx, spinPayload(iters))
		if err != nil {
			t.Fatalf("gusset Call(%d): %v", iters, err)
		}
		if len(out) != 8 {
			t.Fatalf("gusset Call(%d): got %d bytes, want 8", iters, len(out))
		}
		gussetVal := binary.LittleEndian.Uint64(out)

		stack := []uint64{uint64(iters)}
		if err := fn.CallWithStack(ctx, stack); err != nil {
			t.Fatalf("wazero rs_spin(%d): %v", iters, err)
		}
		wasmVal := stack[0]

		if raw != gussetVal || raw != wasmVal {
			t.Fatalf("rs_spin(%d) mismatch: raw=%#x gusset=%#x wazero=%#x", iters, raw, gussetVal, wasmVal)
		}
	}
}

// BenchmarkWasmSpin compares raw blocking cgo, native Gusset, and a pure-Go
// Wasm runtime (wazero) on the byte-identical rs_spin loop across workSizes.
//
// Each transport arm is run in its own process by `make bench-wasm` through
// bench/record.sh. The wazero module is pre-compiled and instantiated outside
// b.ResetTimer() so the timed loop measures per-call execution and boundary
// crossing rather than cold compilation.
func BenchmarkWasmSpin(b *testing.B) {
	wasmBin := loadWasmFixture(b)

	for _, iters := range workSizes {
		name := workLabel(iters)

		b.Run("RawCgo/"+name, func(b *testing.B) {
			runtime.KeepAlive(Spin(uint64(iters)))
			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				acc += Spin(uint64(iters))
			}
			runtime.KeepAlive(acc)
		})

		b.Run("Gusset/"+name, func(b *testing.B) {
			h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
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

		b.Run("Wazero/"+name, func(b *testing.B) {
			ctx := context.Background()
			r := wazero.NewRuntime(ctx)
			defer r.Close(ctx)
			compiled, err := r.CompileModule(ctx, wasmBin)
			if err != nil {
				b.Fatalf("wazero CompileModule: %v", err)
			}
			mod, err := r.InstantiateModule(ctx, compiled, wazero.NewModuleConfig())
			if err != nil {
				b.Fatalf("wazero InstantiateModule: %v", err)
			}
			fn := mod.ExportedFunction("rs_spin")
			if fn == nil {
				b.Fatal("wazero module missing exported function rs_spin")
			}

			stack := []uint64{uint64(iters)}
			if err := fn.CallWithStack(ctx, stack); err != nil {
				b.Fatalf("wazero warm-up: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			var acc uint64
			for i := 0; i < b.N; i++ {
				stack[0] = uint64(iters)
				if err := fn.CallWithStack(ctx, stack); err != nil {
					b.Fatalf("wazero rs_spin: %v", err)
				}
				acc += stack[0]
			}
			runtime.KeepAlive(acc)
		})
	}
}
