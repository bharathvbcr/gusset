package gusset

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
	"unsafe"
)

// budgetMode16Input builds a 6-byte diagnostic-engine request (mode 16) that returns
// an n-byte Rust-owned Buffer filled with a deterministic pattern seeded by tag.
func budgetMode16Input(n uint32, tag byte) []byte {
	var in [6]byte
	in[0] = 16
	binary.LittleEndian.PutUint32(in[1:5], n)
	in[5] = tag
	return in[:]
}

func TestCallResult_NoExtraFields(t *testing.T) {
	// callResult must stay strictly {data []byte; err error} (40 bytes on 64-bit).
	var want struct {
		data []byte
		err  error
	}
	if got := unsafe.Sizeof(callResult{}); got != unsafe.Sizeof(want) {
		t.Fatalf("sizeof(callResult) = %d, want %d", got, unsafe.Sizeof(want))
	}
}

func TestBufferBudget_UnifiedBackpressureAndRelease(t *testing.T) {
	const budget = 64 << 10 // 64 KiB
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithBufferBudget(budget))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()

	// 1. A job admitted under budget whose result exceeds budget (1 MiB) must
	// never be dropped; it completes and charges bufBytes.
	tk, err := h.Submit(ctx, budgetMode16Input(1<<20, 0x42))
	if err != nil {
		t.Fatalf("initial Submit under budget failed: %v", err)
	}
	buf, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		t.Fatalf("WaitBuffer(1 MiB) failed: %v", err)
	}
	if len(buf.Bytes()) != 1<<20 {
		t.Fatalf("got %d bytes, want 1 MiB", len(buf.Bytes()))
	}

	// NewBuffer remains non-blocking and returns ErrBufferBudget immediately.
	if _, err := h.NewBuffer(16); !errors.Is(err, ErrBufferBudget) {
		_ = buf.Free()
		t.Fatalf("NewBuffer over budget = %v, want ErrBufferBudget", err)
	}

	// 2. Subsequent Submit blocks while bufBytes >= bufBudget and returns an
	// error matching both ErrBufferBudget and ctx.Err() when ctx expires.
	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := h.Submit(shortCtx, []byte{0, 1, 2, 3}); !errors.Is(err, ErrBufferBudget) || !errors.Is(err, context.DeadlineExceeded) {
		_ = buf.Free()
		t.Fatalf("Submit at full budget = %v, want ErrBufferBudget + DeadlineExceeded", err)
	}

	// 3. A blocked Submit unblocks as soon as buf.Free() releases the charge.
	unblocked := make(chan error, 1)
	go func() {
		subCtx, subCancel := context.WithTimeout(ctx, 5*time.Second)
		defer subCancel()
		out, err := h.Call(subCtx, []byte{0, 9, 8, 7})
		if err != nil {
			unblocked <- err
			return
		}
		if !bytes.Equal(out, []byte{0, 9, 8, 7}) {
			unblocked <- errors.New("unexpected echo result")
			return
		}
		unblocked <- nil
	}()

	time.Sleep(25 * time.Millisecond)
	select {
	case err := <-unblocked:
		_ = buf.Free()
		t.Fatalf("Submit should still be blocked before Free(), got %v", err)
	default:
	}

	if err := buf.Free(); err != nil {
		t.Fatalf("buf.Free() failed: %v", err)
	}
	select {
	case err := <-unblocked:
		if err != nil {
			t.Fatalf("unblocked Call failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked Submit did not unblock after buf.Free()")
	}

	// Double-Free must be idempotent and leave bufBytes at 0.
	_ = buf.Free()
	if got := h.state.bufBytes.Load(); got != 0 {
		t.Fatalf("bufBytes after release = %d, want 0", got)
	}

	// 4. Discard on an uncollected take buffer also releases bufBytes.
	tk2, err := h.Submit(ctx, budgetMode16Input(128<<10, 0x11))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "uncollected take buffer to charge bufBytes", func() bool {
		return h.state.bufBytes.Load() >= 128<<10
	})
	if err := h.Discard(tk2); err != nil {
		t.Fatalf("Discard failed: %v", err)
	}
	if got := h.state.bufBytes.Load(); got != 0 {
		t.Fatalf("bufBytes after Discard = %d, want 0", got)
	}
}

func TestBufferBudget_CloseUnblocksParkedSubmit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithBufferBudget(4096))
	if err != nil {
		t.Fatal(err)
	}
	full, err := h.NewBuffer(4096)
	if err != nil {
		_ = h.Close()
		t.Fatal(err)
	}

	resCh := make(chan error, 1)
	go func() {
		_, err := h.Submit(context.Background(), []byte{0, 1})
		resCh <- err
	}()

	time.Sleep(20 * time.Millisecond)
	_ = full.Free()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-resCh:
		// Either ErrClosed (if Close won) or nil (if Free won just before Close).
		if err != nil && !errors.Is(err, ErrClosed) {
			t.Fatalf("parked Submit returned %v, want nil or ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parked Submit did not return after Close")
	}
}

func TestBufferBudget_DisabledAllowsUnlimited(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithBufferBudget(0))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	b, err := h.NewBuffer(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Free()

	out, err := h.Call(context.Background(), []byte{0, 1, 2})
	if err != nil || !bytes.Equal(out, []byte{0, 1, 2}) {
		t.Fatalf("Call with disabled budget failed: %x, %v", out, err)
	}
}

func TestWaitInto_AndCallInto_ReuseAndGrow(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := context.Background()

	// Nil handle and nil ctx validation.
	var nilH *Handle
	if _, err := nilH.WaitInto(ctx, 1, nil); !errors.Is(err, ErrNilHandle) {
		t.Fatalf("nil WaitInto = %v, want ErrNilHandle", err)
	}
	if _, err := nilH.CallInto(ctx, []byte{0}, nil); !errors.Is(err, ErrNilHandle) {
		t.Fatalf("nil CallInto = %v, want ErrNilHandle", err)
	}
	//lint:ignore SA1012 a nil context is the input under test
	if _, err := h.WaitInto(nil, 1, nil); !errors.Is(err, ErrNilContext) {
		t.Fatalf("nil ctx WaitInto = %v, want ErrNilContext", err)
	}
	//lint:ignore SA1012 a nil context is the input under test
	if _, err := h.CallInto(nil, []byte{0}, nil); !errors.Is(err, ErrNilContext) {
		t.Fatalf("nil ctx CallInto = %v, want ErrNilContext", err)
	}

	// Empty result.
	dst := make([]byte, 0, 128)
	got, err := h.CallInto(ctx, nil, dst)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty CallInto = %d, %v", len(got), err)
	}

	// Sizes straddling inline ceiling (48, 240, 241), take_into ceiling (4096),
	// and Rust-owned take buffers (8192, 65536).
	sizes := []int{1, 48, 240, 241, 4096}
	bigDst := make([]byte, 0, 64<<10)
	basePtr := unsafe.SliceData(bigDst[:1])
	for _, n := range sizes {
		in := make([]byte, n)
		for i := 1; i < n; i++ {
			in[i] = byte(i)
		}
		got, err := h.CallInto(ctx, in, bigDst)
		if err != nil {
			t.Fatalf("CallInto(%dB): %v", n, err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("CallInto(%dB): payload mismatch", n)
		}
		if unsafe.SliceData(got) != basePtr {
			t.Fatalf("CallInto(%dB): did not reuse dst backing array", n)
		}
	}

	// Rust-backed result > 4096 bytes: reuse when cap(dst) >= n, grow when too small.
	for _, n := range []uint32{8192, 65536} {
		in := budgetMode16Input(n, 0x77)
		got, err := h.CallInto(ctx, in, bigDst)
		if err != nil {
			t.Fatalf("CallInto(mode16 %dB): %v", n, err)
		}
		if uint32(len(got)) != n {
			t.Fatalf("CallInto(mode16 %dB): len = %d", n, len(got))
		}
		if unsafe.SliceData(got) != basePtr {
			t.Fatalf("CallInto(mode16 %dB): did not reuse dst backing array", n)
		}

		// Too-small dst must grow and return the exact same bytes.
		smallDst := make([]byte, 0, 16)
		grown, err := h.CallInto(ctx, in, smallDst)
		if err != nil {
			t.Fatalf("CallInto grow(mode16 %dB): %v", n, err)
		}
		if !bytes.Equal(grown, got) {
			t.Fatalf("CallInto grow(mode16 %dB): payload mismatch", n)
		}
	}
}

func TestCallInto_ZeroGCCyclesUnderMemoryLimit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	prev := AdviseMemoryLimit(32 << 20)
	defer debug.SetMemoryLimit(prev)

	ctx := context.Background()
	in := budgetMode16Input(64<<10, 0x33)
	dst := make([]byte, 0, 64<<10)

	// Warm up once so any one-time runtime/channel setup is already done.
	got, err := h.CallInto(ctx, in, dst)
	if err != nil || len(got) != 64<<10 {
		t.Fatalf("warmup CallInto failed: %d, %v", len(got), err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := 0; i < 2000; i++ {
		got, err := h.CallInto(ctx, in, dst)
		if err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
		if len(got) != 64<<10 {
			t.Fatalf("iter %d: len = %d, want 65536", i, len(got))
		}
	}

	runtime.ReadMemStats(&after)
	if after.NumGC != before.NumGC {
		t.Fatalf("2000 x 64 KiB CallInto triggered %d GC cycles, want 0", after.NumGC-before.NumGC)
	}
}

func TestWithMemoryLimit_ValidationAndAutoRefresh(t *testing.T) {
	// Negative limit is rejected.
	if _, err := Open(WithDiagnosticEngine(), WithMemoryLimit(-1)); !errors.Is(err, ErrBadArg) {
		t.Fatalf("WithMemoryLimit(-1) = %v, want ErrBadArg", err)
	}

	// Zero disables automatic refresh without touching SetMemoryLimit.
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	h0, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithMemoryLimit(0))
	if err != nil {
		t.Fatal(err)
	}
	if cur := debug.SetMemoryLimit(-1); cur != orig {
		_ = h0.Close()
		t.Fatalf("WithMemoryLimit(0) changed GOMEMLIMIT from %d to %d", orig, cur)
	}
	_ = h0.Close()

	// Positive limit sets GOMEMLIMIT on Open and refreshes when live Rust bytes
	// cross the 1 MiB threshold up and back down.
	const total = 64 << 20
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithMemoryLimit(total))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	limitBefore := debug.SetMemoryLimit(-1)
	if limitBefore <= 0 || limitBefore > total {
		t.Fatalf("GOMEMLIMIT after Open(WithMemoryLimit(64MiB)) = %d", limitBefore)
	}

	b, err := h.NewBuffer(2 << 20)
	if err != nil {
		t.Fatal(err)
	}
	limitDuring := debug.SetMemoryLimit(-1)
	if limitDuring >= limitBefore {
		_ = b.Free()
		t.Fatalf("GOMEMLIMIT did not decrease after 2 MiB Rust allocation: before=%d during=%d", limitBefore, limitDuring)
	}

	if err := b.Free(); err != nil {
		t.Fatal(err)
	}
	limitAfter := debug.SetMemoryLimit(-1)
	if limitAfter <= limitDuring {
		t.Fatalf("GOMEMLIMIT did not increase after 2 MiB Rust free: during=%d after=%d", limitDuring, limitAfter)
	}
}
