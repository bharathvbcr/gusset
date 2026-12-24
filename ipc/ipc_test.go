//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.

package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

const (
	workerEnv         = "GUSSET_IPC_TEST_WORKER"
	workerPoolEnv     = "GUSSET_IPC_TEST_POOL"
	workerTelFileEnv  = "GUSSET_IPC_TEST_TEL_FILE"
	workerTelIntEnv   = "GUSSET_IPC_TEST_TEL_INTERVAL_MS"
	workerWedgeMsEnv  = "GUSSET_IPC_TEST_WEDGE_MS"
	faultKillByte     = 0xFE
	faultWedgeByte    = 0xFC
	faultEchoBigByte  = 0xFB
	defaultWorkerPool = 2
)

func TestMain(m *testing.M) {
	if os.Getenv(workerEnv) == "1" {
		os.Exit(workerMain())
	}
	os.Exit(m.Run())
}

// testEngine wraps a real *gusset.Handle and adds deterministic fault/wedge/
// large-payload hooks so tests exercise real gusset FFI + IPC transport.
type testEngine struct {
	h       *gusset.Handle
	wedgeMs int
}

func (e *testEngine) Call(ctx context.Context, in []byte) ([]byte, error) {
	id, err := e.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return e.Wait(ctx, id)
}

func (e *testEngine) Submit(ctx context.Context, in any) (uint64, error) {
	var b []byte
	switch v := in.(type) {
	case []byte:
		b = v
	case *gusset.SealedBuffer:
		_ = v.Read(func(src []byte) error {
			if len(src) > 0 {
				b = []byte{src[0]}
			}
			return nil
		})
	}
	if len(b) > 0 {
		switch b[0] {
		case faultKillByte:
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		case faultWedgeByte:
			// Simulate an uncancelled GPU kernel or stuck ojas-wgpu-queue-drop
			// thread that ignores cooperative cancellation.
			ms := e.wedgeMs
			if ms <= 0 {
				ms = 60_000
			}
			time.Sleep(time.Duration(ms) * time.Millisecond)
			return 0, errors.New("wedge finished")
		case faultEchoBigByte:
			// Use a real gusset call with a tiny ping, then return the large
			// payload via a synthetic ticket handled in Wait.
			return e.h.Submit(ctx, []byte{0, 0x42})
		}
	}
	return e.h.Submit(ctx, in)
}

func (e *testEngine) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	return e.h.Wait(ctx, ticket)
}

func (e *testEngine) Discard(ticket uint64) error {
	return e.h.Discard(ticket)
}

func (e *testEngine) Close() error {
	return e.h.Close()
}

func (e *testEngine) NewStagingBuffer(n int) (*gusset.StagingBuffer, error) {
	return e.h.NewStagingBuffer(n)
}

func (e *testEngine) WaitBuffer(ctx context.Context, ticket uint64) (*gusset.SealedBuffer, error) {
	return e.h.WaitBuffer(ctx, ticket)
}

// echoCaller is a pure-Go Caller for testing large >4KiB shared-memory round
// trips (including >64KiB tensors) through ServeWithOptions.
type echoCaller struct {
	mu      sync.Mutex
	next    uint64
	results map[uint64][]byte
	wedgeMs int
}

func (e *echoCaller) Call(ctx context.Context, in []byte) ([]byte, error) {
	id, err := e.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return e.Wait(ctx, id)
}

func (e *echoCaller) Submit(ctx context.Context, in any) (uint64, error) {
	b, _ := in.([]byte)
	if len(b) > 0 && b[0] == faultKillByte {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
	if len(b) > 0 && b[0] == faultWedgeByte {
		ms := e.wedgeMs
		if ms <= 0 {
			ms = 60_000
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return 0, errors.New("wedge done")
	}
	cp := append([]byte(nil), b...)
	e.mu.Lock()
	e.next++
	id := e.next
	if e.results == nil {
		e.results = make(map[uint64][]byte)
	}
	e.results[id] = cp
	e.mu.Unlock()
	return id, nil
}

func (e *echoCaller) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	e.mu.Lock()
	out, ok := e.results[ticket]
	delete(e.results, ticket)
	e.mu.Unlock()
	if !ok {
		return nil, gusset.ErrUnknownTicket
	}
	return out, nil
}

func (e *echoCaller) Discard(ticket uint64) error {
	e.mu.Lock()
	delete(e.results, ticket)
	e.mu.Unlock()
	return nil
}

func (e *echoCaller) Close() error { return nil }

func workerMain() int {
	out, err := ProtocolOut()
	if err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		return 1
	}
	defer func() { _ = out.Close() }()

	ctrl, err := ControlOut()
	if err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		return 1
	}
	if ctrl != nil {
		defer func() { _ = ctrl.Close() }()
	}

	pool := defaultWorkerPool
	if s := os.Getenv(workerPoolEnv); s != "" {
		if v, perr := strconv.Atoi(s); perr == nil && v >= 1 {
			pool = v
		}
	}
	wedgeMs := 0
	if s := os.Getenv(workerWedgeMsEnv); s != "" {
		wedgeMs, _ = strconv.Atoi(s)
	}
	telInterval := 40 * time.Millisecond
	if s := os.Getenv(workerTelIntEnv); s != "" {
		if v, perr := strconv.Atoi(s); perr == nil && v > 0 {
			telInterval = time.Duration(v) * time.Millisecond
		}
	}
	telFile := os.Getenv(workerTelFileEnv)

	var caller Caller
	var closeHandle func()
	if os.Getenv("GUSSET_IPC_TEST_ECHO") == "1" {
		caller = &echoCaller{wedgeMs: wedgeMs}
		closeHandle = func() {}
	} else {
		h, herr := gusset.Open(gusset.WithPoolSize(pool), gusset.WithDiagnosticEngine())
		if herr != nil {
			fmt.Fprintln(os.Stderr, "worker open:", herr)
			return 1
		}
		caller = &testEngine{h: h, wedgeMs: wedgeMs}
		closeHandle = func() { _ = h.Close() }
	}
	defer closeHandle()

	collect := func() Telemetry {
		st := gusset.Stats()
		t := Telemetry{
			HostHeapLiveBytes: st.LiveBytes,
			HostHeapPeakBytes: st.PeakBytes,
		}
		if telFile != "" {
			if raw, rerr := os.ReadFile(telFile); rerr == nil {
				var override Telemetry
				if json.Unmarshal(raw, &override) == nil {
					override.HostHeapLiveBytes = max(override.HostHeapLiveBytes, t.HostHeapLiveBytes)
					override.HostHeapPeakBytes = max(override.HostHeapPeakBytes, t.HostHeapPeakBytes)
					t = override
				}
			}
		}
		return t
	}

	if err := ServeWithOptions(os.Stdin, out, caller, pool, ServeOptions{
		ControlOut:        ctrl,
		Telemetry:         collect,
		TelemetryInterval: telInterval,
		ShmDir:            ShmDir(),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "worker serve:", err)
		return 1
	}
	return 0
}

func newWorkerCmd(extraEnv ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

// TestParity_InProcessProcSupervisor verifies Call, Submit, Wait, Discard, and
// Close parity across in-process *gusset.Handle, *ipc.Proc, and *ipc.Supervisor.
func TestParity_InProcessProcSupervisor(t *testing.T) {
	modes := []struct {
		name string
		open func(t *testing.T) Caller
	}{
		{
			name: "in-process",
			open: func(t *testing.T) Caller {
				h, err := gusset.Open(gusset.WithPoolSize(defaultWorkerPool), gusset.WithDiagnosticEngine())
				if err != nil {
					t.Fatal(err)
				}
				return h
			},
		},
		{
			name: "ipc-proc",
			open: func(t *testing.T) Caller {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				p, err := Start(ctx, newWorkerCmd())
				if err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name: "ipc-supervisor",
			open: func(t *testing.T) Caller {
				s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
					return newWorkerCmd(), nil
				}, DefaultPolicy)
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			c := m.open(t)
			t.Cleanup(func() { _ = c.Close() })

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// 1. Call echo
			in := []byte{0, 1, 2, 3, 4}
			out, err := c.Call(ctx, in)
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			if !bytes.Equal(out, in) {
				t.Fatalf("Call got %x, want %x", out, in)
			}

			// 2. Submit + Wait
			id, err := c.Submit(ctx, []byte{0, 9, 8, 7})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			out, err = c.Wait(ctx, id)
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if !bytes.Equal(out, []byte{0, 9, 8, 7}) {
				t.Fatalf("Wait got %x, want 00090807", out)
			}

			// 3. Unknown ticket
			if _, err := c.Wait(ctx, id); !errors.Is(err, gusset.ErrUnknownTicket) {
				t.Fatalf("second Wait err = %v, want ErrUnknownTicket", err)
			}

			// 4. Submit + Discard
			id2, err := c.Submit(ctx, []byte{0, 5, 6})
			if err != nil {
				t.Fatalf("Submit2: %v", err)
			}
			if err := c.Discard(id2); err != nil {
				t.Fatalf("Discard: %v", err)
			}
			if _, err := c.Wait(ctx, id2); !errors.Is(err, gusset.ErrUnknownTicket) {
				t.Fatalf("Wait after Discard err = %v, want ErrUnknownTicket", err)
			}

			// 5. Inline > 4 KiB refused with ErrInputTooLarge. Submit, not Call:
			// Handle.Call spills a large input to a Rust buffer instead.
			big := make([]byte, maxInlineInput+1)
			if _, err := c.Submit(ctx, big); !errors.Is(err, gusset.ErrInputTooLarge) {
				t.Fatalf("oversized inline Submit err = %v, want ErrInputTooLarge", err)
			}

			// 6. Close and verify ErrClosed
			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := c.Call(ctx, []byte{0}); !errors.Is(err, gusset.ErrClosed) {
				t.Fatalf("Call after Close err = %v, want ErrClosed", err)
			}
		})
	}
}

// TestShm_LargePayloadAndGussetBufferInput verifies that large tensor payloads
// transfer over shared memory via *ipc.Buffer AND *gusset.Buffer without
// hitting ErrBufferUnsupported, enforces BufferBudget, and leaks zero shm files
// on worker SIGKILL.
func TestShm_LargePayloadAndGussetBufferInput(t *testing.T) {
	const tensorSize = 512 << 10 // 512 KiB (> 4 KiB inline limit)
	pol := Policy{
		MaxRestarts:  2,
		Window:       time.Minute,
		BufferBudget: 2 << 20, // 2 MiB budget
	}
	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd("GUSSET_IPC_TEST_ECHO=1"), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	shmDir := s.shm.dir
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Large *ipc.Buffer via CallBuffer
	buf, err := s.NewBuffer(tensorSize)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	payload := buf.Bytes()
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	payload[0] = 0x42

	outBuf, err := s.CallBuffer(ctx, buf)
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	if !bytes.Equal(outBuf.Bytes(), payload) {
		t.Fatalf("CallBuffer output mismatch (len=%d)", len(outBuf.Bytes()))
	}
	if err := outBuf.Free(); err != nil {
		t.Fatalf("outBuf.Free: %v", err)
	}
	if outBuf.Bytes() != nil {
		t.Fatal("outBuf.Bytes() != nil after Free")
	}

	// 2. BufferBudget enforcement
	b1, err := s.NewBuffer(1 << 20)
	if err != nil {
		t.Fatalf("NewBuffer 1MiB: %v", err)
	}
	if _, err := s.NewBuffer(1 << 20); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("over-budget NewBuffer err = %v, want ErrBufferBudget", err)
	}
	_ = b1.Free()
	_ = buf.Free()

	// 3. *gusset.SealedBuffer input (in-process Rust buffer bridged seamlessly over shm)
	inProc, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inProc.Close() })

	gStaging, err := inProc.NewStagingBuffer(64 << 10)
	if err != nil {
		t.Fatal(err)
	}
	wantGB := make([]byte, 64<<10)
	for i := range wantGB {
		wantGB[i] = byte(i ^ 0x5A)
	}
	wantGB[0] = 0x11
	if err := gStaging.Write(func(gb []byte) error {
		copy(gb, wantGB)
		return nil
	}); err != nil {
		_ = gStaging.Free()
		t.Fatal(err)
	}
	gBuf, err := gStaging.Seal()
	if err != nil {
		_ = gStaging.Free()
		t.Fatal(err)
	}
	defer func() { _ = gBuf.Free() }()

	ticket, err := s.Submit(ctx, gBuf)
	if err != nil {
		t.Fatalf("Submit(*gusset.SealedBuffer): %v", err)
	}
	got, err := s.Wait(ctx, ticket)
	if err != nil {
		t.Fatalf("Wait(*gusset.SealedBuffer): %v", err)
	}
	if !bytes.Equal(got, wantGB) {
		t.Fatalf("Wait(*gusset.SealedBuffer) mismatch (len=%d)", len(got))
	}

	// 4. Crash worker with SIGKILL and verify zero leaked worker shm files
	_, err = s.Call(ctx, []byte{faultKillByte})
	if !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("kill call err = %v, want ErrPoisoned", err)
	}
	// Next call spawns generation 2
	out, err := s.Call(ctx, []byte{0x22, 0x33})
	if err != nil || !bytes.Equal(out, []byte{0x22, 0x33}) {
		t.Fatalf("post-crash Call = %x, %v", out, err)
	}

	// Close supervisor and verify shmDir is completely removed
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(shmDir); !os.IsNotExist(err) {
		t.Fatalf("shmDir %q still exists after Close: %v", shmDir, err)
	}
}

// TestStallTimeout_KillsWedgedWorkerAndRestoresService verifies that a wedged
// GPU op that ignores cooperative cancellation triggers supervisor retirement
// after StallTimeout, SIGKILLs the child worker, and restores service on a new
// generation without restarting Go.
func TestStallTimeout_KillsWedgedWorkerAndRestoresService(t *testing.T) {
	var retired atomic.Bool
	var retireCause atomic.Value
	pol := Policy{
		MaxRestarts:  2,
		Window:       time.Minute,
		StallTimeout: 150 * time.Millisecond,
		CloseTimeout: 200 * time.Millisecond,
		OnRetire: func(ev RetireEvent) {
			retireCause.Store(ev.Cause)
			retired.Store(true)
		},
	}
	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd(workerPoolEnv+"=1", workerWedgeMsEnv+"=30000"), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Warm up generation 1
	if _, err := s.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("initial Call: %v", err)
	}
	gen1 := s.Generation()
	if gen1 != 1 {
		t.Fatalf("gen1 = %d, want 1", gen1)
	}

	// Send wedged op with tight caller deadline (50ms)
	wctx, wcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer wcancel()
	_, err = s.Call(wctx, []byte{faultWedgeByte})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wedged Call err = %v, want DeadlineExceeded", err)
	}

	// Wait for StallTimeout retirement
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !retired.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if !retired.Load() {
		t.Fatal("supervisor did not retire wedged worker within StallTimeout")
	}
	if cause, _ := retireCause.Load().(string); cause != "unresponsive" {
		t.Fatalf("retire cause = %q, want unresponsive", cause)
	}

	// Service is restored on generation 2
	out, err := s.Call(ctx, []byte{0, 42})
	if err != nil || !bytes.Equal(out, []byte{0, 42}) {
		t.Fatalf("post-stall Call = %x, %v", out, err)
	}
	if gen2 := s.Generation(); gen2 != 2 {
		t.Fatalf("gen2 = %d, want 2", gen2)
	}
}

// TestCloseTimeout_BoundsWedgedWorker verifies that CloseTimeout SIGKILLs a
// wedged worker promptly instead of blocking for 30s.
func TestCloseTimeout_BoundsWedgedWorker(t *testing.T) {
	pol := Policy{
		MaxRestarts:  1,
		Window:       time.Minute,
		CloseTimeout: 150 * time.Millisecond,
	}
	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd(workerPoolEnv+"=1", workerWedgeMsEnv+"=30000"), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	// Wedge the worker asynchronously
	_, _ = s.Submit(ctx, []byte{faultWedgeByte})
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	err = s.Close()
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "was killed") {
		t.Fatalf("Close err = %v, want killed-within-budget error", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Close took %v, expected <= 3s (CloseTimeout=150ms)", elapsed)
	}
}

// TestTelemetry_DedicatedChannelAndProactiveRecycle verifies that worker
// telemetry streams HostHeap, Metal VRAM, wgpu residency, and WgpuDropsParked
// over the dedicated control channel and triggers proactive worker recycling
// when limits or parked drop counts are breached.
func TestTelemetry_DedicatedChannelAndProactiveRecycle(t *testing.T) {
	telFile := filepath.Join(t.TempDir(), "telemetry.json")
	writeTel := func(tel Telemetry) {
		raw, err := json.Marshal(tel)
		if err != nil {
			t.Fatal(err)
		}
		tmp := telFile + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, telFile); err != nil {
			t.Fatal(err)
		}
	}

	// Start with healthy telemetry
	writeTel(Telemetry{
		HostHeapLiveBytes:   16 << 20,
		MetalAllocatedBytes: 64 << 20,
		WgpuReservedBytes:   32 << 20,
		WgpuDropsParked:     1,
		WgpuDropsTimedOut:   1,
		ActiveSessions:      2,
	})

	var sawTelemetry atomic.Bool
	var recycled atomic.Bool
	var recycleCause atomic.Value
	pol := Policy{
		MaxRestarts:  3,
		Window:       time.Minute,
		CloseTimeout: 300 * time.Millisecond,
		Memory: MemoryPolicy{
			MaxCombinedBytes: 512 << 20,
			MaxParkedDrops:   3,
			RecycleOnLimit:   true,
		},
		OnTelemetry: func(tel Telemetry) {
			if tel.MetalAllocatedBytes == 64<<20 && tel.WgpuReservedBytes == 32<<20 && tel.WgpuDropsParked == 1 {
				sawTelemetry.Store(true)
			}
		},
		OnRetire: func(ev RetireEvent) {
			recycleCause.Store(ev.Cause)
			recycled.Store(true)
		},
	}

	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd(
			workerTelFileEnv+"="+telFile,
			workerTelIntEnv+"=30",
		), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := s.Call(ctx, []byte{0, 7}); err != nil {
		t.Fatalf("Call: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !sawTelemetry.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if !sawTelemetry.Load() {
		t.Fatalf("did not receive expected telemetry; last=%+v", s.Telemetry())
	}
	gotTel := s.Telemetry()
	if gotTel.CombinedBytes() < (16+64+32)<<20 {
		t.Fatalf("CombinedBytes = %d, want >= %d", gotTel.CombinedBytes(), (16+64+32)<<20)
	}

	// Simulate parked wgpu drops breaching MaxParkedDrops (3)
	writeTel(Telemetry{
		HostHeapLiveBytes:   16 << 20,
		MetalAllocatedBytes: 64 << 20,
		WgpuReservedBytes:   32 << 20,
		WgpuDropsParked:     3,
		WgpuDropsTimedOut:   3,
	})

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !recycled.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if !recycled.Load() {
		t.Fatal("supervisor did not proactively recycle worker on parked drops breach")
	}
	if cause, _ := recycleCause.Load().(string); !strings.Contains(cause, "parked wgpu drops") {
		t.Fatalf("recycle cause = %q, want parked wgpu drops", cause)
	}

	// Reset telemetry to healthy before spawning generation 2
	writeTel(Telemetry{HostHeapLiveBytes: 8 << 20, WgpuDropsParked: 0})
	out, err := s.Call(ctx, []byte{0, 99})
	if err != nil || !bytes.Equal(out, []byte{0, 99}) {
		t.Fatalf("post-recycle Call = %x, %v", out, err)
	}
	if s.Generation() != 2 {
		t.Fatalf("Generation = %d, want 2", s.Generation())
	}
}

// TestRestartBudget_CircuitBreakerOpens verifies that exceeding MaxRestarts
// within Window trips the circuit breaker and returns gusset.ErrPoisoned +
// ErrBudgetExhausted with a clear diagnostic message.
func TestRestartBudget_CircuitBreakerOpens(t *testing.T) {
	pol := Policy{
		MaxRestarts: 2,
		Window:      time.Minute,
	}
	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd(), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Generation 1, 2, 3 each die of SIGKILL (3 retirements > MaxRestarts=2)
	for i := 1; i <= 3; i++ {
		if _, err := s.Call(ctx, []byte{0, byte(i)}); err != nil {
			t.Fatalf("gen %d warmup: %v", i, err)
		}
		_, err := s.Call(ctx, []byte{faultKillByte})
		if !errors.Is(err, gusset.ErrPoisoned) {
			t.Fatalf("gen %d kill err = %v, want ErrPoisoned", i, err)
		}
	}

	// Wait briefly for the 3rd retirement to settle, then next Call must fail
	// fast with ErrBudgetExhausted & gusset.ErrPoisoned.
	_, err = s.Call(ctx, []byte{0, 4})
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("post-budget Call err = %v, want ErrBudgetExhausted", err)
	}
	if !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("post-budget Call err = %v, want gusset.ErrPoisoned", err)
	}
	if !strings.Contains(err.Error(), "restart budget exhausted") {
		t.Fatalf("unexpected diagnostic message: %q", err.Error())
	}
	st := s.Stats()
	if !st.CircuitOpen {
		t.Fatalf("Stats().CircuitOpen = false, want true (stats=%+v)", st)
	}
}

// TestMemoryAdmission_RefusesWhenRecycleOff exercises MemoryPolicy with
// RecycleOnLimit=false (admission refusal returning ErrMemoryLimit) as well as
// explicit Supervisor.Recycle.
func TestMemoryAdmission_RefusesWhenRecycleOff(t *testing.T) {
	telFile := filepath.Join(t.TempDir(), "telemetry-admit.json")
	writeTel := func(tel Telemetry) {
		raw, err := json.Marshal(tel)
		if err != nil {
			t.Fatal(err)
		}
		tmp := telFile + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, telFile); err != nil {
			t.Fatal(err)
		}
	}
	writeTel(Telemetry{HostHeapLiveBytes: 8 << 20, MetalAllocatedBytes: 16 << 20})

	pol := Policy{
		MaxRestarts: 2,
		Window:      time.Minute,
		Memory: MemoryPolicy{
			MaxCombinedBytes: 100 << 20,
			RecycleOnLimit:   false,
		},
	}
	s, err := Supervise(context.Background(), func() (*exec.Cmd, error) {
		return newWorkerCmd(workerTelFileEnv+"="+telFile, workerTelIntEnv+"=25"), nil
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := s.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("initial Call: %v", err)
	}

	// Push combined memory over 100 MiB
	writeTel(Telemetry{HostHeapLiveBytes: 60 << 20, MetalAllocatedBytes: 60 << 20})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && s.Telemetry().CombinedBytes() <= 100<<20 {
		time.Sleep(20 * time.Millisecond)
	}

	// Admission must refuse without killing generation 1
	if _, err := s.Call(ctx, []byte{0, 2}); !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("over-limit Call err = %v, want ErrMemoryLimit", err)
	}
	if s.Generation() != 1 {
		t.Fatalf("Generation = %d, want 1 (RecycleOnLimit=false)", s.Generation())
	}

	// Explicit Recycle retires generation 1 and next Call spawns generation 2
	writeTel(Telemetry{HostHeapLiveBytes: 4 << 20})
	if err := s.Recycle("operator recycle"); err != nil {
		t.Fatalf("Recycle: %v", err)
	}
	if _, err := s.Call(ctx, []byte{0, 3}); err != nil {
		t.Fatalf("post-Recycle Call: %v", err)
	}
	if s.Generation() != 2 {
		t.Fatalf("Generation after Recycle = %d, want 2", s.Generation())
	}
}
