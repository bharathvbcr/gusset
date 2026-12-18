package baselines

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

type wasmInstance struct {
	mod api.Module
	fn  api.Function
}

type wasmWazeroPool struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	pool     chan *wasmInstance
}

func wasmPath() string {
	return filepath.Join("rs", "target", "wasm32-unknown-unknown", "release", "spin_cdylib.wasm")
}

func openWasmWazero(ctx context.Context, size int) (*wasmWazeroPool, error) {
	p, err := filepath.Abs(wasmPath())
	if err != nil {
		return nil, err
	}
	wasmBytes, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w (run `make bench-baselines` to build wasm32 artifact)", p, err)
	}
	rt := wazero.NewRuntime(ctx)
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("wazero CompileModule: %w", err)
	}
	pool := make(chan *wasmInstance, size)
	for i := 0; i < size; i++ {
		cfg := wazero.NewModuleConfig().WithName(fmt.Sprintf("spin-%d", i))
		mod, err := rt.InstantiateModule(ctx, compiled, cfg)
		if err != nil {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("wazero InstantiateModule: %w", err)
		}
		fn := mod.ExportedFunction("rs_spin")
		if fn == nil {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("wasm module missing exported function rs_spin")
		}
		pool <- &wasmInstance{mod: mod, fn: fn}
	}
	return &wasmWazeroPool{rt: rt, compiled: compiled, pool: pool}, nil
}

func (w *wasmWazeroPool) Spin(ctx context.Context, iters uint64) (uint64, error) {
	inst := <-w.pool
	res, err := inst.fn.Call(ctx, iters)
	w.pool <- inst
	if err != nil {
		return 0, err
	}
	if len(res) != 1 {
		return 0, fmt.Errorf("wazero rs_spin returned %d values, want 1", len(res))
	}
	return res[0], nil
}

func (w *wasmWazeroPool) Close(ctx context.Context) error {
	return w.rt.Close(ctx)
}
