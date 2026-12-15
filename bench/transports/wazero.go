package transportbench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// wazeroPool holds a fixed pool of pre-instantiated WebAssembly module
// instances (each exporting tb_spin) backed by one compiled module.
//
// A wazero Module instance is not safe for concurrent calls from multiple
// goroutines, so parallel and concurrent benchmarks borrow from a bounded pool
// sized to GOMAXPROCS, matching Gusset's worker pool.
type wazeroPool struct {
	rt    wazero.Runtime
	slots chan api.Function
	mods  []api.Module
}

func newWazeroPool(ctx context.Context, size int) (*wazeroPool, error) {
	if size < 1 {
		size = 1
	}
	wasmPath, err := filepath.Abs(filepath.Join("rs", "target", "wasm32-unknown-unknown", "release", "transportbench.wasm"))
	if err != nil {
		return nil, err
	}
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("read wasm %s: %w", wasmPath, err)
	}

	rt := wazero.NewRuntime(ctx)
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("compile wasm: %w", err)
	}

	p := &wazeroPool{
		rt:    rt,
		slots: make(chan api.Function, size),
		mods:  make([]api.Module, 0, size),
	}
	for i := 0; i < size; i++ {
		cfg := wazero.NewModuleConfig().WithName(fmt.Sprintf("tb-%d", i))
		mod, err := rt.InstantiateModule(ctx, compiled, cfg)
		if err != nil {
			_ = p.Close(ctx)
			return nil, fmt.Errorf("instantiate wasm %d: %w", i, err)
		}
		fn := mod.ExportedFunction("tb_spin")
		if fn == nil {
			_ = p.Close(ctx)
			return nil, fmt.Errorf("wasm module missing exported function tb_spin")
		}
		p.mods = append(p.mods, mod)
		p.slots <- fn
	}
	return p, nil
}

func (p *wazeroPool) Call(ctx context.Context, iters uint64) (uint64, error) {
	fn := <-p.slots
	defer func() { p.slots <- fn }()

	var stack [1]uint64
	stack[0] = iters
	if err := fn.CallWithStack(ctx, stack[:]); err != nil {
		return 0, err
	}
	return stack[0], nil
}

func (p *wazeroPool) Close(ctx context.Context) error {
	return p.rt.Close(ctx)
}
