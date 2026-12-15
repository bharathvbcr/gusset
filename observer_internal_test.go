package gusset

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

type recordingObserver struct {
	mu     sync.Mutex
	events []CallEvent
	onCall func(CallEvent)
}

func (o *recordingObserver) OnCall(ev CallEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	fn := o.onCall
	o.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

func (o *recordingObserver) snapshot() []CallEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]CallEvent, len(o.events))
	copy(out, o.events)
	return out
}

func TestObserver_RingTimingsPopulatedOnDelayedWorkerJob(t *testing.T) {
	obs := &recordingObserver{}
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithObserver(obs),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if !h.Stats().RingAttached {
		t.Fatal("expected completion ring to be attached")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := h.Call(ctx, []byte{5, 3}) // ~30ms sleep on Rust worker
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if len(out) != 2 || out[0] != 5 {
		t.Fatalf("unexpected diagnostic output: %v", out)
	}

	events := obs.snapshot()
	if len(events) != 1 {
		t.Fatalf("got %d observer events, want 1", len(events))
	}
	ev := events[0]
	if ev.Ticket == 0 {
		t.Errorf("expected nonzero ticket")
	}
	if ev.Opcode != 0 {
		t.Errorf("got opcode %d, want 0", ev.Opcode)
	}
	if ev.Err != nil {
		t.Errorf("unexpected error: %v", ev.Err)
	}
	if ev.RustQueueDelay <= 0 {
		t.Errorf("expected RustQueueDelay > 0 on ring handle, got %v", ev.RustQueueDelay)
	}
	if ev.RustExecDuration < 20*time.Millisecond {
		t.Errorf("expected RustExecDuration >= 20ms for 30ms sleep job, got %v", ev.RustExecDuration)
	}

	h.state.mu.Lock()
	rem := len(h.state.timings)
	h.state.mu.Unlock()
	if rem != 0 {
		t.Errorf("expected 0 remaining timing entries, got %d", rem)
	}
}

func TestObserver_PipeOnlyReportsZeroRustTimings(t *testing.T) {
	obs := &recordingObserver{}
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithObserver(obs),
		withPipeOnly(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if h.Stats().RingAttached {
		t.Fatal("expected pipe-only handle to have RingAttached == false")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Call(ctx, []byte{5, 2}); err != nil {
		t.Fatalf("Call failed: %v", err)
	}

	events := obs.snapshot()
	if len(events) != 1 {
		t.Fatalf("got %d observer events, want 1", len(events))
	}
	ev := events[0]
	if ev.Err != nil {
		t.Errorf("unexpected error: %v", ev.Err)
	}
	if ev.RustQueueDelay != 0 || ev.RustExecDuration != 0 {
		t.Errorf("pipe-only handle must report zero Rust timings, got queue=%v exec=%v",
			ev.RustQueueDelay, ev.RustExecDuration)
	}

	h.state.mu.Lock()
	rem := len(h.state.timings)
	h.state.mu.Unlock()
	if rem != 0 {
		t.Errorf("expected 0 remaining timing entries, got %d", rem)
	}
}

func TestObserver_GoWaitTimingsAndPreRustRejections(t *testing.T) {
	obs := &recordingObserver{}
	h, err := Open(
		WithPoolSize(1),
		WithMaxUncollected(1),
		WithDiagnosticEngine(),
		WithObserver(obs),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pool saturation -> SemWait > 0.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t1, err := h.Submit(ctx, []byte{5, 4}) // ~40ms
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		if _, err := h.Call(ctx, []byte("echo")); err != nil {
			t.Errorf("Call 2 failed: %v", err)
		}
	}()
	_, err1 := h.Wait(ctx, t1)
	wg.Wait()
	if err1 != nil {
		t.Fatalf("Wait 1 failed: %v", err1)
	}

	events := obs.snapshot()
	if len(events) != 2 {
		t.Fatalf("got %d events after saturation test, want 2", len(events))
	}
	var sawSemWait bool
	for _, ev := range events {
		if ev.SemWait >= 15*time.Millisecond {
			sawSemWait = true
		}
	}
	if !sawSemWait {
		t.Errorf("expected second call to observe SemWait >= 15ms; events=%+v", events)
	}

	// 2. Pre-Rust rejection: canceled context with custom opcode.
	canceledCtx, cancelNow := context.WithCancel(ContextWithOpcode(context.Background(), 7))
	cancelNow()
	if _, err := h.Call(canceledCtx, []byte("echo")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 3. Pre-Rust rejection: closed handle with custom opcode.
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := h.Call(ContextWithOpcode(ctx, 7), []byte("echo")); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}

	events = obs.snapshot()
	if len(events) != 4 {
		t.Fatalf("got %d events total, want 4", len(events))
	}
	for _, ev := range events[2:] {
		if ev.Ticket != 0 {
			t.Errorf("pre-Rust rejection should have Ticket == 0, got %d", ev.Ticket)
		}
		if ev.Opcode != 7 {
			t.Errorf("pre-Rust rejection should preserve Opcode 7, got %d", ev.Opcode)
		}
		if ev.Err == nil {
			t.Errorf("pre-Rust rejection should report non-nil Err")
		}
		if ev.RustQueueDelay != 0 || ev.RustExecDuration != 0 {
			t.Errorf("pre-Rust rejection should have zero Rust timings, got %+v", ev)
		}
	}
}

func TestObserver_UncollectedWaitTiming(t *testing.T) {
	obs := &recordingObserver{}
	h, err := Open(
		WithPoolSize(2),
		WithMaxUncollected(1),
		WithDiagnosticEngine(),
		WithObserver(obs),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Submit a fast job and let it finish into the uncollected queue.
	t1, err := h.Submit(ctx, []byte("fast"))
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	eventually(t, "uncollected == 1", func() bool {
		return h.Stats().Uncollected == 1
	})

	// Release the uncollected slot after 30ms while a second call blocks on it.
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = h.Wait(ctx, t1)
	}()

	if _, err := h.Call(ctx, []byte("second")); err != nil {
		t.Fatalf("Call 2 failed: %v", err)
	}

	events := obs.snapshot()
	var sawUncollectedWait bool
	for _, ev := range events {
		if ev.UncollectedWait >= 15*time.Millisecond {
			sawUncollectedWait = true
		}
	}
	if !sawUncollectedWait {
		t.Errorf("expected UncollectedWait >= 15ms; events=%+v", events)
	}
}

func TestObserver_TimingsMapCleanupOnDiscardAbandonAndClose(t *testing.T) {
	obs := &recordingObserver{}
	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithObserver(obs),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Case 1: Discard after completion (already in uncollected).
	t1, err := h.Submit(ctx, []byte("done"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "t1 uncollected", func() bool {
		return h.Stats().Uncollected == 1
	})
	if err := h.Discard(t1); err != nil {
		t.Fatalf("Discard(t1) failed: %v", err)
	}

	// Case 2: Discard while still running on Rust worker.
	t2, err := h.Submit(ctx, []byte{5, 3}) // ~30ms
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Discard(t2); err != nil {
		t.Fatalf("Discard(t2) failed: %v", err)
	}
	eventually(t, "t2 drained", func() bool {
		return h.Stats().InFlight == 0
	})

	// Case 3: Abandon via Wait timeout.
	t3, err := h.Submit(ctx, []byte{5, 4}) // ~40ms
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer shortCancel()
	if _, err := h.Wait(shortCtx, t3); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	eventually(t, "t3 drained after abandon", func() bool {
		return h.Stats().InFlight == 0 && h.Stats().Abandoned == 0
	})

	h.state.mu.Lock()
	rem := len(h.state.timings)
	h.state.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected 0 timing entries after discard+abandon, got %d", rem)
	}

	// Case 4: Close with an uncollected ticket still sitting in the map.
	if _, err := h.Submit(ctx, []byte("leftover")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "leftover uncollected", func() bool {
		return h.Stats().Uncollected == 1
	})
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	h.state.mu.Lock()
	remAfterClose := len(h.state.timings)
	h.state.mu.Unlock()
	if remAfterClose != 0 {
		t.Fatalf("expected 0 timing entries after Close, got %d", remAfterClose)
	}
}

func TestObserver_NilObserverLeavesTimingsNil(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if h.state.timings != nil {
		t.Fatal("expected h.state.timings to be nil when no Observer is configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Call(ctx, []byte("noop")); err != nil {
		t.Fatal(err)
	}
	if h.state.timings != nil {
		t.Fatal("expected h.state.timings to remain nil after Call")
	}
}

func TestObserver_OnCallCanCallHandleStatsWithoutDeadlock(t *testing.T) {
	var h *Handle
	var gotStats HandleStats
	obs := &recordingObserver{
		onCall: func(_ CallEvent) {
			gotStats = h.Stats()
		},
	}
	var err error
	h, err = Open(WithPoolSize(2), WithDiagnosticEngine(), WithObserver(obs))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Call(ctx, []byte("ping")); err != nil {
		t.Fatal(err)
	}

	if gotStats.PoolSize != 2 || !gotStats.RingAttached {
		t.Errorf("unexpected HandleStats from OnCall: %+v", gotStats)
	}
}

func TestHandleStats_SnapshotLifecycle(t *testing.T) {
	h, err := Open(
		WithPoolSize(2),
		WithMaxUncollected(3),
		WithBufferBudget(4096),
		WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatal(err)
	}

	st := h.Stats()
	if st.PoolSize != 2 || st.MaxUncollected != 3 || st.BufferBudget != 4096 ||
		st.InFlight != 0 || st.Uncollected != 0 || st.Abandoned != 0 ||
		st.BufferBytes != 0 || !st.RingAttached || st.Poisoned || st.Closed {
		t.Fatalf("unexpected initial HandleStats: %+v", st)
	}

	buf, err := h.NewBuffer(1024)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Stats().BufferBytes; got != 1024 {
		t.Fatalf("BufferBytes = %d, want 1024", got)
	}
	if err := buf.Free(); err != nil {
		t.Fatal(err)
	}
	if got := h.Stats().BufferBytes; got != 0 {
		t.Fatalf("BufferBytes after Free = %d, want 0", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticket, err := h.Submit(ctx, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "uncollected == 1", func() bool {
		st := h.Stats()
		return st.Uncollected == 1 && st.InFlight == 0
	})
	if _, err := h.Wait(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	st = h.Stats()
	if st.InFlight != 0 || st.Uncollected != 0 {
		t.Fatalf("expected clean counters after Wait, got %+v", st)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	st = h.Stats()
	if !st.Closed {
		t.Fatalf("expected Closed == true after Close, got %+v", st)
	}
}

func TestAllocStats_LogDroppedTotal(t *testing.T) {
	// Verify Stats().LogDroppedTotal is wired cleanly to Rust's
	// gusset_get_alloc_stats().dropped_logs (ABI v3). The Rust unit test
	// dropped_lines_are_reported_by_a_note_after_the_ring_overflows proves
	// re-entrant log drops increment both LOG_DROPPED_TOTAL and dropped_logs.
	raw := ffi.GetAllocStats()
	got := Stats()
	if got.LogDroppedTotal != raw.DroppedLogs {
		t.Fatalf("Stats().LogDroppedTotal = %d, want ffi.GetAllocStats().DroppedLogs = %d",
			got.LogDroppedTotal, raw.DroppedLogs)
	}
}
