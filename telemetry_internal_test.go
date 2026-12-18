package gusset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestTelemetry_FlagOffPerformsZeroSlotWrites(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	s := h.state
	if s.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("FlagTelemetry must be clear when WithCallObserver is unset; got flags=%#x", s.callFlags)
	}
	if s.ring.Owner == nil {
		t.Fatal("expected completion ring to be attached")
	}

	const (
		sentinelQueue   uint64 = 0xDEADBEEFCAFEBABE
		sentinelExec    uint64 = 0x1122334455667788
		sentinelWorker  uint32 = 0xABCD1234
		sentinelOutcome uint32 = 0x5678EF01
	)
	for i := uint64(0); i < s.ring.Capacity; i++ {
		slot := unsafe.Add(s.ring.Slots, uintptr(i)*ffi.RingSlotBytes)
		atomic.StoreUint64((*uint64)(unsafe.Add(slot, ffi.RingSlotOffQueueDelayNS)), sentinelQueue)
		atomic.StoreUint64((*uint64)(unsafe.Add(slot, ffi.RingSlotOffExecNS)), sentinelExec)
		atomic.StoreUint32((*uint32)(unsafe.Add(slot, ffi.RingSlotOffWorkerID)), sentinelWorker)
		atomic.StoreUint32((*uint32)(unsafe.Add(slot, ffi.RingSlotOffOutcomeFlags)), sentinelOutcome)
	}

	// Run enough calls to wrap through every ring slot multiple times.
	ctx := context.Background()
	for i := 0; i < int(s.ring.Capacity)*3; i++ {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil {
			t.Fatalf("Call %d failed: %v", i, err)
		}
		if len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d unexpected output: %v", i, out)
		}
	}

	for i := uint64(0); i < s.ring.Capacity; i++ {
		slot := unsafe.Add(s.ring.Slots, uintptr(i)*ffi.RingSlotBytes)
		gotQueue := atomic.LoadUint64((*uint64)(unsafe.Add(slot, ffi.RingSlotOffQueueDelayNS)))
		gotExec := atomic.LoadUint64((*uint64)(unsafe.Add(slot, ffi.RingSlotOffExecNS)))
		gotWorker := atomic.LoadUint32((*uint32)(unsafe.Add(slot, ffi.RingSlotOffWorkerID)))
		gotOutcome := atomic.LoadUint32((*uint32)(unsafe.Add(slot, ffi.RingSlotOffOutcomeFlags)))
		if gotQueue != sentinelQueue || gotExec != sentinelExec || gotWorker != sentinelWorker || gotOutcome != sentinelOutcome {
			t.Fatalf("slot %d telemetry modified with flag off: got (%#x, %#x, %#x, %#x)",
				i, gotQueue, gotExec, gotWorker, gotOutcome)
		}
	}
}

func TestTelemetry_NilObserverClearsFlag(t *testing.T) {
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) { t.Error("unexpected observer call") }),
		WithCallObserver(nil),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry != 0 {
		t.Fatalf("WithCallObserver(nil) must clear FlagTelemetry; got %#x", h.state.callFlags)
	}
	if _, err := h.Call(context.Background(), []byte{0, 1}); err != nil {
		t.Fatalf("Call: %v", err)
	}
}

func TestTelemetry_ObserverReceivesTimingsOutcomesAndGauges(t *testing.T) {
	var mu sync.Mutex
	observed := make(map[uint64]CallStats)
	obsCh := make(chan CallStats, 32)

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		WithCallObserver(func(st CallStats) {
			mu.Lock()
			observed[st.Ticket] = st
			mu.Unlock()
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	if h.state.callFlags&ffi.FlagTelemetry == 0 {
		t.Fatalf("FlagTelemetry must be set when WithCallObserver is configured")
	}

	waitObs := func() CallStats {
		t.Helper()
		select {
		case st := <-obsCh:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CallStats observation")
			return CallStats{}
		}
	}

	ctx := context.Background()

	// Allocate a live buffer so BufBytes gauge is non-zero during calls.
	buf, err := h.NewBuffer(256)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	// 1. Small inline OK call.
	out, err := h.Call(ctx, []byte{0, 42})
	if err != nil || len(out) != 2 || out[1] != 42 {
		t.Fatalf("inline Call: out=%v err=%v", out, err)
	}
	st := waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on ring completion")
	}
	if st.Err != nil {
		t.Fatalf("expected nil Err, got %v", st.Err)
	}
	if st.OutcomeFlags != (TelemetryOutcomeOK | TelemetryOutcomeInline) {
		t.Fatalf("inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK|TelemetryOutcomeInline)
	}
	if st.WorkerID >= 2 {
		t.Fatalf("unexpected WorkerID %d for pool size 2", st.WorkerID)
	}
	if st.BufBytes < 256 {
		t.Fatalf("BufBytes gauge = %d, want >= 256", st.BufBytes)
	}
	if st.Poisoned {
		t.Fatal("expected Poisoned=false before any panic")
	}

	// 2. Non-inline OK call (> 48 bytes).
	largeIn := make([]byte, 128)
	largeIn[0] = 0 // diagnostic echo
	out, err = h.Call(ctx, largeIn)
	if err != nil || len(out) != 128 {
		t.Fatalf("non-inline Call: len=%d err=%v", len(out), err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on non-inline ring completion")
	}
	if st.OutcomeFlags != TelemetryOutcomeOK {
		t.Fatalf("non-inline outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeOK)
	}

	// 3. Error call (unregistered nonzero opcode).
	_, err = h.Call(ContextWithOpcode(ctx, 99999), []byte{0})
	if err == nil {
		t.Fatal("expected error for unregistered opcode")
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on error completion")
	}
	if st.Err == nil {
		t.Fatal("expected non-nil CallStats.Err on error completion")
	}
	if st.OutcomeFlags != TelemetryOutcomeErr {
		t.Fatalf("error outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomeErr)
	}

	// 4. Uncollected gauge: Submit without Wait, observe Uncollected >= 1, then collect.
	t1, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	st1 := waitObs()
	if st1.Uncollected < 1 {
		t.Fatalf("expected Uncollected >= 1 after unawaited Submit, got %d", st1.Uncollected)
	}
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait 1: %v", err)
	}

	// 4b. Deadline-exceeded call sets TelemetryOutcomeCancelled | TelemetryOutcomeDeadline.
	dlCtx, dlCancel := context.WithTimeout(ctx, 1*time.Nanosecond)
	defer dlCancel()
	time.Sleep(1 * time.Millisecond)
	_, err = h.Call(dlCtx, []byte{0, 1})
	// Note: if ctx expired before Submit took the permit, Call returns immediately
	// without entering Rust; test a cooperative timeout inside Rust using mode 5.
	_ = err
	mode5Ctx, mode5Cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer mode5Cancel()
	// Mode 5 spins/sleeps checking ctx.check().
	_, err = h.Call(mode5Ctx, []byte{5})
	if err == nil {
		t.Fatal("expected deadline error from mode 5")
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on cancelled completion")
	}
	if st.OutcomeFlags&TelemetryOutcomeCancelled == 0 {
		t.Fatalf("expected TelemetryOutcomeCancelled bit in %#x", st.OutcomeFlags)
	}

	// 5. Panic call sets OutcomeFlags = TelemetryOutcomePanic and Poisoned = true.
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	st = waitObs()
	if !st.TelemetryAvailable {
		t.Fatal("expected TelemetryAvailable=true on panic completion")
	}
	if st.OutcomeFlags != TelemetryOutcomePanic {
		t.Fatalf("panic outcome flags = %#x, want %#x", st.OutcomeFlags, TelemetryOutcomePanic)
	}
	if !st.Poisoned {
		t.Fatal("expected Poisoned=true after panic")
	}
	if !errors.Is(st.Err, ErrPanic) {
		t.Fatalf("expected CallStats.Err to match ErrPanic, got %v", st.Err)
	}
}

func TestTelemetry_PipeOnlyMarksTelemetryUnavailableButDeliversGauges(t *testing.T) {
	obsCh := make(chan CallStats, 8)
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithBufferBudget(4096),
		withPipeOnly(),
		WithCallObserver(func(st CallStats) {
			obsCh <- st
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(128)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	out, err := h.Call(context.Background(), []byte{0, 9})
	if err != nil || len(out) != 2 || out[1] != 9 {
		t.Fatalf("Call: out=%v err=%v", out, err)
	}

	select {
	case st := <-obsCh:
		if st.TelemetryAvailable {
			t.Fatal("expected TelemetryAvailable=false on pipe completion")
		}
		if st.QueueDelay != 0 || st.ExecDuration != 0 || st.WorkerID != 0 || st.OutcomeFlags != 0 {
			t.Fatalf("expected zero Rust telemetry fields on pipe completion, got %+v", st)
		}
		if st.BufBytes < 128 {
			t.Fatalf("expected BufBytes >= 128 on pipe completion, got %d", st.BufBytes)
		}
		if st.Err != nil {
			t.Fatalf("expected nil Err, got %v", st.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pipe completion observation")
	}
}

func TestTelemetry_ObserverPanicDoesNotKillDrainPipe(t *testing.T) {
	var calls atomic.Int32
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallStats) {
			if calls.Add(1) == 1 {
				panic("observer boom")
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		out, err := h.Call(ctx, []byte{0, byte(i)})
		if err != nil || len(out) != 2 || out[1] != byte(i) {
			t.Fatalf("Call %d after observer panic failed: out=%v err=%v", i, out, err)
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("observer invoked %d times, want 3", got)
	}
}
