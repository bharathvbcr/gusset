package gusset

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func waitUntilStats(t *testing.T, h *Handle, what string, pred func(HandleStats) bool) HandleStats {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := h.Stats()
		if pred(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last stats=%+v", what, st)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWithCallObserver_NilAndNonNilSettings(t *testing.T) {
	// Setting 1: nil observer leaves callTimings unallocated and hot path unobserved.
	hNil, err := Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(nil))
	if err != nil {
		t.Fatalf("Open with nil observer: %v", err)
	}
	defer hNil.Close()
	if hNil.state.observer != nil {
		t.Fatal("expected nil observer")
	}
	if hNil.state.callTimings != nil {
		t.Fatal("expected callTimings map to remain nil when observer is nil")
	}
	out, err := hNil.Call(context.Background(), []byte{0, 42})
	if err != nil {
		t.Fatalf("Call with nil observer: %v", err)
	}
	if !bytes.Equal(out, []byte{0, 42}) {
		t.Fatalf("unexpected echo: %v", out)
	}

	// Overriding a non-nil observer with nil disables observation.
	called := false
	hCleared, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithCallObserver(func(CallEvent) { called = true }),
		WithCallObserver(nil),
	)
	if err != nil {
		t.Fatalf("Open with cleared observer: %v", err)
	}
	defer hCleared.Close()
	if _, err := hCleared.Call(context.Background(), []byte{0, 7}); err != nil {
		t.Fatalf("Call with cleared observer: %v", err)
	}
	if called {
		t.Fatal("observer should not be called after WithCallObserver(nil) cleared it")
	}

	// Setting 2: non-nil observer records events and can safely call h.Stats().
	var mu sync.Mutex
	var events []CallEvent
	var statsInsideObserver HandleStats
	var hObs *Handle
	hObs, err = Open(WithPoolSize(2), WithDiagnosticEngine(), WithCallObserver(func(ev CallEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if hObs != nil {
			statsInsideObserver = hObs.Stats()
		}
	}))
	if err != nil {
		t.Fatalf("Open with non-nil observer: %v", err)
	}
	defer hObs.Close()

	out, err = hObs.Call(context.Background(), []byte{0, 99})
	if err != nil {
		t.Fatalf("Call with non-nil observer: %v", err)
	}
	if !bytes.Equal(out, []byte{0, 99}) {
		t.Fatalf("unexpected echo: %v", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("expected 1 observed event, got %d", len(events))
	}
	ev := events[0]
	if ev.Ticket == 0 {
		t.Error("expected non-zero ticket")
	}
	if ev.Err != nil || ev.ErrClass != "ok" {
		t.Errorf("expected ok outcome, got err=%v class=%q", ev.Err, ev.ErrClass)
	}
	if ev.RoundTrip <= 0 {
		t.Errorf("expected positive RoundTrip, got %v", ev.RoundTrip)
	}
	if ev.SemWait < 0 || ev.CollectWait < 0 {
		t.Errorf("expected non-negative timings, got semWait=%v collectWait=%v", ev.SemWait, ev.CollectWait)
	}
	if statsInsideObserver.PoolSize != 2 || statsInsideObserver.Completed < 1 {
		t.Errorf("unexpected stats read inside observer: %+v", statsInsideObserver)
	}
}

func TestWithCallObserver_TimingsAcrossCallPaths(t *testing.T) {
	var mu sync.Mutex
	var events []CallEvent
	popEvents := func() []CallEvent {
		mu.Lock()
		defer mu.Unlock()
		out := append([]CallEvent(nil), events...)
		events = nil
		return out
	}

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithCallObserver(func(ev CallEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Semaphore contention: occupy the single worker for 60ms (mode 9: sleep 60ms),
	// then run a second Call and verify SemWait reflects waiting for the permit.
	t1, err := h.Submit(ctx, []byte{9, 6})
	if err != nil {
		t.Fatalf("Submit mode 9: %v", err)
	}
	waitUntilStats(t, h, "first job in flight", func(st HandleStats) bool { return st.InFlight == 1 })

	done2 := make(chan error, 1)
	go func() {
		_, callErr := h.Call(ctx, []byte{0, 1})
		done2 <- callErr
	}()

	// Wait for t1 so the permit is released and Call #2 can proceed.
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait t1: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("Call #2: %v", err)
	}
	evs := popEvents()
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs))
	}
	var contended CallEvent
	foundContended := false
	for _, ev := range evs {
		if ev.Ticket != t1 {
			contended = ev
			foundContended = true
		} else if ev.RoundTrip < 30*time.Millisecond {
			t.Errorf("mode 9 job RoundTrip=%v, expected >= 30ms", ev.RoundTrip)
		}
	}
	if !foundContended {
		t.Fatal("missing event for contended Call #2")
	}
	if contended.SemWait < 10*time.Millisecond {
		t.Errorf("contended Call SemWait=%v, expected >= 10ms", contended.SemWait)
	}

	// 2. Submit + delayed Wait: verify CollectWait captures time spent sitting in completed.
	t3, err := h.Submit(ctx, []byte{0, 2})
	if err != nil {
		t.Fatalf("Submit t3: %v", err)
	}
	waitUntilStats(t, h, "t3 uncollected", func(st HandleStats) bool { return st.Uncollected == 1 })
	time.Sleep(35 * time.Millisecond)
	if _, err := h.Wait(ctx, t3); err != nil {
		t.Fatalf("Wait t3: %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 {
		t.Fatalf("expected 1 event for Submit+Wait, got %d", len(evs))
	}
	if evs[0].Ticket != t3 {
		t.Errorf("got ticket %d, want %d", evs[0].Ticket, t3)
	}
	if evs[0].CollectWait < 20*time.Millisecond {
		t.Errorf("delayed Wait CollectWait=%v, expected >= 20ms", evs[0].CollectWait)
	}
	if evs[0].Err != nil || evs[0].ErrClass != "ok" {
		t.Errorf("unexpected error on Submit+Wait: err=%v class=%q", evs[0].Err, evs[0].ErrClass)
	}

	// 3. CallBuffer (small inline and large >4 KiB buffer).
	for _, size := range []int{64, 8192} {
		inBuf, err := h.NewBuffer(size)
		if err != nil {
			t.Fatalf("NewBuffer(%d): %v", size, err)
		}
		inBuf.Bytes()[0] = 0 // echo
		inBuf.Bytes()[size-1] = 0x5A
		outBuf, err := h.CallBuffer(ctx, inBuf)
		_ = inBuf.Free()
		if err != nil {
			t.Fatalf("CallBuffer(%d): %v", size, err)
		}
		if len(outBuf.Bytes()) != size || outBuf.Bytes()[size-1] != 0x5A {
			_ = outBuf.Free()
			t.Fatalf("CallBuffer(%d) echoed wrong payload", size)
		}
		_ = outBuf.Free()

		evs = popEvents()
		if len(evs) != 1 {
			t.Fatalf("CallBuffer(%d): expected 1 event, got %d", size, len(evs))
		}
		if evs[0].Err != nil || evs[0].ErrClass != "ok" || evs[0].Ticket == 0 || evs[0].RoundTrip <= 0 {
			t.Errorf("CallBuffer(%d) unexpected event: %+v", size, evs[0])
		}
	}

	// 4. Submit + WaitBuffer.
	t4, err := h.Submit(ctx, []byte{0, 3, 4})
	if err != nil {
		t.Fatalf("Submit t4: %v", err)
	}
	outBuf, err := h.WaitBuffer(ctx, t4)
	if err != nil {
		t.Fatalf("WaitBuffer t4: %v", err)
	}
	_ = outBuf.Free()
	evs = popEvents()
	if len(evs) != 1 || evs[0].Ticket != t4 || evs[0].Err != nil || evs[0].ErrClass != "ok" {
		t.Errorf("Submit+WaitBuffer unexpected events: %+v", evs)
	}

	// 5. Discard cleans up callTimings without leaking.
	t5, err := h.Submit(ctx, []byte{0, 5})
	if err != nil {
		t.Fatalf("Submit t5: %v", err)
	}
	if err := h.Discard(t5); err != nil {
		t.Fatalf("Discard t5: %v", err)
	}
	h.state.mu.Lock()
	remaining := len(h.state.callTimings)
	h.state.mu.Unlock()
	if remaining != 0 {
		t.Errorf("expected 0 callTimings entries after Discard, got %d", remaining)
	}
}

func TestWithCallObserver_CancelledAndErrorClassifications(t *testing.T) {
	var mu sync.Mutex
	var events []CallEvent
	popEvents := func() []CallEvent {
		mu.Lock()
		defer mu.Unlock()
		out := append([]CallEvent(nil), events...)
		events = nil
		return out
	}

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), WithCallObserver(func(ev CallEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// 1. In-flight deadline exceeded during Wait (abandoned non-cooperative job).
	inFlightCtx, cancelInFlight := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelInFlight()
	_, err = h.Call(inFlightCtx, []byte{9, 12}) // 120ms non-cooperative sleep
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	evs := popEvents()
	if len(evs) != 1 {
		t.Fatalf("expected 1 event for timed-out Call, got %d", len(evs))
	}
	if evs[0].Ticket == 0 {
		t.Error("expected non-zero ticket for in-flight timeout")
	}
	if evs[0].RoundTrip < 15*time.Millisecond {
		t.Errorf("expected RoundTrip >= 15ms before timeout, got %v", evs[0].RoundTrip)
	}
	if !errors.Is(evs[0].Err, context.DeadlineExceeded) || evs[0].ErrClass != "deadline_exceeded" {
		t.Errorf("unexpected error classification: err=%v class=%q", evs[0].Err, evs[0].ErrClass)
	}

	// 2. Semaphore wait timeout while the abandoned job still holds the single permit.
	semCtx, cancelSem := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelSem()
	_, err = h.Call(semCtx, []byte{0, 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on semaphore wait, got %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 {
		t.Fatalf("expected 1 event for semaphore timeout, got %d", len(evs))
	}
	if evs[0].Ticket != 0 {
		t.Errorf("expected Ticket=0 for pre-submit semaphore timeout, got %d", evs[0].Ticket)
	}
	if evs[0].SemWait < 10*time.Millisecond {
		t.Errorf("expected SemWait >= 10ms, got %v", evs[0].SemWait)
	}
	if evs[0].RoundTrip != 0 || evs[0].CollectWait != 0 {
		t.Errorf("expected zero RoundTrip/CollectWait for pre-submit failure, got %+v", evs[0])
	}
	if evs[0].ErrClass != "deadline_exceeded" {
		t.Errorf("expected deadline_exceeded class, got %q", evs[0].ErrClass)
	}

	// Wait for the abandoned job to finish so the permit is free.
	waitUntilStats(t, h, "abandoned job drained", func(st HandleStats) bool {
		return st.InFlight == 0 && st.Abandoned == 0
	})

	// 3. Explicit cancellation during in-flight Call.
	cancelCtx, cancelExplicit := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancelExplicit()
	}()
	_, err = h.Call(cancelCtx, []byte{5, 20}) // cooperative sleep
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 || evs[0].ErrClass != "canceled" || !errors.Is(evs[0].Err, context.Canceled) {
		t.Errorf("expected canceled event, got %+v", evs)
	}

	waitUntilStats(t, h, "cancelled job drained", func(st HandleStats) bool {
		return st.InFlight == 0
	})

	// 4. Panic poisons handle; subsequent call reports poisoned.
	_, err = h.Call(context.Background(), []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 || evs[0].ErrClass != "panic" || !errors.Is(evs[0].Err, ErrPanic) {
		t.Errorf("expected panic event, got %+v", evs)
	}

	_, err = h.Call(context.Background(), []byte{0})
	if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned, got %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 || evs[0].ErrClass != "poisoned" || !errors.Is(evs[0].Err, ErrPoisoned) {
		t.Errorf("expected poisoned event, got %+v", evs)
	}

	// 5. Closed handle reports closed.
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err = h.Call(context.Background(), []byte{0})
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
	evs = popEvents()
	if len(evs) != 1 || evs[0].ErrClass != "closed" || !errors.Is(evs[0].Err, ErrClosed) {
		t.Errorf("expected closed event, got %+v", evs)
	}

	h.state.mu.Lock()
	leaked := len(h.state.callTimings)
	h.state.mu.Unlock()
	if leaked != 0 {
		t.Errorf("expected 0 callTimings entries after Close, got %d", leaked)
	}
}

func TestHandleStats_LiveGaugesAndCounters(t *testing.T) {
	// Nil handle is safe and returns zero value.
	var nilHandle *Handle
	if st := nilHandle.Stats(); st != (HandleStats{}) {
		t.Fatalf("nil Handle.Stats() = %+v, want zero value", st)
	}

	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	st := h.Stats()
	if st.PoolSize != 2 || st.InFlight != 0 || st.Uncollected != 0 || st.Abandoned != 0 ||
		st.BufBytes != 0 || st.Poisoned || st.Closed || st.Completed != 0 || st.Errors != 0 {
		t.Fatalf("unexpected initial HandleStats: %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// BufBytes tracks live NewBuffer bytes even without WithBufferBudget.
	b1, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer(8192): %v", err)
	}
	if got := h.Stats().BufBytes; got != 8192 {
		t.Fatalf("BufBytes after 8192 alloc = %d, want 8192", got)
	}
	b2, err := h.NewBuffer(4096)
	if err != nil {
		t.Fatalf("NewBuffer(4096): %v", err)
	}
	if got := h.Stats().BufBytes; got != 12288 {
		t.Fatalf("BufBytes after second alloc = %d, want 12288", got)
	}
	_ = b1.Free()
	if got := h.Stats().BufBytes; got != 4096 {
		t.Fatalf("BufBytes after freeing b1 = %d, want 4096", got)
	}
	_ = b2.Free()
	if got := h.Stats().BufBytes; got != 0 {
		t.Fatalf("BufBytes after freeing b2 = %d, want 0", got)
	}

	// Uncollected and Completed counters.
	ticket, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	st = waitUntilStats(t, h, "uncollected result", func(s HandleStats) bool {
		return s.Uncollected == 1 && s.Completed == 1
	})
	if st.Errors != 0 {
		t.Errorf("expected 0 errors, got %d", st.Errors)
	}
	if _, err := h.Wait(ctx, ticket); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if st := h.Stats(); st.Uncollected != 0 || st.InFlight != 0 || st.Completed != 1 {
		t.Errorf("unexpected stats after Wait: %+v", st)
	}

	// InFlight and Abandoned gauges on a non-cooperative sleeping job.
	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer shortCancel()
	_, err = h.Call(shortCtx, []byte{9, 12}) // 120ms sleep
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	st = h.Stats()
	if st.Abandoned != 1 || st.InFlight != 1 {
		t.Errorf("expected Abandoned=1, InFlight=1 immediately after detach, got %+v", st)
	}
	st = waitUntilStats(t, h, "abandoned job finishes", func(s HandleStats) bool {
		return s.Abandoned == 0 && s.InFlight == 0 && s.Completed == 2
	})
	if st.Errors != 0 {
		t.Errorf("expected 0 worker errors for non-cooperative job, got %d", st.Errors)
	}

	// Poisoned and Errors counters on panic.
	_, err = h.Call(ctx, []byte{1})
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	st = h.Stats()
	if !st.Poisoned || st.Completed != 3 || st.Errors != 1 {
		t.Errorf("unexpected stats after panic: %+v", st)
	}

	// Closed flag after Close.
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st = h.Stats()
	if !st.Closed || !st.Poisoned || st.InFlight != 0 || st.Uncollected != 0 {
		t.Errorf("unexpected stats after Close: %+v", st)
	}
}
