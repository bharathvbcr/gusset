package gusset_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestExperiment_CloseLifecycleAndAsyncCancel verifies all four lifecycle fixes:
//  1. Parked semaphore submitters unblock immediately on Close with ErrClosed.
//  2. Multiple parked WithMaxUncollected submitters unblock immediately on Close.
//  3. Parked live-context Wait callers unblock immediately on Close with ErrClosed
//     and inline completions do not race between nil and ErrClosed.
//  4. Handle.Discard cooperatively cancels mode 5 jobs and releases the pool permit
//     promptly, matching cancelled Wait.
func TestExperiment_CloseLifecycleAndAsyncCancel(t *testing.T) {
	t.Run("Exp1_ParkedSemCallerUnblocksOnClose", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		// Warm up the worker so it is running.
		if _, err := h.Call(bg, []byte{0}); err != nil {
			_ = h.Close()
			t.Fatalf("warm-up Call: %v", err)
		}

		// Occupy the single worker with a 300 ms non-cooperative job (mode 9).
		if _, err := h.Submit(bg, []byte{9, 30}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}

		type result struct {
			err error
			at  time.Time
		}
		parkedDone := make(chan result, 1)
		go func() {
			_, err := h.Submit(bg, []byte{0})
			parkedDone <- result{err: err, at: time.Now()}
		}()
		// Give the goroutine time to park on s.sem.
		time.Sleep(20 * time.Millisecond)

		closeStart := time.Now()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- h.Close()
		}()

		res := <-parkedDone
		elapsed := res.at.Sub(closeStart)
		if !errors.Is(res.err, gusset.ErrClosed) {
			t.Fatalf("parked submitter got %v, want ErrClosed", res.err)
		}
		if elapsed > 20*time.Millisecond {
			t.Fatalf("parked submitter took %v after Close started, want < 20ms (not stalled behind 300ms worker)", elapsed)
		}
		t.Logf("Exp1: parked s.sem caller unblocked in %v", elapsed)

		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("Exp2_ParkedMaxUncollectedCallersUnblockOnClose", func(t *testing.T) {
		const waiters = 4
		h, err := gusset.Open(
			gusset.WithPoolSize(waiters+2),
			gusset.WithMaxUncollected(1),
			gusset.WithDiagnosticEngine(),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		// Submit the 300 ms non-cooperative job first so it occupies a worker
		// (making Close's HandleClose join take ~300 ms), then submit one fast
		// job whose completion lands in completed and hits maxUncollected = 1.
		if _, err := h.Submit(bg, []byte{9, 30}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}
		if _, err := h.Submit(bg, []byte{0, 1}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit fill: %v", err)
		}
		// Wait briefly for the fast job to land in completed.
		time.Sleep(20 * time.Millisecond)

		type result struct {
			err error
			at  time.Time
		}
		results := make(chan result, waiters)
		for i := 0; i < waiters; i++ {
			go func() {
				_, err := h.Submit(bg, []byte{0})
				results <- result{err: err, at: time.Now()}
			}()
		}
		time.Sleep(25 * time.Millisecond)

		closeStart := time.Now()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- h.Close()
		}()

		for i := 0; i < waiters; i++ {
			res := <-results
			elapsed := res.at.Sub(closeStart)
			if !errors.Is(res.err, gusset.ErrClosed) {
				t.Fatalf("uncollected waiter %d got %v, want ErrClosed", i, res.err)
			}
			if elapsed > 20*time.Millisecond {
				t.Fatalf("uncollected waiter %d took %v after Close started, want < 20ms", i, elapsed)
			}
		}
		t.Logf("Exp2: all %d parked WithMaxUncollected callers unblocked immediately", waiters)

		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("Exp3_ParkedWaiterUnblocksAndDeterministicInlineClose", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			_ = h.Close()
			t.Fatalf("warm-up Call: %v", err)
		}

		ticket, err := h.Submit(bg, []byte{9, 30})
		if err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}

		type result struct {
			err error
			at  time.Time
		}
		waitDone := make(chan result, 1)
		go func() {
			_, err := h.Wait(bg, ticket)
			waitDone <- result{err: err, at: time.Now()}
		}()
		time.Sleep(20 * time.Millisecond)

		closeStart := time.Now()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- h.Close()
		}()

		res := <-waitDone
		elapsed := res.at.Sub(closeStart)
		if !errors.Is(res.err, gusset.ErrClosed) {
			t.Fatalf("parked Wait got %v, want ErrClosed", res.err)
		}
		if elapsed > 20*time.Millisecond {
			t.Fatalf("parked Wait took %v after Close started, want < 20ms", elapsed)
		}
		t.Logf("Exp3a: parked live-ctx Wait unblocked in %v", elapsed)

		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Exp3b: Inline completions stored before Close must deterministically
		// return ErrClosed once Close has started (no nil vs ErrClosed race).
		for rep := 0; rep < 30; rep++ {
			h2, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("rep %d: Open: %v", rep, err)
			}
			tk, err := h2.Submit(bg, []byte{0, 1, 2, 3}) // 4-byte inline result
			if err != nil {
				_ = h2.Close()
				t.Fatalf("rep %d: Submit: %v", rep, err)
			}
			// Wait for the inline result to complete and sit in completed, then Close.
			time.Sleep(2 * time.Millisecond)
			if err := h2.Close(); err != nil {
				t.Fatalf("rep %d: Close: %v", rep, err)
			}
			_, err = h2.Wait(bg, tk)
			if !errors.Is(err, gusset.ErrClosed) {
				t.Fatalf("rep %d: Wait on inline result after Close = %v, want ErrClosed", rep, err)
			}
		}
	})

	t.Run("Exp4_DiscardCancelsCooperativeJobAndReleasesPermit", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			t.Fatalf("warm-up Call: %v", err)
		}

		// Cooperative mode 5 job: 30 iterations * 10 ms = 300 ms.
		ticket, err := h.Submit(bg, []byte{5, 30})
		if err != nil {
			t.Fatalf("Submit mode 5: %v", err)
		}
		// Let the worker enter the cooperative loop.
		time.Sleep(15 * time.Millisecond)

		discardStart := time.Now()
		if err := h.Discard(ticket); err != nil {
			t.Fatalf("Discard: %v", err)
		}

		// A follow-up Call must acquire the single pool permit promptly once the
		// cooperative job observes cancellation at its next 10 ms check.
		callCtx, cancel := context.WithTimeout(bg, 2*time.Second)
		defer cancel()
		if _, err := h.Call(callCtx, []byte{0}); err != nil {
			t.Fatalf("follow-up Call after Discard: %v", err)
		}
		elapsed := time.Since(discardStart)
		if elapsed > 100*time.Millisecond {
			t.Fatalf("permit released after Discard in %v, want < 100ms (job should have cancelled instead of running 300ms)", elapsed)
		}
		t.Logf("Exp4: Discard released cooperative worker permit in %v", elapsed)
	})
}

func TestCloseContext_BoundedTimeoutOnNonCooperativeJob(t *testing.T) {
	t.Run("DeadlineExpiresAt50msOn300msMode9Job", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			_ = h.Close()
			t.Fatalf("warm-up Call: %v", err)
		}

		if _, err := h.Submit(bg, []byte{9, 30}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}
		// Ensure worker is inside mode 9 before CloseContext starts.
		time.Sleep(25 * time.Millisecond)

		ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		err = h.CloseContext(ctx)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatalf("CloseContext(50ms) on 300ms mode 9 job returned nil, want timeout error")
		}
		if !errors.Is(err, gusset.ErrGeneric) || !strings.Contains(err.Error(), "workers still running") {
			t.Fatalf("CloseContext(50ms) error = %v, want gusset_handle_close_timeout error mentioning 'workers still running'", err)
		}
		if elapsed > 80*time.Millisecond {
			t.Fatalf("CloseContext(50ms) took %v, want < 80ms", elapsed)
		}
		t.Logf("CloseContext(50ms) returned %q in %v", err.Error(), elapsed)

		// Wait for the detached worker and gusset-close thread to finish and drop
		// the Arc cleanly, then verify a new handle works without corruption.
		time.Sleep(350 * time.Millisecond)
		h2, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("second Open: %v", err)
		}
		defer h2.Close()
		if out, err := h2.Call(bg, []byte{0, 42}); err != nil || len(out) != 2 || out[1] != 42 {
			t.Fatalf("second handle Call = (%v, %v), want ([0 42], nil)", out, err)
		}
	})

	t.Run("CancelledBeforeDeadline", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			_ = h.Close()
			t.Fatalf("warm-up Call: %v", err)
		}
		if _, err := h.Submit(bg, []byte{9, 30}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}
		time.Sleep(25 * time.Millisecond)

		ctx, cancel := context.WithTimeout(bg, 5*time.Second)
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err = h.CloseContext(ctx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CloseContext cancelled early = %v, want context.Canceled", err)
		}
		if elapsed > 120*time.Millisecond {
			t.Fatalf("CloseContext cancelled early took %v, want < 120ms", elapsed)
		}
		// Let background close finish cleanly before test ends.
		time.Sleep(350 * time.Millisecond)
	})

	t.Run("EdgeCases", func(t *testing.T) {
		var nilH *gusset.Handle
		if err := nilH.CloseContext(context.Background()); !errors.Is(err, gusset.ErrNilHandle) {
			t.Fatalf("nil Handle.CloseContext = %v, want ErrNilHandle", err)
		}

		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		//lint:ignore SA1012 intentionally testing nil context refusal
		if err := h.CloseContext(nil); !errors.Is(err, gusset.ErrNilContext) {
			_ = h.Close()
			t.Fatalf("CloseContext(nil) = %v, want ErrNilContext", err)
		}

		// Idle handle closes cleanly with CloseContext.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if err := h.CloseContext(ctx); err != nil {
			t.Fatalf("idle CloseContext = %v, want nil", err)
		}
		// Second CloseContext on already-closed handle returns the cached outcome.
		if err := h.CloseContext(ctx); err != nil {
			t.Fatalf("second CloseContext = %v, want nil", err)
		}
	})

	t.Run("ConcurrentSecondCloseContextRespectsItsOwnContext", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			_ = h.Close()
			t.Fatalf("warm-up Call: %v", err)
		}
		if _, err := h.Submit(bg, []byte{9, 30}); err != nil {
			_ = h.Close()
			t.Fatalf("Submit mode 9: %v", err)
		}
		time.Sleep(25 * time.Millisecond)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.Close()
		}()
		time.Sleep(15 * time.Millisecond)

		ctx, cancel := context.WithTimeout(bg, 30*time.Millisecond)
		defer cancel()
		start := time.Now()
		err = h.CloseContext(ctx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second concurrent CloseContext = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("second concurrent CloseContext took %v, want < 100ms", elapsed)
		}
		wg.Wait()
	})
}

func TestHandleCancel_AndDiscard(t *testing.T) {
	t.Run("CancelStopsCooperativeMode5Job", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		bg := context.Background()
		if _, err := h.Call(bg, []byte{0}); err != nil {
			t.Fatalf("warm-up Call: %v", err)
		}

		// Mode 5: 50 * 10 ms = 500 ms cooperative job.
		ticket, err := h.Submit(bg, []byte{5, 50})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		time.Sleep(15 * time.Millisecond)

		start := time.Now()
		if err := h.Cancel(ticket); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		// Cancel is idempotent.
		if err := h.Cancel(ticket); err != nil {
			t.Fatalf("second Cancel: %v", err)
		}

		// Wait still works on a cancelled ticket and observes context.Canceled.
		_, err = h.Wait(bg, ticket)
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait after Cancel = %v, want context.Canceled", err)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("Wait after Cancel took %v, want < 100ms", elapsed)
		}
	})

	t.Run("CancelEdgeCases", func(t *testing.T) {
		var nilH *gusset.Handle
		if err := nilH.Cancel(1); !errors.Is(err, gusset.ErrNilHandle) {
			t.Fatalf("nil Handle.Cancel = %v, want ErrNilHandle", err)
		}

		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Unknown ticket is a no-op (matches gusset_cancel).
		if err := h.Cancel(999999); err != nil {
			_ = h.Close()
			t.Fatalf("Cancel(unknown) = %v, want nil", err)
		}

		// Already-completed ticket is a no-op.
		tk, err := h.Submit(context.Background(), []byte{0, 1})
		if err != nil {
			_ = h.Close()
			t.Fatalf("Submit: %v", err)
		}
		if _, err := h.Wait(context.Background(), tk); err != nil {
			_ = h.Close()
			t.Fatalf("Wait: %v", err)
		}
		if err := h.Cancel(tk); err != nil {
			_ = h.Close()
			t.Fatalf("Cancel(completed) = %v, want nil", err)
		}

		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := h.Cancel(tk); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("Cancel after Close = %v, want ErrClosed", err)
		}
	})

	t.Run("DiscardEdgeCasesAndBusyDoesNotCancel", func(t *testing.T) {
		var nilH *gusset.Handle
		if err := nilH.Discard(1); !errors.Is(err, gusset.ErrNilHandle) {
			t.Fatalf("nil Handle.Discard = %v, want ErrNilHandle", err)
		}

		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		bg := context.Background()
		if err := h.Discard(999999); !errors.Is(err, gusset.ErrUnknownTicket) {
			_ = h.Close()
			t.Fatalf("Discard(unknown) = %v, want ErrUnknownTicket", err)
		}

		// A ticket with an active waiter must return ErrTicketBusy and MUST NOT
		// cancel the waiter's cooperative job.
		tk, err := h.Submit(bg, []byte{5, 10}) // 100 ms cooperative job
		if err != nil {
			_ = h.Close()
			t.Fatalf("Submit: %v", err)
		}
		waitErrCh := make(chan error, 1)
		go func() {
			_, err := h.Wait(bg, tk)
			waitErrCh <- err
		}()
		time.Sleep(15 * time.Millisecond)

		if err := h.Discard(tk); !errors.Is(err, gusset.ErrTicketBusy) {
			_ = h.Close()
			t.Fatalf("Discard(busy) = %v, want ErrTicketBusy", err)
		}
		if err := <-waitErrCh; err != nil {
			_ = h.Close()
			t.Fatalf("active Wait failed after refused Discard(busy): %v", err)
		}

		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := h.Discard(tk); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("Discard after Close = %v, want ErrClosed", err)
		}
	})
}
