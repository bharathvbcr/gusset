package isolate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// TestLargeByteSliceInputsSucceed verifies that 64 KiB, 256 KiB, and 1 MiB
// []byte inputs succeed over both Proc and Supervisor without ErrInputTooLarge.
func TestLargeByteSliceInputsSucceed(t *testing.T) {
	sizes := []int{64 << 10, 256 << 10, 1 << 20}

	t.Run("proc", func(t *testing.T) {
		p := startWorker(t)
		for _, sz := range sizes {
			in := make([]byte, sz)
			in[0] = 0 // diagnostic echo
			for i := 1; i < sz; i++ {
				in[i] = byte(i*31 + 7)
			}
			out, err := p.Call(bg(t), in)
			if err != nil {
				t.Fatalf("Proc.Call(%d B) = %v; want nil", sz, err)
			}
			if !bytes.Equal(out, in) {
				t.Fatalf("Proc.Call(%d B) echoed %d bytes with mismatch", sz, len(out))
			}
		}
	})

	t.Run("supervisor", func(t *testing.T) {
		h := newHarness(t, DefaultPolicy, nil)
		for _, sz := range sizes {
			in := make([]byte, sz)
			in[0] = 0 // diagnostic echo
			for i := 1; i < sz; i++ {
				in[i] = byte(i*17 + 3)
			}
			out, err := h.s.Call(bg(t), in)
			if err != nil {
				t.Fatalf("Supervisor.Call(%d B) = %v; want nil", sz, err)
			}
			if !bytes.Equal(out, in) {
				t.Fatalf("Supervisor.Call(%d B) echoed %d bytes with mismatch", sz, len(out))
			}
		}
	})
}

// TestConfigurableMaxInputBytes exercises both custom lower and higher
// MaxInputBytes settings on Start and Supervise, plus out-of-range refusals.
func TestConfigurableMaxInputBytes(t *testing.T) {
	// Invalid StartOption values are refused before starting the process.
	for _, bad := range []int{0, -1, gusset.MaxBufferBytes + 1} {
		cmd := exec.Command("true")
		if _, err := Start(bg(t), cmd, WithMaxInputBytes(bad)); err == nil {
			t.Fatalf("Start(WithMaxInputBytes(%d)) = nil; want error", bad)
		}
	}

	// Custom lower ceiling on Proc.
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1")
	p, err := Start(bg(t), cmd, WithMaxInputBytes(8192))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	okIn := make([]byte, 8192)
	okIn[0] = 0
	if out, err := p.Call(bg(t), okIn); err != nil || len(out) != 8192 {
		t.Fatalf("Call(8192 B) = len %d, %v; want 8192, nil", len(out), err)
	}
	if _, err := p.Call(bg(t), make([]byte, 8193)); !errors.Is(err, gusset.ErrInputTooLarge) {
		t.Fatalf("Call(8193 B) = %v; want ErrInputTooLarge", err)
	}

	// Invalid Policy.MaxInputBytes values are refused by Supervise.
	f := func() (*exec.Cmd, error) { return exec.Command("true"), nil }
	for _, bad := range []int{-1, gusset.MaxBufferBytes + 1} {
		if _, err := Supervise(bg(t), f, Policy{MaxRestarts: 1, Window: time.Minute, MaxInputBytes: bad}); !errors.Is(err, errBadMaxInput) {
			t.Fatalf("Supervise(MaxInputBytes=%d) = %v; want errBadMaxInput", bad, err)
		}
	}

	// Custom Policy.MaxInputBytes on Supervisor.
	h := newHarness(t, Policy{MaxRestarts: 1, Window: time.Minute, MaxInputBytes: 16384}, nil)
	if _, err := h.s.Call(bg(t), make([]byte, 16385)); !errors.Is(err, gusset.ErrInputTooLarge) {
		t.Fatalf("Supervisor.Call(16385 B) = %v; want ErrInputTooLarge", err)
	}
	in16 := make([]byte, 16384)
	in16[0] = 0
	if out, err := h.s.Call(bg(t), in16); err != nil || len(out) != 16384 {
		t.Fatalf("Supervisor.Call(16384 B) = len %d, %v; want 16384, nil", len(out), err)
	}
}

// TestHeartbeat_WedgedEngineThreadWithFreePermitsIsRetired verifies that a
// worker whose engine thread hangs on a cancelled job while other pool permits
// remain free is retired by Supervisor within StallTimeout.
func TestHeartbeat_WedgedEngineThreadWithFreePermitsIsRetired(t *testing.T) {
	const stall = 300 * time.Millisecond
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	oldPID := h.echo()

	h.s.mu.Lock()
	oldProc := h.s.live.proc
	h.s.mu.Unlock()

	// Submit ONE non-cooperative 2.55s job (mode 9) on a 2-permit pool, then
	// cancel it quickly via a 30ms caller deadline. One permit stays FREE.
	cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, err := h.s.Call(cctx, []byte{opSlow, 255})
	ccancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung Call = %v; want DeadlineExceeded", err)
	}
	if len(oldProc.sem) >= cap(oldProc.sem) {
		t.Fatalf("permits %d/%d; test requires at least one free permit", len(oldProc.sem), cap(oldProc.sem))
	}

	// Supervisor's control-pipe heartbeat must retire the worker promptly
	// (near StallTimeout, well before the 2.55s mode-9 sleep finishes).
	start := time.Now()
	deadline := time.After(1500 * time.Millisecond)
	for !oldProc.exited() {
		select {
		case <-deadline:
			t.Fatalf("worker still alive %v after engine thread hung with free permits (stall=%v)", time.Since(start), stall)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := oldProc.retireReason(); got != "unresponsive" {
		t.Fatalf("retire cause = %q; want unresponsive", got)
	}

	// Next Call starts a healthy replacement worker.
	newPID := h.echo()
	if newPID == oldPID {
		t.Fatalf("replacement pid %d == old pid %d", newPID, oldPID)
	}
	if got := h.starts.Load(); got != 2 {
		t.Fatalf("starts = %d; want 2", got)
	}
}

// TestHeartbeat_FrozenIdleWorkerWithAllPermitsFreeIsRetired verifies that a
// worker frozen with SIGSTOP while completely idle (all permits free) is
// detected by the control-pipe heartbeat and retired within StallTimeout.
func TestHeartbeat_FrozenIdleWorkerWithAllPermitsFreeIsRetired(t *testing.T) {
	const stall = 250 * time.Millisecond
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	oldPID := h.echo()

	h.s.mu.Lock()
	oldProc := h.s.live.proc
	h.s.mu.Unlock()

	if err := syscall.Kill(oldPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP(%d): %v", oldPID, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(oldPID, syscall.SIGKILL)
	})

	start := time.Now()
	deadline := time.After(2 * time.Second)
	for !oldProc.exited() {
		select {
		case <-deadline:
			t.Fatalf("SIGSTOPped idle worker still alive after %v (stall=%v)", time.Since(start), stall)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := oldProc.retireReason(); got != "unresponsive" {
		t.Fatalf("retire cause = %q; want unresponsive", got)
	}
	newPID := h.echo()
	if newPID == oldPID {
		t.Fatalf("replacement pid %d == old pid %d", newPID, oldPID)
	}
}

// TestMemoryAccounting_WorkerAllocStatsAndAdviseMemoryLimit verifies that
// worker Rust allocations appear in Proc.AllocStats and Supervisor.AllocStats
// and reduce the Go memory limit set by isolate.AdviseMemoryLimit.
func TestMemoryAccounting_WorkerAllocStatsAndAdviseMemoryLimit(t *testing.T) {
	const allocSize = 32 << 20 // 32 MiB
	const totalBudget = int64(256 << 20)

	prevLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

	// Non-destructive query when total < 0.
	if got := AdviseMemoryLimit(-1, gusset.AllocStats{LiveBytes: allocSize}); got != prevLimit {
		t.Fatalf("AdviseMemoryLimit(-1) = %d; want %d", got, prevLimit)
	}

	h := newHarness(t, DefaultPolicy, nil)
	_ = h.echo()

	baseStats := h.s.AllocStats()

	// Ask the worker to allocate and hold a 32 MiB Rust Buffer.
	holdReq := make([]byte, 5)
	holdReq[0] = faultAllocHold
	binary.LittleEndian.PutUint32(holdReq[1:5], uint32(allocSize))
	if _, err := h.s.Call(bg(t), holdReq); err != nil {
		t.Fatalf("faultAllocHold: %v", err)
	}

	supStats := h.s.AllocStats()
	h.s.mu.Lock()
	procStats := h.s.live.proc.AllocStats()
	h.s.mu.Unlock()

	for name, st := range map[string]gusset.AllocStats{"Supervisor": supStats, "Proc": procStats} {
		if st.LiveBytes < baseStats.LiveBytes+allocSize {
			t.Fatalf("%s.AllocStats().LiveBytes = %d; want at least %d (base %d + %d)",
				name, st.LiveBytes, baseStats.LiveBytes+allocSize, baseStats.LiveBytes, allocSize)
		}
		if st.PeakBytes < allocSize {
			t.Fatalf("%s.AllocStats().PeakBytes = %d; want >= %d", name, st.PeakBytes, allocSize)
		}
		if st.AllocCount == 0 {
			t.Fatalf("%s.AllocStats().AllocCount = 0; want > 0", name)
		}
	}

	// Host AdviseMemoryLimit must subtract both local and remote Rust LiveBytes.
	AdviseMemoryLimit(totalBudget, supStats)
	gotLimit := debug.SetMemoryLimit(-1)
	maxExpected := totalBudget - int64(supStats.LiveBytes)
	if gotLimit > maxExpected {
		t.Fatalf("Go memory limit = %d; want <= %d (total %d - remoteLive %d)",
			gotLimit, maxExpected, totalBudget, supStats.LiveBytes)
	}

	// Floor check: remoteLive >= totalBudget clamps to gusset's 16 MiB floor.
	AdviseMemoryLimit(16<<20, gusset.AllocStats{LiveBytes: 64 << 20})
	if got := debug.SetMemoryLimit(-1); got != 16<<20 {
		t.Fatalf("floor memory limit = %d; want 16 MiB (%d)", got, 16<<20)
	}

	// Free the worker's Rust buffer and verify LiveBytes drops back down.
	if _, err := h.s.Call(bg(t), []byte{faultAllocFree}); err != nil {
		t.Fatalf("faultAllocFree: %v", err)
	}
	afterFree := h.s.AllocStats()
	if afterFree.LiveBytes >= supStats.LiveBytes {
		t.Fatalf("LiveBytes after free = %d; want < %d", afterFree.LiveBytes, supStats.LiveBytes)
	}
}

// TestProtocolVersion2_RejectsVersion1Hello verifies that protocolVersion is 2
// and a binary hello frame carrying version 1 is rejected.
func TestProtocolVersion2_RejectsVersion1Hello(t *testing.T) {
	if protocolVersion != 2 {
		t.Fatalf("protocolVersion = %d; want 2", protocolVersion)
	}
	var buf bytes.Buffer
	if err := writeResponse(&buf, &response{Op: opHello, Version: 1, PoolSize: 2}, maxResponseFrame); err != nil {
		t.Fatal(err)
	}
	var h response
	if err := readResponse(bufio.NewReader(&buf), maxResponseFrame, &h); err != nil {
		t.Fatal(err)
	}
	if h.Op != opHello || h.Version != 1 || h.Version == protocolVersion {
		t.Fatalf("decoded hello = %+v; expected version 1 != protocolVersion %d", h, protocolVersion)
	}
}

// mockTransport verifies that Proc operates purely through the Transport
// interface without depending on POSIX pipes, staging iceoryx2-go.
type mockTransport struct {
	mu      sync.Mutex
	closed  bool
	sent    chan request
	replies chan response
}

func (m *mockTransport) Send(ctx context.Context, req *request) error {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return io.ErrClosedPipe
	}
	cp := *req
	cp.In = append([]byte(nil), req.In...)
	select {
	case m.sent <- cp:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *mockTransport) Recv(resp *response) error {
	r, ok := <-m.replies
	if !ok {
		return io.EOF
	}
	*resp = r
	return nil
}

func (m *mockTransport) UnblockRecv() error { return nil }
func (m *mockTransport) Ping(context.Context, uint64) (ctrlPong, error) {
	return ctrlPong{}, ErrControlUnsupported
}
func (m *mockTransport) HasControl() bool { return false }
func (m *mockTransport) CloseSend() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.sent)
	}
	m.mu.Unlock()
	return nil
}
func (m *mockTransport) CloseControl() error { return nil }
func (m *mockTransport) Close() error        { return m.CloseSend() }

func TestTransportSeam_ProcWorksOverMockTransport(t *testing.T) {
	mt := &mockTransport{
		sent:    make(chan request, 4),
		replies: make(chan response, 4),
	}
	p := &Proc{
		transport:  mt,
		maxInput:   defaultMaxInlineInput,
		sem:        make(chan struct{}, 2),
		tickets:    make(map[uint64]*ticketState),
		readerDone: make(chan struct{}),
		procExited: make(chan struct{}),
		closeDone:  make(chan struct{}),
		ctrlStop:   make(chan struct{}),
		ctrlDone:   make(chan struct{}),
	}
	close(p.ctrlDone)

	// Fake worker echoing requests over mockTransport.
	go func() {
		defer close(p.procExited)
		defer close(mt.replies)
		for req := range mt.sent {
			if req.Op == opSubmit {
				mt.replies <- response{ID: req.ID, Out: req.In}
			}
		}
	}()
	go p.read()

	payload := []byte("hello over Transport seam")
	out, err := p.Call(bg(t), payload)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("Proc.Call over mockTransport = %q, %v; want %q, nil", out, err, payload)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Proc.Close over mockTransport = %v", err)
	}
	if _, err := p.Call(bg(t), payload); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("Call after Close = %v; want ErrClosed", err)
	}
}

func TestBinaryWire_PreservesErrorSentinels(t *testing.T) {
	ffiErr := ffi.NewError(gusset.ErrGeneric.Code, ffi.FFI_KIND_SHUTDOWN_INCOMPLETE, "engine failed during drain", "engine.rs", 42)
	ffiErr.DomainCode = 0xdeadbeef
	wrapped := errors.Join(gusset.ErrShutdown, gusset.ErrInputTooLarge, ffiErr)
	var buf bytes.Buffer
	if err := writeResponse(&buf, &response{ID: 7, Err: encodeError(wrapped)}, maxResponseFrame); err != nil {
		t.Fatalf("writeResponse: %v", err)
	}
	var got response
	if err := readResponse(bufio.NewReader(&buf), maxResponseFrame, &got); err != nil {
		t.Fatalf("readResponse: %v", err)
	}
	decoded := got.Err.decode()
	gotFE, ok := errors.AsType[*gusset.Error](decoded)
	if !ok || gotFE.Code != ffiErr.Code || gotFE.DomainCode != ffiErr.DomainCode || ffi.ErrorKind(gotFE) != ffi.FFI_KIND_SHUTDOWN_INCOMPLETE || gotFE.Msg != ffiErr.Msg || gotFE.File != ffiErr.File || gotFE.Line != ffiErr.Line {
		t.Fatalf("decoded *gusset.Error = %+v (kind=%d); want %+v (kind=%d)", gotFE, ffi.ErrorKind(gotFE), ffiErr, ffi.FFI_KIND_SHUTDOWN_INCOMPLETE)
	}
	if !errors.Is(decoded, gusset.ErrShutdown) || !errors.Is(decoded, gusset.ErrShutdownIncomplete) || !errors.Is(decoded, gusset.ErrInputTooLarge) {
		t.Fatalf("decoded error %v lost sentinels across binary wire", decoded)
	}

	// Verify ctrlPong preserves ABI v3 device memory fields.
	buf.Reset()
	wantPong := ctrlPong{
		Seq:                9,
		LiveBytes:          1024,
		PeakBytes:          2048,
		AllocCount:         3,
		DeviceLiveBytes:    4096,
		UnifiedDeviceBytes: 2048,
		OldestCancelledNS:  500,
	}
	if err := writeControlPong(&buf, wantPong); err != nil {
		t.Fatalf("writeControlPong: %v", err)
	}
	gotPong, err := readControlPong(bufio.NewReader(&buf))
	if err != nil {
		t.Fatalf("readControlPong: %v", err)
	}
	if gotPong != wantPong {
		t.Fatalf("readControlPong = %+v; want %+v", gotPong, wantPong)
	}
}
