package gusset

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestSubmitInput_CancelledSubmitterPassesOnUncollectedWake covers a submitter
// that takes the single uncollectedCh signal and then gives up: while it waits
// for a permit its context ends. The slot it was told about is still free, so
// the next parked submitter has to be woken for it.
func TestSubmitInput_CancelledSubmitterPassesOnUncollectedWake(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	s := h.state

	first, err := h.Submit(context.Background(), []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	eventually(t, "first completion stored uncollected", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.completed) == 1 && len(s.sem) == 0
	})

	submit := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := h.Submit(ctx, []byte{0, 2})
			done <- err
		}()
		// Receivers on a channel are served in arrival order, so parking the
		// submitters one at a time fixes which of them gets the signal.
		time.Sleep(50 * time.Millisecond)
		return done
	}
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelB()
	doneA := submit(ctxA)
	doneB := submit(ctxB)

	// Hold the only permit, so the submitter the signal wakes parks again.
	s.sem <- struct{}{}
	if err := h.Discard(first); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	cancelA()
	if err := <-doneA; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Submit = %v, want context.Canceled", err)
	}
	<-s.sem

	if err := <-doneB; err != nil {
		t.Fatalf("second Submit never saw the free slot: %v", err)
	}
}
