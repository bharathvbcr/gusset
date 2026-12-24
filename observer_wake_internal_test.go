package gusset

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestObserverSeesCallsEndedByPoisonAndClose covers the wakeups that return
// without the normal delivery path: a Submit parked at the uncollected ceiling
// when the handle is poisoned, and a Wait parked when Close begins. Each must
// report exactly one event with the error its caller got.
func TestObserverSeesCallsEndedByPoisonAndClose(t *testing.T) {
	expect := func(t *testing.T, events <-chan CallEvent, want error, class string) CallEvent {
		t.Helper()
		var ev CallEvent
		select {
		case ev = <-events:
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		if !errors.Is(ev.Err, want) || ev.ErrClass != class {
			t.Fatalf("event = %v (%s), want %v (%s)", ev.Err, ev.ErrClass, want, class)
		}
		select {
		case extra := <-events:
			t.Fatalf("second event for one call: %+v", extra)
		case <-time.After(50 * time.Millisecond):
		}
		return ev
	}

	t.Run("submit parked at the ceiling, handle poisoned", func(t *testing.T) {
		events := make(chan CallEvent, 8)
		h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine(),
			WithCallObserver(func(e CallEvent) { events <- e }))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()
		if _, err := h.Submit(context.Background(), []byte{0, 1}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		eventually(t, "first completion stored uncollected", func() bool {
			st := h.Stats()
			return st.Uncollected == 1 && st.InFlight == 0
		})
		done := make(chan error, 1)
		go func() {
			_, err := h.Submit(context.Background(), []byte{0, 2})
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		h.state.latchPoisoned()
		if err := <-done; !errors.Is(err, ErrPoisoned) {
			t.Fatalf("parked Submit = %v, want ErrPoisoned", err)
		}
		ev := expect(t, events, ErrPoisoned, "poisoned")
		if ev.SemWait > 50*time.Millisecond {
			t.Errorf("SemWait = %v counts the time parked at the uncollected ceiling", ev.SemWait)
		}
	})

	t.Run("wait parked, handle closed", func(t *testing.T) {
		events := make(chan CallEvent, 8)
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine(),
			WithCallObserver(func(e CallEvent) { events <- e }))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Diagnostic mode 9 sleeps for 10 ms per unit without checking for cancellation.
		ticket, err := h.Submit(context.Background(), []byte{9, 30})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.Wait(context.Background(), ticket)
			done <- err
		}()
		eventually(t, "waiter registered", func() bool {
			h.state.mu.Lock()
			defer h.state.mu.Unlock()
			return len(h.state.pending) == 1
		})
		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := <-done; !errors.Is(err, ErrClosed) {
			t.Fatalf("parked Wait = %v, want ErrClosed", err)
		}
		if ev := expect(t, events, ErrClosed, "closed"); ev.Ticket != ticket || ev.RoundTrip <= 0 {
			t.Errorf("event = %+v, want ticket %d with a round trip", ev, ticket)
		}
	})
}
