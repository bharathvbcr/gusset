//go:build unix

package isolate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset"
)

func mode16Input(size uint32) []byte {
	var in [5]byte
	in[0] = 16
	binary.LittleEndian.PutUint32(in[1:5], size)
	return in[:]
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("descriptor count check uses /proc/self/fd on Linux")
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("ReadDir(/proc/self/fd): %v", err)
	}
	return len(entries)
}

func startWorkerOpts(t *testing.T, opts ...ProcOption) *Proc {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1", modeEnv+"=")
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := Start(ctx, cmd, opts...)
	if err != nil {
		t.Fatalf("Start: %v\nworker stderr:\n%s", err, stderr.String())
	}
	t.Cleanup(func() {
		_ = p.close(5 * time.Second)
		if t.Failed() {
			t.Logf("worker stderr:\n%s", stderr.String())
		}
	})
	return p
}

// Large []byte and *gusset.Buffer inputs (64 KiB, 256 KiB, 1 MiB) succeed
// without returning ErrInputTooLarge or ErrBufferUnsupported.
func TestBridge_LargeInputsAndOutputs(t *testing.T) {
	p := startWorker(t)
	sizes := []int{64 << 10, 256 << 10, 1 << 20}

	for _, sz := range sizes {
		// 1. Large []byte echo via Proc.Call
		in := make([]byte, sz)
		in[0] = 0 // echo mode
		in[1] = 0x42
		in[sz-1] = 0x99
		out, err := p.Call(bg(t), in)
		if err != nil {
			t.Fatalf("Call(%d B) = %v; want nil", sz, err)
		}
		if len(out) != sz || out[1] != 0x42 || out[sz-1] != 0x99 {
			t.Fatalf("Call(%d B) echo mismatch: len=%d", sz, len(out))
		}

		// 2. Large fd-backed *gusset.Buffer via Proc.NewBuffer + CallBuffer
		buf, err := p.NewBuffer(sz)
		if err != nil {
			t.Fatalf("NewBuffer(%d B) = %v", sz, err)
		}
		if align := uintptr(unsafe.Pointer(unsafe.SliceData(buf.Bytes()))) % 64; align != 0 {
			t.Fatalf("NewBuffer(%d B) not 64-byte aligned (rem=%d)", sz, align)
		}
		copy(buf.Bytes(), in)
		outBuf, err := p.CallBuffer(bg(t), buf)
		if err != nil {
			t.Fatalf("CallBuffer(%d B) = %v", sz, err)
		}
		if align := uintptr(unsafe.Pointer(unsafe.SliceData(outBuf.Bytes()))) % 64; align != 0 {
			t.Fatalf("WaitBuffer(%d B) not 64-byte aligned (rem=%d)", sz, align)
		}
		if !bytes.Equal(outBuf.Bytes(), in) {
			t.Fatalf("CallBuffer(%d B) payload mismatch", sz)
		}
		if err := outBuf.Free(); err != nil {
			t.Fatalf("outBuf.Free: %v", err)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("buf.Free: %v", err)
		}

		// 3. Mode-16 generated output via Submit + WaitBuffer
		ticket, err := p.Submit(bg(t), mode16Input(uint32(sz)))
		if err != nil {
			t.Fatalf("Submit(mode 16, %d B) = %v", sz, err)
		}
		genBuf, err := p.WaitBuffer(bg(t), ticket)
		if err != nil {
			t.Fatalf("WaitBuffer(mode 16, %d B) = %v", sz, err)
		}
		if len(genBuf.Bytes()) != sz {
			t.Fatalf("mode 16 len = %d; want %d", len(genBuf.Bytes()), sz)
		}
		if err := genBuf.Free(); err != nil {
			t.Fatalf("genBuf.Free: %v", err)
		}
	}
}

// Supervisor supports large []byte and fd-backed *gusset.Buffer calls.
func TestBridge_SupervisorLargeBuffers(t *testing.T) {
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, BufferBudget: 2 << 20}, nil)
	buf, err := h.s.NewBuffer(256 << 10)
	if err != nil {
		t.Fatalf("Supervisor.NewBuffer = %v", err)
	}
	buf.Bytes()[0] = 0
	buf.Bytes()[256<<10-1] = 0x77
	out, err := h.s.CallBuffer(bg(t), buf)
	if err != nil {
		t.Fatalf("Supervisor.CallBuffer = %v", err)
	}
	if len(out.Bytes()) != 256<<10 || out.Bytes()[256<<10-1] != 0x77 {
		t.Fatalf("Supervisor.CallBuffer mismatch: len=%d", len(out.Bytes()))
	}
	_ = out.Free()
	_ = buf.Free()
}

// Host WithBufferBudget charges fd-backed NewBuffer allocations and releases
// budget on Free, Close, or worker death.
func TestBridge_BufferBudgetAndMaxFDs(t *testing.T) {
	// Negative budget is refused with ErrBadArg.
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1")
	if _, err := Start(bg(t), cmd, WithBufferBudget(-1)); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Start(WithBufferBudget(-1)) = %v; want ErrBadArg", err)
	}

	p := startWorkerOpts(t, WithBufferBudget(128<<10), WithMaxInFlightFDs(4))
	b1, err := p.NewBuffer(64 << 10)
	if err != nil {
		t.Fatalf("NewBuffer #1 = %v", err)
	}
	b2, err := p.NewBuffer(64 << 10)
	if err != nil {
		t.Fatalf("NewBuffer #2 = %v", err)
	}
	if _, err := p.NewBuffer(1); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("NewBuffer past budget = %v; want ErrBufferBudget", err)
	}
	if err := b1.Free(); err != nil {
		t.Fatalf("b1.Free = %v", err)
	}
	if b1.Bytes() != nil {
		t.Fatal("b1.Bytes() != nil after Free")
	}
	b3, err := p.NewBuffer(64 << 10)
	if err != nil {
		t.Fatalf("NewBuffer after Free = %v", err)
	}
	_ = b2.Free()
	_ = b3.Free()

	// Hard cap on in-flight descriptors.
	p2 := startWorkerOpts(t, WithMaxInFlightFDs(3))
	var bufs []*gusset.Buffer
	for i := 0; i < 3; i++ {
		b, err := p2.NewBuffer(4096)
		if err != nil {
			t.Fatalf("NewBuffer %d = %v", i, err)
		}
		bufs = append(bufs, b)
	}
	if _, err := p2.NewBuffer(4096); !errors.Is(err, ErrTooManyFDs) {
		t.Fatalf("4th NewBuffer past fd cap = %v; want ErrTooManyFDs", err)
	}
	_ = bufs[0].Free()
	b4, err := p2.NewBuffer(4096)
	if err != nil {
		t.Fatalf("NewBuffer after freeing one fd = %v", err)
	}
	bufs[0] = b4
	// Close automatically frees/closes remaining live buffers.
	if err := p2.Close(); err != nil {
		t.Fatalf("p2.Close = %v", err)
	}
	for i, b := range bufs {
		if b.Bytes() != nil {
			t.Fatalf("buf[%d].Bytes() != nil after Proc.Close", i)
		}
	}
}

// Descriptor cleanup test: 1,000 consecutive 1 MiB calls followed by SIGKILL
// leaves /proc/self/fd count unchanged after Close.
func TestBridge_DescriptorCleanup1000CallsAndSIGKILL(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("descriptor cleanup test inspects /proc/self/fd on Linux")
	}
	// Stabilize any runtime fds before taking baseline.
	runtime.GC()
	baseline := countOpenFDs(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1", modeEnv+"=")
	p, err := Start(bg(t), cmd)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	req := mode16Input(1 << 20)
	for i := 0; i < 1000; i++ {
		ticket, err := p.Submit(bg(t), req)
		if err != nil {
			t.Fatalf("iter %d Submit: %v", i, err)
		}
		buf, err := p.WaitBuffer(bg(t), ticket)
		if err != nil {
			t.Fatalf("iter %d WaitBuffer: %v", i, err)
		}
		if len(buf.Bytes()) != 1<<20 {
			t.Fatalf("iter %d len = %d; want %d", i, len(buf.Bytes()), 1<<20)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("iter %d Free: %v", i, err)
		}
	}

	// Allocate a live fd-backed buffer and leave it unfreed before SIGKILL to
	// verify automatic cleanup on worker death.
	liveBuf, err := p.NewBuffer(1 << 20)
	if err != nil {
		t.Fatalf("NewBuffer before SIGKILL: %v", err)
	}
	_, err = p.Call(bg(t), []byte{faultKill})
	if !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("SIGKILL Call = %v; want ErrPoisoned", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close after SIGKILL: %v", err)
	}
	if liveBuf.Bytes() != nil {
		t.Fatal("liveBuf.Bytes() != nil after worker SIGKILL + Close")
	}
	runtime.KeepAlive(liveBuf)

	// Allow any background cleanup goroutine a brief moment to settle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := countOpenFDs(t); got <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := countOpenFDs(t); got != baseline {
		t.Fatalf("/proc/self/fd count = %d after 1,000 1 MiB calls + SIGKILL + Close; want %d", got, baseline)
	}
}

// Proactive heartbeat test: a hung worker retires within StallTimeout even
// when ALL pool permits are free.
func TestBridge_HungWorkerRetiresWithFreePermits(t *testing.T) {
	const stall = 250 * time.Millisecond
	h := newHarness(t, Policy{
		MaxRestarts:  2,
		Window:       time.Minute,
		StallTimeout: stall,
	}, func(n int) string {
		if n == 1 {
			return "hang-after-first"
		}
		return ""
	})

	// First Call starts generation 1 and returns cleanly: ALL permits are free!
	if out, err := h.s.Call(bg(t), []byte{0, 0x55}); err != nil || !bytes.Equal(out, []byte{0, 0x55}) {
		t.Fatalf("initial Call = %v, %v", out, err)
	}
	h.s.mu.Lock()
	gen1 := h.s.live
	h.s.mu.Unlock()
	if gen1 == nil || gen1.proc == nil {
		t.Fatal("expected live generation after initial Call")
	}
	if len(gen1.proc.sem) != 0 {
		t.Fatalf("expected 0 held permits, got %d", len(gen1.proc.sem))
	}

	// Wait for proactive heartbeat to retire generation 1 as unresponsive.
	start := time.Now()
	deadline := time.After(3 * time.Second)
	for !gen1.proc.exited() {
		select {
		case <-deadline:
			t.Fatalf("hung worker with free permits did not retire within 3s (StallTimeout=%v)", stall)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung worker took %v to retire (StallTimeout=%v)", elapsed, stall)
	}
	if got := gen1.proc.retireReason(); got != "unresponsive" {
		t.Fatalf("retire cause = %q; want unresponsive", got)
	}

	// Next Call transparently starts generation 2 and succeeds.
	if out, err := h.s.Call(bg(t), []byte{0, 0x66}); err != nil || !bytes.Equal(out, []byte{0, 0x66}) {
		t.Fatalf("Call on replacement = %v, %v", out, err)
	}
	if got := h.starts.Load(); got != 2 {
		t.Fatalf("starts = %d; want 2", got)
	}
}

// Remote AllocStats & AdviseMemoryLimit test: worker Rust LiveBytes reported
// over the Unix control socket are included in host gusset.AdviseMemoryLimit.
func TestBridge_RemoteAllocStatsFeedsAdviseMemoryLimit(t *testing.T) {
	prevLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevLimit)
	})

	p := startWorker(t)
	const totalBudget = int64(256 << 20) // 256 MiB

	// Baseline limit before worker holds a 32 MiB Rust buffer.
	if _, err := p.Ping(bg(t)); err != nil {
		t.Fatalf("initial Ping: %v", err)
	}
	gusset.AdviseMemoryLimit(totalBudget)
	beforeLimit := debug.SetMemoryLimit(-1)

	// Instruct worker to allocate and hold a 32 MiB Rust buffer.
	if _, err := p.Call(bg(t), []byte{testHoldAlloc}); err != nil {
		t.Fatalf("testHoldAlloc: %v", err)
	}
	st, err := p.Ping(bg(t))
	if err != nil {
		t.Fatalf("Ping after alloc: %v", err)
	}
	if st.LiveBytes < 32<<20 {
		t.Fatalf("worker Ping LiveBytes = %d; want >= %d", st.LiveBytes, 32<<20)
	}

	gusset.AdviseMemoryLimit(totalBudget)
	afterLimit := debug.SetMemoryLimit(-1)
	if diff := beforeLimit - afterLimit; diff < 30<<20 {
		t.Fatalf("AdviseMemoryLimit did not reflect remote 32 MiB Rust LiveBytes: before=%d after=%d diff=%d", beforeLimit, afterLimit, diff)
	}

	// Free worker allocation and close worker: host limit recovers.
	if _, err := p.Call(bg(t), []byte{testFreeAlloc}); err != nil {
		t.Fatalf("testFreeAlloc: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	gusset.AdviseMemoryLimit(totalBudget)
	recoveredLimit := debug.SetMemoryLimit(-1)
	if recoveredLimit < beforeLimit-(1<<20) {
		t.Fatalf("AdviseMemoryLimit did not recover after worker Close: before=%d recovered=%d", beforeLimit, recoveredLimit)
	}
}
