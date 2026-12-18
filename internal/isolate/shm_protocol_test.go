package isolate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset"
)

func workerCmd(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	env := append(os.Environ(), workerEnv+"=1")
	if mode != "" {
		env = append(env, modeEnv+"="+mode)
	}
	cmd.Env = env
	return cmd
}

// TestProtocolVersion2Mismatch confirms a worker announcing protocol version 1
// fails the handshake cleanly against the version-2 host.
func TestProtocolVersion2Mismatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := workerCmd(t, "v1-hello")
	p, err := Start(ctx, cmd)
	if err == nil {
		_ = p.Close()
		t.Fatal("Start with bad-version worker succeeded; want handshake failure")
	}
	if !strings.Contains(err.Error(), "version") {
		t.Fatalf("Start error = %q; want version mismatch", err.Error())
	}
}

// TestLargeInputParity verifies 64 KiB, 256 KiB, and 1 MiB payloads succeed
// via NewBuffer, CallBuffer, Submit(*Buffer), and WaitBuffer on both *Proc and
// *Supervisor without ErrInputTooLarge.
func TestLargeInputParity(t *testing.T) {
	sizes := []int{64 << 10, 256 << 10, 1 << 20}

	checkCarrier := func(t *testing.T, name string,
		newBuf func(int) (*gusset.Buffer, error),
		callBuf func(context.Context, *gusset.Buffer) (*gusset.Buffer, error),
		submit func(context.Context, any) (uint64, error),
		waitBuf func(context.Context, uint64) (*gusset.Buffer, error),
	) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			for _, sz := range sizes {
				// 1. Large input buffer echoed back via mode 0 using CallBuffer.
				inBuf, err := newBuf(sz)
				if err != nil {
					t.Fatalf("NewBuffer(%d): %v", sz, err)
				}
				in := inBuf.Bytes()
				if len(in) != sz {
					_ = inBuf.Free()
					t.Fatalf("NewBuffer(%d) len = %d", sz, len(in))
				}
				if uintptr(unsafe.Pointer(unsafe.SliceData(in)))%64 != 0 {
					_ = inBuf.Free()
					t.Fatalf("NewBuffer(%d) is not 64-byte aligned", sz)
				}
				in[0] = 0 // diagnostic echo
				for i := 1; i < sz; i++ {
					in[i] = byte(i*31 + 7)
				}

				outBuf, err := callBuf(ctx, inBuf)
				if err != nil {
					_ = inBuf.Free()
					t.Fatalf("CallBuffer(%d): %v", sz, err)
				}
				out := outBuf.Bytes()
				if uintptr(unsafe.Pointer(unsafe.SliceData(out)))%64 != 0 {
					_ = outBuf.Free()
					_ = inBuf.Free()
					t.Fatalf("CallBuffer(%d) output is not 64-byte aligned", sz)
				}
				if !bytes.Equal(out, in) {
					_ = outBuf.Free()
					_ = inBuf.Free()
					t.Fatalf("CallBuffer(%d) payload mismatch", sz)
				}
				if err := outBuf.Free(); err != nil {
					t.Fatalf("outBuf.Free: %v", err)
				}
				if outBuf.Bytes() != nil {
					t.Fatalf("outBuf.Bytes() non-nil after Free")
				}

				// 2. Submit(*Buffer) + WaitBuffer round trip.
				ticket, err := submit(ctx, inBuf)
				if err != nil {
					_ = inBuf.Free()
					t.Fatalf("Submit(*Buffer %d): %v", sz, err)
				}
				outBuf2, err := waitBuf(ctx, ticket)
				if err != nil {
					_ = inBuf.Free()
					t.Fatalf("WaitBuffer(%d): %v", sz, err)
				}
				if !bytes.Equal(outBuf2.Bytes(), in) {
					_ = outBuf2.Free()
					_ = inBuf.Free()
					t.Fatalf("WaitBuffer(%d) payload mismatch", sz)
				}
				if err := outBuf2.Free(); err != nil {
					t.Fatalf("outBuf2.Free: %v", err)
				}
				if err := inBuf.Free(); err != nil {
					t.Fatalf("inBuf.Free: %v", err)
				}

				// 3. Mode 16 generated output of sz bytes via CallBuffer.
				reqBuf, err := newBuf(6)
				if err != nil {
					t.Fatalf("NewBuffer(6): %v", err)
				}
				req := reqBuf.Bytes()
				req[0] = 16
				binary.LittleEndian.PutUint32(req[1:5], uint32(sz))
				req[5] = 0x3C
				genBuf, err := callBuf(ctx, reqBuf)
				_ = reqBuf.Free()
				if err != nil {
					t.Fatalf("CallBuffer(mode 16, %d): %v", sz, err)
				}
				gen := genBuf.Bytes()
				if len(gen) != sz {
					_ = genBuf.Free()
					t.Fatalf("mode 16 len = %d, want %d", len(gen), sz)
				}
				for _, idx := range []int{0, 1, 63, 4096, sz / 2, sz - 1} {
					if want := byte(idx) ^ 0x3C; gen[idx] != want {
						_ = genBuf.Free()
						t.Fatalf("mode 16 byte[%d] = %#x, want %#x", idx, gen[idx], want)
					}
				}
				if err := genBuf.Free(); err != nil {
					t.Fatalf("genBuf.Free: %v", err)
				}
			}
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := Start(ctx, workerCmd(t, ""))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	checkCarrier(t, "Proc", p.NewBuffer, p.CallBuffer, p.Submit, p.WaitBuffer)

	h := newHarness(t, Policy{MaxRestarts: 1, Window: time.Minute}, nil)
	checkCarrier(t, "Supervisor", h.s.NewBuffer, h.s.CallBuffer, h.s.Submit, h.s.WaitBuffer)
}

// TestBufferBudgetEnforcement verifies host-side WithBufferBudget and
// Policy.BufferBudget enforce limits and release budget on Free and Close.
func TestBufferBudgetEnforcement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const budget = 1 << 20 // 1 MiB
	p, err := Start(ctx, workerCmd(t, ""), WithBufferBudget(budget))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close() }()

	b1, err := p.NewBuffer(768 << 10)
	if err != nil {
		t.Fatalf("NewBuffer(768KiB): %v", err)
	}
	if _, err := p.NewBuffer(512 << 10); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("NewBuffer(512KiB) over budget = %v, want ErrBufferBudget", err)
	}
	if err := b1.Free(); err != nil {
		t.Fatalf("b1.Free: %v", err)
	}
	b2, err := p.NewBuffer(1 << 20)
	if err != nil {
		t.Fatalf("NewBuffer(1MiB) after Free: %v", err)
	}
	if err := b2.Free(); err != nil {
		t.Fatalf("b2.Free: %v", err)
	}

	// Supervisor budget enforcement.
	h := newHarness(t, Policy{
		MaxRestarts:  1,
		Window:       time.Minute,
		BufferBudget: budget,
	}, nil)
	s := h.s

	sb1, err := s.NewBuffer(budget)
	if err != nil {
		t.Fatalf("Supervisor.NewBuffer(1MiB): %v", err)
	}
	if _, err := s.NewBuffer(1); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("Supervisor.NewBuffer(1) over budget = %v, want ErrBufferBudget", err)
	}
	if err := sb1.Free(); err != nil {
		t.Fatalf("sb1.Free: %v", err)
	}
	sb2, err := s.NewBuffer(budget)
	if err != nil {
		t.Fatalf("Supervisor.NewBuffer(1MiB) after Free: %v", err)
	}
	_ = sb2.Free()
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" {
		return -1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("ReadDir /proc/self/fd: %v", err)
	}
	return len(entries)
}

func countShmMappings(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" {
		return -1
	}
	data, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatalf("ReadFile /proc/self/maps: %v", err)
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "memfd:gusset-shm") {
			count++
		}
	}
	return count
}

// TestCrashOwnership_SIGKILLDuring1MiBCall verifies killing the worker with
// SIGKILL during an active 1 MiB shared-memory call returns ErrPoisoned,
// leaks 0 file descriptors or mmap mappings, releases the host buffer budget,
// and never lets a host slice read unmapped memory.
func TestCrashOwnership_SIGKILLDuring1MiBCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fdsBefore := countOpenFDs(t)
	mapsBefore := countShmMappings(t)

	gate := filepath.Join(t.TempDir(), "gate")
	cmd := workerCmd(t, "")
	cmd.Env = append(cmd.Env, gateFileEnv+"="+gate)

	const budget = 1 << 20
	p, err := Start(ctx, cmd, WithBufferBudget(budget))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	inBuf, err := p.NewBuffer(1 << 20)
	if err != nil {
		_ = p.Close()
		t.Fatalf("NewBuffer(1MiB): %v", err)
	}
	in := inBuf.Bytes()
	in[0] = faultGateEcho
	in[1] = 0xAB
	in[len(in)-1] = 0xCD

	callDone := make(chan error, 1)
	go func() {
		_, cerr := p.CallBuffer(ctx, inBuf)
		callDone <- cerr
	}()

	// Give the worker time to enter the gated 1 MiB CallBuffer.
	time.Sleep(50 * time.Millisecond)

	// Kill the worker with SIGKILL while the 1 MiB SHM call is active.
	if err := syscall.Kill(p.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}

	select {
	case cerr := <-callDone:
		if !errors.Is(cerr, gusset.ErrPoisoned) {
			t.Fatalf("CallBuffer after SIGKILL = %v, want ErrPoisoned", cerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CallBuffer did not return after SIGKILL")
	}

	// Host still holds inBuf: its mapping MUST remain readable until Free/Close
	// (never unmapped underneath a live Buffer).
	if got := inBuf.Bytes(); len(got) != 1<<20 || got[1] != 0xAB || got[len(got)-1] != 0xCD {
		t.Fatalf("inBuf.Bytes() corrupted or nil while still held by host")
	}

	// Free inBuf: releases budget and unmaps segment since worker has exited.
	if err := inBuf.Free(); err != nil {
		t.Fatalf("inBuf.Free: %v", err)
	}
	if inBuf.Bytes() != nil {
		t.Fatal("inBuf.Bytes() non-nil after Free")
	}
	if used := p.budget.used.Load(); used != 0 {
		t.Fatalf("budget used after Free = %d, want 0", used)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close after SIGKILL: %v", err)
	}

	if runtime.GOOS == "linux" {
		if mapsAfter := countShmMappings(t); mapsAfter != mapsBefore {
			t.Fatalf("SHM mappings leaked: before=%d after=%d", mapsBefore, mapsAfter)
		}
		if fdsAfter := countOpenFDs(t); fdsAfter > fdsBefore {
			t.Fatalf("file descriptors leaked: before=%d after=%d", fdsBefore, fdsAfter)
		}
	}
}

// TestHeartbeatLiveness_WedgedThreadWithFreePermit verifies that wedging one
// worker engine thread while at least one pool permit remains free triggers
// supervisor retirement within StallTimeout.
func TestHeartbeatLiveness_WedgedThreadWithFreePermit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// workerPool is 2. We will strand 1 permit in Rust (mode 9 sleeping 2.55s)
	// while the 2nd permit stays completely free.
	const stallTimeout = 400 * time.Millisecond
	h := newHarness(t, Policy{
		MaxRestarts:  2,
		Window:       time.Minute,
		StallTimeout: stallTimeout,
	}, nil)
	s := h.s

	// Warm up generation 1.
	if out, err := s.Call(ctx, []byte{0, 0x11}); err != nil || !bytes.Equal(out, []byte{0, 0x11}) {
		t.Fatalf("initial Call = %v, %v", out, err)
	}
	pid1 := pidOf(s)
	if pid1 == 0 {
		t.Fatal("no live worker pid")
	}

	// Submit ONE mode-9 job that sleeps 20s (200 * 100ms? No: payload[1]*10ms, so 250 -> 2.5s)
	// Wait: mode 9 sleeps payload[1]*10 ms; 255 -> 2.55s, which is > 6x stallTimeout (400ms)!
	// Cancel it after 30ms so 1 Rust thread is stranded while 1 permit remains free.
	shortCtx, shortCancel := context.WithTimeout(ctx, 30*time.Millisecond)
	_, err := s.Call(shortCtx, []byte{opSlow, 255})
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled slow Call = %v, want DeadlineExceeded", err)
	}

	// Supervisor's proactive heartbeat must detect the stranded thread and retire
	// generation 1 even though 1 of 2 pool permits is still free.
	startWait := time.Now()
	deadline := startWait.Add(4 * time.Second)
	retired := false
	for time.Now().Before(deadline) {
		if pidOf(s) != pid1 {
			retired = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !retired {
		t.Fatalf("worker pid %d was NOT retired within %v despite wedged Rust thread (free permit remained)", pid1, time.Since(startWait))
	}

	// Subsequent call must succeed on a fresh replacement generation.
	out, err := s.Call(ctx, []byte{0, 0x22})
	if err != nil || !bytes.Equal(out, []byte{0, 0x22}) {
		t.Fatalf("Call on replacement = %v, %v", out, err)
	}
	pid2 := pidOf(s)
	if pid2 == 0 || pid2 == pid1 {
		t.Fatalf("replacement pid = %d, want != %d", pid2, pid1)
	}
}

// TestMemoryVisibility_Worker32MiBUpdatesStatsAndLimit verifies that allocating
// 32 MiB inside an isolated worker updates host gusset.Stats() and lowers the
// Go memory limit set by gusset.AdviseMemoryLimit.
func TestMemoryVisibility_Worker32MiBUpdatesStatsAndLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	prevLimit := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(prevLimit)

	baseStats := gusset.Stats()

	p, err := Start(ctx, workerCmd(t, ""))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close() }()

	const allocSize = 32 << 20 // 32 MiB
	req := make([]byte, 5)
	req[0] = faultAllocHold
	binary.LittleEndian.PutUint32(req[1:5], allocSize)
	if _, err := p.Call(ctx, req); err != nil {
		t.Fatalf("faultAllocHold(32MiB): %v", err)
	}

	// Wait briefly for the worker's control-channel AllocStats update to arrive.
	deadline := time.Now().Add(3 * time.Second)
	var liveDelta uint64
	for time.Now().Before(deadline) {
		st := gusset.Stats()
		if st.LiveBytes >= baseStats.LiveBytes+allocSize {
			liveDelta = st.LiveBytes - baseStats.LiveBytes
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if liveDelta < allocSize {
		t.Fatalf("host gusset.Stats().LiveBytes delta = %d, want >= %d", liveDelta, allocSize)
	}

	// AdviseMemoryLimit must subtract the worker's 32 MiB from totalBudget.
	// AdviseMemoryLimit returns the previous limit; query the applied limit via SetMemoryLimit(-1).
	const totalBudget = 128 << 20 // 128 MiB
	_ = gusset.AdviseMemoryLimit(totalBudget)
	applied := debug.SetMemoryLimit(-1)
	maxExpected := int64(totalBudget) - int64(allocSize)
	if applied > maxExpected {
		t.Fatalf("AdviseMemoryLimit(128MiB) applied = %d, want <= %d (must subtract worker 32MiB)", applied, maxExpected)
	}

	// Free the worker's 32 MiB allocation and confirm stats drop back.
	if _, err := p.Call(ctx, []byte{faultAllocFree}); err != nil {
		t.Fatalf("faultAllocFree: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := gusset.Stats()
		if st.LiveBytes <= baseStats.LiveBytes+(1<<20) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := gusset.Stats().LiveBytes; got > baseStats.LiveBytes+(1<<20) {
		t.Fatalf("LiveBytes after faultAllocFree = %d, want <= %d", got, baseStats.LiveBytes+(1<<20))
	}
}
