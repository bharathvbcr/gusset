package ffibench

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/ebitengine/purego"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
)

// PureGoSpin runs the exact same integer loop as rs_spin (bench/seed/rs) and
// Gusset diagnostic mode 11, entirely in Go with no FFI boundary.
//
//go:noinline
func PureGoSpin(iters uint64) uint64 {
	var acc uint64
	for i := uint64(0); i < iters; i++ {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	return acc
}

// ---------------------------------------------------------------------------
// purego (cdylib via dlopen + pre-registered call)
// ---------------------------------------------------------------------------

var (
	puregoOnce sync.Once
	puregoFn   func(uint64) uint64
	puregoErr  error
)

func cdylibPath() string {
	ext := ".so"
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
	}
	return filepath.Join("..", "rs", "target", "release", "libffibench"+ext)
}

// PuregoSpinFunc returns a pre-registered purego function bound to rs_spin in
// libffibench.{so,dylib}. The library is opened and registered once per process.
func PuregoSpinFunc() (func(uint64) uint64, error) {
	puregoOnce.Do(func() {
		path, err := filepath.Abs(cdylibPath())
		if err != nil {
			puregoErr = fmt.Errorf("resolve cdylib path: %w", err)
			return
		}
		lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			puregoErr = fmt.Errorf("purego.Dlopen(%s): %w (build with `cargo build --release --manifest-path bench/seed/rs/Cargo.toml`)", path, err)
			return
		}
		purego.RegisterLibFunc(&puregoFn, lib, "rs_spin")
	})
	return puregoFn, puregoErr
}

// ---------------------------------------------------------------------------
// wazero (compiled Wasm module with pooled instances)
// ---------------------------------------------------------------------------

type wasmInstance struct {
	mod   api.Module
	fn    api.Function
	stack [1]uint64
}

// WasmPool compiles ffibench.wasm once using wazero's ahead-of-time compiler
// runtime and pools instantiated modules for lock-free concurrent execution.
type WasmPool struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	pool     sync.Pool
	mu       sync.Mutex
	all      []*wasmInstance
}

func wasmPath() string {
	return filepath.Join("..", "rs", "target", "wasm32-unknown-unknown", "release", "ffibench.wasm")
}

func NewWasmPool(ctx context.Context, warm int) (*WasmPool, error) {
	path, err := filepath.Abs(wasmPath())
	if err != nil {
		return nil, fmt.Errorf("resolve wasm path: %w", err)
	}
	wasmBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w (build with `cargo build --release --target wasm32-unknown-unknown --manifest-path bench/seed/rs/Cargo.toml`)", path, err)
	}

	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler())
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("wazero CompileModule: %w", err)
	}

	p := &WasmPool{
		rt:       rt,
		compiled: compiled,
	}
	for i := 0; i < warm; i++ {
		inst, err := p.newInstance(ctx)
		if err != nil {
			_ = p.Close(ctx)
			return nil, err
		}
		p.pool.Put(inst)
	}
	return p, nil
}

func (p *WasmPool) newInstance(ctx context.Context) (*wasmInstance, error) {
	mod, err := p.rt.InstantiateModule(ctx, p.compiled, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, fmt.Errorf("wazero InstantiateModule: %w", err)
	}
	fn := mod.ExportedFunction("rs_spin")
	if fn == nil {
		_ = mod.Close(ctx)
		return nil, errors.New("wazero: exported function rs_spin not found")
	}
	inst := &wasmInstance{mod: mod, fn: fn}
	p.mu.Lock()
	p.all = append(p.all, inst)
	p.mu.Unlock()
	return inst, nil
}

func (p *WasmPool) Spin(ctx context.Context, iters uint64) (uint64, error) {
	inst, _ := p.pool.Get().(*wasmInstance)
	if inst == nil {
		var err error
		inst, err = p.newInstance(ctx)
		if err != nil {
			return 0, err
		}
	}
	inst.stack[0] = iters
	err := inst.fn.CallWithStack(ctx, inst.stack[:])
	res := inst.stack[0]
	p.pool.Put(inst)
	if err != nil {
		return 0, err
	}
	return res, nil
}

func (p *WasmPool) Close(ctx context.Context) error {
	return p.rt.Close(ctx)
}

// ---------------------------------------------------------------------------
// gRPC over persistent Unix domain socket (out-of-process helper)
// ---------------------------------------------------------------------------

const SpinRPCMethod = "/ffibench.Spin/Spin"

// SpinCodec is a minimal 8-byte little-endian gRPC codec for uint64 messages.
// It exercises full gRPC HTTP/2 framing over Unix domain sockets without
// requiring protoc code generation.
type SpinCodec struct{}

func (SpinCodec) Name() string { return "ffibench-u64" }

func (SpinCodec) Marshal(v any) ([]byte, error) {
	p, ok := v.(*uint64)
	if !ok {
		return nil, fmt.Errorf("SpinCodec.Marshal: unexpected type %T", v)
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], *p)
	return buf[:], nil
}

func (SpinCodec) Unmarshal(data []byte, v any) error {
	p, ok := v.(*uint64)
	if !ok {
		return fmt.Errorf("SpinCodec.Unmarshal: unexpected type %T", v)
	}
	if len(data) != 8 {
		return fmt.Errorf("SpinCodec.Unmarshal: got %d bytes, want 8", len(data))
	}
	*p = binary.LittleEndian.Uint64(data)
	return nil
}

func init() {
	encoding.RegisterCodec(SpinCodec{})
}

type SpinServer interface {
	Spin(ctx context.Context, iters *uint64) (*uint64, error)
}

func spinHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	var in uint64
	if err := dec(&in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return srv.(SpinServer).Spin(ctx, &in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: SpinRPCMethod,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return srv.(SpinServer).Spin(ctx, req.(*uint64))
	}
	return interceptor(ctx, &in, info, handler)
}

var SpinServiceDesc = grpc.ServiceDesc{
	ServiceName: "ffibench.Spin",
	HandlerType: (*SpinServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Spin",
			Handler:    spinHandler,
		},
	},
	Streams:  []grpc.StreamDesc{},
	Metadata: "ffibench.proto",
}

// GRPCHarness owns an out-of-process grpchelper server listening on a Unix
// domain socket and a persistent gRPC client connection to it.
type GRPCHarness struct {
	cmd    *exec.Cmd
	conn   *grpc.ClientConn
	tmpDir string
}

func grpcHelperPath() string {
	if p := os.Getenv("FFIBENCH_GRPC_HELPER"); p != "" {
		return p
	}
	return filepath.Join("..", "rs", "target", "release", "grpchelper")
}

func StartGRPCHarness(ctx context.Context) (*GRPCHarness, error) {
	bin, err := filepath.Abs(grpcHelperPath())
	if err != nil {
		return nil, fmt.Errorf("resolve grpchelper path: %w", err)
	}
	if _, err := os.Stat(bin); err != nil {
		return nil, fmt.Errorf("grpchelper binary %s not found: %w (build with `go build -C bench/seed/go -o ../rs/target/release/grpchelper ./cmd/grpchelper`)", bin, err)
	}

	tmpDir, err := os.MkdirTemp("", "ffibench-grpc-*")
	if err != nil {
		return nil, fmt.Errorf("mktemp for grpc socket: %w", err)
	}
	sockPath := filepath.Join(tmpDir, "spin.sock")

	cmd := exec.Command(bin, "-sock", sockPath)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("start grpchelper: %w", err)
	}

	// Wait for the Unix domain socket to start accepting connections.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, dialErr := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = os.RemoveAll(tmpDir)
			return nil, fmt.Errorf("grpchelper did not open %s within 5s: %w", sockPath, dialErr)
		}
		time.Sleep(5 * time.Millisecond)
	}

	conn, err := grpc.NewClient(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(SpinCodec{})),
	)
	if err != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("grpc.NewClient: %w", err)
	}

	h := &GRPCHarness{cmd: cmd, conn: conn, tmpDir: tmpDir}
	// Warm up the persistent connection before callers reset timers.
	if _, err := h.Spin(ctx, 0); err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("grpc warm-up call: %w", err)
	}
	return h, nil
}

func (h *GRPCHarness) Spin(ctx context.Context, iters uint64) (uint64, error) {
	req := iters
	var resp uint64
	if err := h.conn.Invoke(ctx, SpinRPCMethod, &req, &resp); err != nil {
		return 0, err
	}
	return resp, nil
}

func (h *GRPCHarness) Close() error {
	var firstErr error
	if h.conn != nil {
		if err := h.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- h.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = h.cmd.Process.Kill()
			<-done
		}
	}
	if h.tmpDir != "" {
		_ = os.RemoveAll(h.tmpDir)
	}
	return firstErr
}
