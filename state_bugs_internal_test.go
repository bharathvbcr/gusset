package gusset

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// TestAllocBuffer_LatchesPoisonedOnErrPanicAndErrPoisoned verifies that
// allocBuffer latches s.poisoned when ffi.BufAlloc returns ErrPanic or
// ErrPoisoned, matching submitInput (I2/R10).
func TestAllocBuffer_LatchesPoisonedOnErrPanicAndErrPoisoned(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "ErrPanic", err: &Error{Code: ErrPanic.Code, Msg: "injected alloc panic"}},
		{name: "ErrPoisoned", err: &Error{Code: ErrPoisoned.Code, Msg: "injected alloc poisoned"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer h.Close()

			orig := bufAllocFn
			calls := 0
			bufAllocFn = func(h ffi.Handle, n int) (uint64, []byte, error) {
				calls++
				return 0, nil, tc.err
			}
			defer func() { bufAllocFn = orig }()

			if _, err := h.NewBuffer(64); !errors.Is(err, tc.err) {
				t.Fatalf("first NewBuffer err = %v, want %v", err, tc.err)
			}
			if !h.state.poisoned.Load() {
				t.Fatalf("expected handleState.poisoned to be latched after %s", tc.name)
			}
			// Subsequent NewBuffer must fail fast with ErrPoisoned without re-entering FFI.
			if _, err := h.NewBuffer(64); !errors.Is(err, ErrPoisoned) {
				t.Fatalf("second NewBuffer err = %v, want ErrPoisoned", err)
			}
			if calls != 1 {
				t.Fatalf("bufAllocFn called %d times, want 1 (fast-fail on poison)", calls)
			}
		})
	}
}

// TestSubmitInput_ReleasesSemBeforeBlockingOnMaxUncollected verifies that a
// submitter parked at the maxUncollected ceiling does not hold a s.sem permit,
// preventing permit starvation / deadlock (I4).
func TestSubmitInput_ReleasesSemBeforeBlockingOnMaxUncollected(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Fill maxUncollected with 1 completed uncollected ticket.
	t1, err := h.Submit(context.Background(), []byte{0, 1})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	eventually(t, "first completion stored uncollected", func() bool {
		h.state.mu.Lock()
		n := len(h.state.completed)
		h.state.mu.Unlock()
		return n == 1 && len(h.state.sem) == 0
	})

	// Second Submit blocks on maxUncollected; it must NOT hold the single s.sem permit.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		t2, err := h.Submit(ctx, []byte{0, 2})
		if err == nil {
			_ = h.Discard(t2)
		}
		done <- err
	}()

	// Wait briefly for the second Submit to park on maxUncollected, then verify
	// s.sem is free (len == 0).
	time.Sleep(25 * time.Millisecond)
	if got := len(h.state.sem); got != 0 {
		t.Fatalf("len(s.sem) = %d while submitter is blocked on maxUncollected, want 0", got)
	}

	// Collect t1 -> unblocks the second Submit cleanly.
	if _, err := h.Wait(context.Background(), t1); err != nil {
		t.Fatalf("Wait(t1): %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second Submit returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Submit did not unblock after Wait freed uncollected slot")
	}
}

// TestSubmitInput_WakesImmediatelyOnPoisonOrCloseWhileBlockedOnMaxUncollected
// verifies that submitters parked in the maxUncollected wait loop wake
// immediately when the handle is poisoned or closed.
func TestSubmitInput_WakesImmediatelyOnPoisonOrCloseWhileBlockedOnMaxUncollected(t *testing.T) {
	t.Run("Poison", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		_, err = h.Submit(context.Background(), []byte{0, 1})
		if err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		eventually(t, "first completion stored", func() bool {
			h.state.mu.Lock()
			n := len(h.state.completed)
			h.state.mu.Unlock()
			return n == 1
		})

		done := make(chan error, 1)
		go func() {
			_, err := h.Submit(context.Background(), []byte{0, 2})
			done <- err
		}()

		time.Sleep(25 * time.Millisecond)
		// Poison the handle; the parked submitter must wake immediately with ErrPoisoned.
		h.state.latchPoisoned()

		select {
		case err := <-done:
			if !errors.Is(err, ErrPoisoned) {
				t.Fatalf("Submit after poison = %v, want ErrPoisoned", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Submit parked on maxUncollected did not wake on poison")
		}
	})

	t.Run("Close", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		_, err = h.Submit(context.Background(), []byte{0, 1})
		if err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		eventually(t, "first completion stored", func() bool {
			h.state.mu.Lock()
			n := len(h.state.completed)
			h.state.mu.Unlock()
			return n == 1
		})

		done := make(chan error, 1)
		go func() {
			_, err := h.Submit(context.Background(), []byte{0, 2})
			done <- err
		}()

		time.Sleep(25 * time.Millisecond)
		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		select {
		case err := <-done:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Submit after Close = %v, want ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Submit parked on maxUncollected did not wake on Close")
		}
	})
}

// TestWaitRing_FailedWakeOrClosedPipeDoesNotDriftTokensOwed verifies that a
// failed wake-token pipe write (recorded via RingShared.waiting bits 1..31) or
// a closed pipe never leaves tr.tokensOwed permanently positive.
func TestWaitRing_FailedWakeOrClosedPipeDoesNotDriftTokensOwed(t *testing.T) {
	t.Run("FailedWakeDuringWaitRing", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()

		fr := newFakeRing(2, w)
		tr := newTicketReader(r)
		tr.attachRing(fr.ring())

		// Publish a record into the ring and simulate a worker that took bit 0
		// (clearing it to 0) and then failed publish_completion, recording +2
		// in bits 1..31 before waitRing swaps waiting to 0.
		if !fr.tryPublish(encodeRecord(fuzzRecord{ticket: 42, inline: true, data: []byte("ok")})) {
			t.Fatal("tryPublish failed")
		}
		atomic.StoreUint32(fr.waiting(), 2) // bit 0 = 0 (taken), failed count = 1

		// waitRing sees ringReady() == true (skips fillMode), swaps waiting (3 -> 0)
		// because OrUint32(waiting, 1) made it 3 (bit 0 = 1, failed = 1).
		// Now test the exact race where worker clears bit 0 AND records failed wake (+2):
		tr.tokensOwed = 1 // simulate prior waitRing that observed prev&1==0 before note_failed_wake
		tr.reconcileFailedWakes()
		if tr.tokensOwed != 0 {
			t.Fatalf("tr.tokensOwed = %d after reconcileFailedWakes, want 0", tr.tokensOwed)
		}
		if got := atomic.LoadUint32(fr.waiting()); got != 0 {
			t.Fatalf("waiting = %d after reconcileFailedWakes, want 0", got)
		}
	})

	t.Run("ClosedPipeResetsTokensOwed", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		fr := newFakeRing(2, w)
		tr := newTicketReader(r)
		tr.attachRing(fr.ring())

		// Close write end so fillMode(readPark) returns io.EOF.
		_ = w.Close()
		// Simulate worker clearing waiting before EOF.
		atomic.StoreUint32(fr.waiting(), 0)

		err = tr.waitRing()
		if err == nil {
			t.Fatal("waitRing on closed pipe returned nil, want EOF")
		}
		if tr.tokensOwed != 0 {
			t.Fatalf("tr.tokensOwed = %d after closed pipe waitRing, want 0", tr.tokensOwed)
		}
	})
}
