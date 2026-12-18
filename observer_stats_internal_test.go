package gusset

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestWithCallObserver_NilAndNonNil(t *testing.T) {
	// Nil observer: accepted cleanly, calls succeed with zero observer overhead.
	hNil, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(nil))
	if err != nil {
		t.Fatalf("Open with nil observer failed: %v", err)
	}
	defer hNil.Close()
	if hNil.state.observer != nil {
		t.Fatal("expected nil observer on handleState")
	}
	if hNil.state.callTimings != nil || hNil.state.earlyTelemetry != nil {
		t.Fatal("expected nil timing maps when observer is nil")
	}
	out, err := hNil.Call(context.Background(), []byte{0, 1, 2})
	if err != nil || !bytes.Equal(out, []byte{0, 1, 2}) {
		t.Fatalf("Call with nil observer got (%v, %v)", out, err)
	}

	// Non-nil observer: receives CallStats for each completed call.
	ch := make(chan CallStats, 4)
	hObs, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(func(cs CallStats) {
		ch <- cs
	}))
	if err != nil {
		t.Fatalf("Open with non-nil observer failed: %v", err)
	}
	defer hObs.Close()

	out, err = hObs.Call(context.Background(), []byte{0, 9, 8})
	if err != nil || !bytes.Equal(out, []byte{0, 9, 8}) {
		t.Fatalf("Call with observer got (%v, %v)", out, err)
	}

	select {
	case cs := <-ch:
		if cs.Ticket == 0 {
			t.Error("expected non-zero Ticket")
		}
		if cs.OutcomeFlags&OutcomeOK == 0 {
			t.Errorf("expected OutcomeOK in flags, got %#x", cs.OutcomeFlags)
		}
		if cs.OutcomeFlags&OutcomeInline == 0 {
			t.Errorf("expected OutcomeInline for small echo, got %#x", cs.OutcomeFlags)
		}
		if cs.OutcomeFlags&OutcomeTelemetryUnavailable != 0 {
			t.Errorf("expected ring telemetry to be available, got flags %#x", cs.OutcomeFlags)
		}
		if cs.WorkerID >= 2 {
			t.Errorf("expected WorkerID < poolSize(2), got %d", cs.WorkerID)
		}
		if cs.Err != nil {
			t.Errorf("expected nil Err, got %v", cs.Err)
		}
		if cs.Total <= 0 {
			t.Errorf("expected Total > 0, got %v", cs.Total)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CallObserver")
	}
}

func TestWithCallObserver_TimedJobAndOutcomes(t *testing.T) {
	ch := make(chan CallStats, 16)
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(func(cs CallStats) {
		ch <- cs
	}))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	recv := func(name string) CallStats {
		t.Helper()
		select {
		case cs := <-ch:
			return cs
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for observer on %s", name)
			return CallStats{}
		}
	}

	// 1. Timed job (diagnostic mode 5: 5 iterations * 10ms = ~50ms).
	ctx := context.Background()
	if _, err := h.Call(ctx, []byte{5, 5}); err != nil {
		t.Fatalf("timed job failed: %v", err)
	}
	cs := recv("timed-ok")
	if cs.OutcomeFlags&OutcomeOK == 0 {
		t.Errorf("timed job: want OutcomeOK, got %#x", cs.OutcomeFlags)
	}
	if cs.Exec < 35*time.Millisecond {
		t.Errorf("timed job: expected Exec >= 35ms, got %v", cs.Exec)
	}
	if cs.WorkerID >= 2 {
		t.Errorf("timed job: invalid WorkerID %d", cs.WorkerID)
	}

	// 2. Non-inline success (> 48 bytes).
	bigIn := make([]byte, 128)
	bigIn[0] = 0
	if _, err := h.Call(ctx, bigIn); err != nil {
		t.Fatalf("non-inline job failed: %v", err)
	}
	cs = recv("non-inline-ok")
	if cs.OutcomeFlags&OutcomeOK == 0 {
		t.Errorf("non-inline job: want OutcomeOK, got %#x", cs.OutcomeFlags)
	}
	if cs.OutcomeFlags&OutcomeInline != 0 {
		t.Errorf("non-inline job: expected OutcomeInline clear, got %#x", cs.OutcomeFlags)
	}

	// 3. Error outcome (unregistered nonzero opcode).
	const badOpcode = uint32(9999)
	_, err = h.Call(ContextWithOpcode(ctx, badOpcode), []byte{0})
	if err == nil {
		t.Fatal("expected error for unregistered opcode")
	}
	cs = recv("err")
	if cs.OutcomeFlags&OutcomeErr == 0 {
		t.Errorf("error job: want OutcomeErr, got %#x", cs.OutcomeFlags)
	}
	if cs.Opcode != badOpcode {
		t.Errorf("error job: want Opcode %d, got %d", badOpcode, cs.Opcode)
	}
	if cs.Err == nil {
		t.Error("error job: expected non-nil cs.Err")
	}

	// 4. Cancellation outcome (diagnostic mode 5 with short deadline).
	cancelCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	_, err = h.Call(cancelCtx, []byte{5, 200})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	cs = recv("cancelled")
	if cs.OutcomeFlags&OutcomeCancelled == 0 {
		t.Errorf("cancelled job: want OutcomeCancelled, got %#x", cs.OutcomeFlags)
	}

	// 5. Panic outcome (diagnostic mode 1; poisons handle).
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	cs = recv("panic")
	if cs.OutcomeFlags&OutcomePanic == 0 {
		t.Errorf("panic job: want OutcomePanic, got %#x", cs.OutcomeFlags)
	}
	if !errors.Is(cs.Err, ErrPanic) {
		t.Errorf("panic job: expected cs.Err to match ErrPanic, got %v", cs.Err)
	}
}

func TestWithCallObserver_PoolSaturationQueueAndSemWait(t *testing.T) {
	// Part A: Go-side semaphore saturation with pool size 1.
	ch := make(chan CallStats, 8)
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithCallObserver(func(cs CallStats) {
		ch <- cs
	}))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	// First call holds the single worker for ~40ms.
	go func() {
		defer wg.Done()
		_, _ = h.Call(context.Background(), []byte{5, 4})
	}()
	// Wait until the first call is in-flight.
	eventually(t, "first call in-flight", func() bool {
		return h.Stats().InFlight == 1
	})
	// Second call blocks on the Go semaphore until the first finishes.
	go func() {
		defer wg.Done()
		_, _ = h.Call(context.Background(), []byte{0})
	}()
	wg.Wait()

	var stats []CallStats
	for i := 0; i < 2; i++ {
		select {
		case cs := <-ch:
			stats = append(stats, cs)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for saturated CallStats")
		}
	}
	var maxSemWait time.Duration
	for _, cs := range stats {
		if cs.SemWait > maxSemWait {
			maxSemWait = cs.SemWait
		}
		if cs.QueueDelay <= 0 {
			t.Errorf("expected QueueDelay > 0, got %v (ticket %d)", cs.QueueDelay, cs.Ticket)
		}
	}
	if maxSemWait < 15*time.Millisecond {
		t.Errorf("expected second call SemWait >= 15ms under pool saturation, got %v", maxSemWait)
	}

	// Part B: Direct Rust worker-queue saturation via rawRingHandle (pool size 1).
	// Submitting two jobs directly queues the second in Rust while the first runs
	// for ~40ms, proving queue_delay_ns in the ring slot reflects real worker queue wait.
	rawH, ring, r := rawRingHandle(t)
	tk1, err := ffi.Submit(rawH, inlineEcho, []byte{5, 4}, 0)
	if err != nil {
		t.Fatalf("submit 1 failed: %v", err)
	}
	tk2, err := ffi.Submit(rawH, inlineEcho, []byte{0}, 0)
	if err != nil {
		t.Fatalf("submit 2 failed: %v", err)
	}

	tr := newTicketReader(r)
	tr.attachRing(ring)
	tr.readTelemetry = true

	var qDelay2 time.Duration
	for i := 0; i < 2; i++ {
		tk, _, _, err := tr.next()
		if err != nil {
			t.Fatalf("tr.next %d failed: %v", i, err)
		}
		if tk == tk2 {
			qDelay2 = time.Duration(tr.lastTelemetry.queueDelayNS)
		} else if tk != tk1 {
			t.Fatalf("unexpected ticket %d", tk)
		}
	}
	if qDelay2 < 20*time.Millisecond {
		t.Errorf("expected queued job queue_delay_ns >= 20ms under Rust pool saturation, got %v", qDelay2)
	}
}

func TestWithCallObserver_PipeOverflowMarksTelemetryUnavailable(t *testing.T) {
	// 1. Real ring overflow: 2-slot ring (pool size 1) with 3 unread completions.
	rawH, ring, r := rawRingHandle(t)
	overflow := (*uint64)(unsafe.Add(ring.Shared, ffi.RingOffOverflow))
	slotSeq := func(i uintptr) uint64 {
		return atomic.LoadUint64((*uint64)(unsafe.Add(ring.Slots, i*ffi.RingSlotBytes)))
	}
	var want []uint64
	for i := 0; i < 3; i++ {
		tk, err := ffi.Submit(rawH, inlineEcho, []byte{0, byte(i)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, tk)
		switch i {
		case 0, 1:
			eventually(t, "ring publish", func() bool { return slotSeq(uintptr(i)) == uint64(i)+1 })
		case 2:
			eventually(t, "pipe overflow", func() bool { return atomic.LoadUint64(overflow) == 1 })
		}
	}

	tr := newTicketReader(r)
	tr.attachRing(ring)
	tr.readTelemetry = true

	for i, tk := range want {
		got, data, inline, err := tr.next()
		if err != nil {
			t.Fatalf("completion %d: %v", i, err)
		}
		if got != tk || !inline || !bytes.Equal(data, []byte{0, byte(i)}) {
			t.Fatalf("completion %d: got (%d, %v, %v), want (%d, [0 %d], true)", i, got, data, inline, tk, i)
		}
		if i < 2 {
			if tr.lastTelemetry.outcomeFlags&ffi.OutcomeTelemetryUnavailable != 0 {
				t.Errorf("ring slot %d unexpectedly marked telemetry unavailable", i)
			}
			if tr.lastTelemetry.outcomeFlags&ffi.OutcomeOK == 0 {
				t.Errorf("ring slot %d missing OutcomeOK: %#x", i, tr.lastTelemetry.outcomeFlags)
			}
		} else {
			if tr.lastTelemetry.outcomeFlags&ffi.OutcomeTelemetryUnavailable == 0 {
				t.Errorf("overflow completion missing OutcomeTelemetryUnavailable: %#x", tr.lastTelemetry.outcomeFlags)
			}
		}
	}

	// 2. Pipe-only handle with CallObserver receives Go-side timings and unavailable flag.
	ch := make(chan CallStats, 4)
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), withPipeOnly(), WithCallObserver(func(cs CallStats) {
		ch <- cs
	}))
	if err != nil {
		t.Fatalf("Open pipeOnly failed: %v", err)
	}
	defer h.Close()

	out, err := h.Call(context.Background(), []byte{0, 42})
	if err != nil || !bytes.Equal(out, []byte{0, 42}) {
		t.Fatalf("pipeOnly Call got (%v, %v)", out, err)
	}
	select {
	case cs := <-ch:
		if cs.OutcomeFlags&OutcomeTelemetryUnavailable == 0 {
			t.Errorf("pipeOnly: expected OutcomeTelemetryUnavailable, got %#x", cs.OutcomeFlags)
		}
		if cs.OutcomeFlags&OutcomeOK == 0 {
			t.Errorf("pipeOnly: expected OutcomeOK, got %#x", cs.OutcomeFlags)
		}
		if cs.Total <= 0 {
			t.Errorf("pipeOnly: expected Go-side Total > 0, got %v", cs.Total)
		}
		if cs.QueueDelay != 0 || cs.Exec != 0 || cs.Handoff != 0 {
			t.Errorf("pipeOnly: expected zero Rust timings, got queue=%v exec=%v handoff=%v", cs.QueueDelay, cs.Exec, cs.Handoff)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pipeOnly CallObserver")
	}
}

func TestWithCallObserver_PanicRecoveredAndStatsSafe(t *testing.T) {
	var called atomic.Int32
	var hRef atomic.Pointer[Handle]
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(func(cs CallStats) {
		if h := hRef.Load(); h != nil {
			_ = h.Stats() // must not deadlock
		}
		if called.Add(1) == 1 {
			panic("observer boom")
		}
	}))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()
	hRef.Store(h)

	if _, err := h.Call(context.Background(), []byte{0, 1}); err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	if _, err := h.Call(context.Background(), []byte{0, 2}); err != nil {
		t.Fatalf("second call after observer panic failed: %v", err)
	}
	eventually(t, "both observer calls", func() bool {
		return called.Load() == 2
	})
}

func TestHandleStats_LiveGaugesAndCounters(t *testing.T) {
	// Nil handle is safe.
	var nilH *Handle
	if got := nilH.Stats(); got != (HandleStats{}) {
		t.Fatalf("nil Handle.Stats() = %+v, want zero", got)
	}

	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	st := h.Stats()
	if st.PoolSize != 2 || st.InFlight != 0 || st.Uncollected != 0 || st.Abandoned != 0 ||
		st.BufBytes != 0 || st.Poisoned || st.Closed || st.Completed != 0 {
		t.Fatalf("initial Stats() unexpected: %+v", st)
	}

	// BufBytes gauge.
	buf, err := h.NewBuffer(4096)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	if got := h.Stats().BufBytes; got != 4096 {
		t.Fatalf("BufBytes after NewBuffer(4096) = %d, want 4096", got)
	}
	if err := buf.Free(); err != nil {
		t.Fatalf("Buffer.Free failed: %v", err)
	}
	if got := h.Stats().BufBytes; got != 0 {
		t.Fatalf("BufBytes after Free = %d, want 0", got)
	}

	// Uncollected gauge: Submit without Wait.
	ctx := context.Background()
	tk, err := h.Submit(ctx, []byte{0, 7})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	eventually(t, "uncollected == 1", func() bool {
		return h.Stats().Uncollected == 1
	})
	st = h.Stats()
	if st.InFlight != 0 || st.Completed != 1 || st.CompletedOK != 1 {
		t.Fatalf("Stats after uncollected Submit = %+v", st)
	}
	if _, err := h.Wait(ctx, tk); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if got := h.Stats().Uncollected; got != 0 {
		t.Fatalf("Uncollected after Wait = %d, want 0", got)
	}

	// InFlight + Abandoned gauges: Submit a slow job, Discard while running to observe live Abandoned == 1.
	tkDiscard, err := h.Submit(ctx, []byte{5, 10}) // 100ms
	if err != nil {
		t.Fatalf("Submit slow for discard failed: %v", err)
	}
	if got := h.Stats().InFlight; got != 1 {
		t.Fatalf("InFlight while slow job running = %d, want 1", got)
	}
	if err := h.Discard(tkDiscard); err != nil {
		t.Fatalf("Discard failed: %v", err)
	}
	if got := h.Stats().Abandoned; got != 1 {
		t.Fatalf("Abandoned immediately after Discard of running job = %d, want 1", got)
	}
	eventually(t, "discarded job finishes", func() bool {
		s := h.Stats()
		return s.InFlight == 0 && s.Abandoned == 0 && s.Completed == 2
	})

	// Abandoned via Wait deadline + CompletedCancelled counter.
	tkSlow, err := h.Submit(ctx, []byte{5, 20}) // 200ms
	if err != nil {
		t.Fatalf("Submit slow failed: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer cancel()
	_, err = h.Wait(shortCtx, tkSlow)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	eventually(t, "abandoned job finishes", func() bool {
		s := h.Stats()
		return s.InFlight == 0 && s.Abandoned == 0 && s.Completed >= 3
	})
	if st := h.Stats(); st.CompletedCancelled != 1 {
		t.Fatalf("expected CompletedCancelled == 1, got %+v", st)
	}

	// Error counter.
	_, _ = h.Call(ContextWithOpcode(ctx, 9999), []byte{0})
	if st := h.Stats(); st.CompletedErr != 1 {
		t.Fatalf("expected CompletedErr == 1, got %+v", st)
	}

	// Poisoned gauge + Panic counter.
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	st = h.Stats()
	if !st.Poisoned || st.CompletedPanic != 1 || st.Completed != 5 {
		t.Fatalf("Stats after panic = %+v", st)
	}

	// Closed gauge.
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	st = h.Stats()
	if !st.Closed || st.InFlight != 0 || st.Uncollected != 0 || st.Abandoned != 0 || st.Completed != 5 {
		t.Fatalf("Stats after Close = %+v", st)
	}
}
