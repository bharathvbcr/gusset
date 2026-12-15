package alternatives

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// DefaultWasmPath returns the expected path to ffibench.wasm built for
// wasm32-unknown-unknown (or FFIBENCH_WASM_PATH if set).
func DefaultWasmPath() string {
	if p := os.Getenv("FFIBENCH_WASM_PATH"); p != "" {
		return p
	}
	return filepath.Join("..", "seed", "rs", "target", "wasm32-unknown-unknown", "release", "ffibench.wasm")
}

type wasmInstance struct {
	mod   api.Module
	fn    api.Function
	stack [1]uint64
}

// WasmPool runs rs_spin inside wazero's optimizing compiler with a pre-compiled
// module and a bounded per-worker instance pool so callers never instantiate on
// the hot path or contend on a single module.
type WasmPool struct {
	rt        wazero.Runtime
	compiled  wazero.CompiledModule
	instances chan *wasmInstance
	all       []*wasmInstance
	closeOnce sync.Once
}

// OpenWasm compiles ffibench.wasm once and pre-instantiates size worker modules.
func OpenWasm(ctx context.Context, wasmPath string, size int) (*WasmPool, error) {
	if wasmPath == "" {
		wasmPath = DefaultWasmPath()
	}
	if size < 1 {
		size = runtime.GOMAXPROCS(0)
		if size < 1 {
			size = 1
		}
	}
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("wasm: read %q: %w", wasmPath, err)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler())
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("wasm: compile %q: %w", wasmPath, err)
	}

	p := &WasmPool{
		rt:        rt,
		compiled:  compiled,
		instances: make(chan *wasmInstance, size),
		all:       make([]*wasmInstance, 0, size),
	}
	for i := 0; i < size; i++ {
		cfg := wazero.NewModuleConfig().WithName(fmt.Sprintf("ffibench-%d", i))
		mod, err := rt.InstantiateModule(ctx, compiled, cfg)
		if err != nil {
			_ = p.Close(ctx)
			return nil, fmt.Errorf("wasm: instantiate worker %d: %w", i, err)
		}
		fn := mod.ExportedFunction("rs_spin")
		if fn == nil {
			_ = p.Close(ctx)
			return nil, fmt.Errorf("wasm: exported function rs_spin not found")
		}
		inst := &wasmInstance{mod: mod, fn: fn}
		p.all = append(p.all, inst)
		p.instances <- inst
	}
	return p, nil
}

// Spin executes rs_spin on a pooled wasm instance using CallWithStack to avoid
// per-call slice allocations.
func (p *WasmPool) Spin(ctx context.Context, iters uint64) (uint64, error) {
	inst := <-p.instances
	inst.stack[0] = iters
	err := inst.fn.CallWithStack(ctx, inst.stack[:])
	res := inst.stack[0]
	p.instances <- inst
	if err != nil {
		return 0, err
	}
	return res, nil
}

// Close releases all pooled instances and the wazero runtime.
func (p *WasmPool) Close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	var err error
	p.closeOnce.Do(func() {
		err = p.rt.Close(ctx)
	})
	return err
}
