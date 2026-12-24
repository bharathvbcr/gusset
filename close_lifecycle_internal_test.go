package gusset

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

func medianDuration(ds []time.Duration) time.Duration {
	cp := slices.Clone(ds)
	slices.Sort(cp)
	return cp[len(cp)/2]
}

// closeUnblockLimit is how long a parked caller may take to hear about a close.
// The worker being joined holds its thread for 300 ms, so a caller stuck behind
// the join takes that long; the rest of the gap is room for a loaded host.
const closeUnblockLimit = 100 * time.Millisecond

// TestExperiment_CloseLifecycleAndAsyncCancel verifies the four close/cancel
// lifecycle experiments:
//   - Exp 1: Parked s.sem submitters unblock with ErrClosed well before the worker join during Close.
//   - Exp 2: Multiple submitters parked under WithMaxUncollected all unblock with
//     ErrClosed well before the worker join during Close.
//   - Exp 3: Parked Wait and WaitBuffer callers on non-cooperative jobs (inline
//     and large payloads) unblock with ErrClosed well before the worker join with zero nil races.
//   - Exp 4: Cancel then Discard on a running cooperative job releases its
//     worker permit promptly, matching cancelled Wait within 2x.
func TestExperiment_CloseLifecycleAndAsyncCancel(t *testing.T) {
	const trials = 5

	t.Run("Exp1_ParkedSemSubmitters", func(t *testing.T) {
		var latencies []time.Duration
		for trial := range trials {
			h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("trial %d: Open: %v", trial, err)
			}
			live := context.Background()
			// Occupy the sole permit with a 300 ms non-cooperative mode 9 job.
			if _, err := h.Submit(live, []byte{9, 30}); err != nil {
				_ = h.Close()
				t.Fatalf("trial %d: Submit blocker: %v", trial, err)
			}

			type result struct {
				err error
				at  time.Time
			}
			const parked = 3
			resCh := make(chan result, parked)
			started := make(chan struct{}, parked)
			for range parked {
				go func() {
					started <- struct{}{}
					_, err := h.Submit(live, []byte{0, 1})
					resCh <- result{err: err, at: time.Now()}
				}()
			}
			for range parked {
				<-started
			}
			// Give parked goroutines a moment to enter the s.sem select.
			time.Sleep(10 * time.Millisecond)

			closeDone := make(chan error, 1)
			t0 := time.Now()
			go func() { closeDone <- h.Close() }()

			var maxLat time.Duration
			for j := range parked {
				r := <-resCh
				if !errors.Is(r.err, ErrClosed) {
					t.Errorf("trial %d caller %d: got %v, want ErrClosed", trial, j, r.err)
				}
				if d := r.at.Sub(t0); d > maxLat {
					maxLat = d
				}
			}
			if err := <-closeDone; err != nil {
				t.Fatalf("trial %d: Close: %v", trial, err)
			}
			latencies = append(latencies, maxLat)
		}
		med := medianDuration(latencies)
		t.Logf("Exp1 parked s.sem unblock latencies: %v (median %v)", latencies, med)
		if med >= closeUnblockLimit {
			t.Fatalf("Exp1 median unblock latency = %v, want < %v", med, closeUnblockLimit)
		}
	})

	t.Run("Exp2_WithMaxUncollectedSubmitters", func(t *testing.T) {
		var latencies []time.Duration
		for trial := range trials {
			h, err := Open(WithPoolSize(4), WithMaxUncollected(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("trial %d: Open: %v", trial, err)
			}
			live := context.Background()
			// Start a 300 ms non-cooperative blocker on worker 1 so Close takes ~300 ms.
			if _, err := h.Submit(live, []byte{9, 30}); err != nil {
				_ = h.Close()
				t.Fatalf("trial %d: Submit blocker: %v", trial, err)
			}
			// Fill the uncollected ceiling (1) with a fast job on worker 2.
			fastTicket, err := h.Submit(live, []byte{0, 1})
			if err != nil {
				_ = h.Close()
				t.Fatalf("trial %d: Submit fast: %v", trial, err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				h.state.mu.Lock()
				_, done := h.state.completed[fastTicket]
				h.state.mu.Unlock()
				if done {
					break
				}
				if time.Now().After(deadline) {
					_ = h.Close()
					t.Fatalf("trial %d: fast job did not complete", trial)
				}
				runtime.Gosched()
			}

			// Park 3 submitters on s.uncollectedCh (poolSize=4 leaves a permit for each).
			type result struct {
				err error
				at  time.Time
			}
			const parked = 3
			resCh := make(chan result, parked)
			started := make(chan struct{}, parked)
			for range parked {
				go func() {
					started <- struct{}{}
					_, err := h.Submit(live, []byte{0, 2})
					resCh <- result{err: err, at: time.Now()}
				}()
			}
			for range parked {
				<-started
			}
			// Give them a moment to reach uncollectedCh. A submitter waiting there
			// holds no permit, so the semaphore cannot say when they have.
			time.Sleep(10 * time.Millisecond)

			closeDone := make(chan error, 1)
			t0 := time.Now()
			go func() { closeDone <- h.Close() }()

			var maxLat time.Duration
			for j := range parked {
				r := <-resCh
				if !errors.Is(r.err, ErrClosed) {
					t.Errorf("trial %d caller %d: got %v, want ErrClosed", trial, j, r.err)
				}
				if d := r.at.Sub(t0); d > maxLat {
					maxLat = d
				}
			}
			if err := <-closeDone; err != nil {
				t.Fatalf("trial %d: Close: %v", trial, err)
			}
			latencies = append(latencies, maxLat)
		}
		med := medianDuration(latencies)
		t.Logf("Exp2 WithMaxUncollected unblock latencies: %v (median %v)", latencies, med)
		if med >= closeUnblockLimit {
			t.Fatalf("Exp2 median unblock latency = %v, want < %v", med, closeUnblockLimit)
		}
	})

	t.Run("Exp3_ParkedWaitAndWaitBuffer", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			viaBuffer bool
			large     bool
		}{
			{name: "Wait_inline", viaBuffer: false, large: false},
			{name: "WaitBuffer_inline", viaBuffer: true, large: false},
			{name: "Wait_large", viaBuffer: false, large: true},
			{name: "WaitBuffer_large", viaBuffer: true, large: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var latencies []time.Duration
				for trial := range trials {
					h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
					if err != nil {
						t.Fatalf("trial %d: Open: %v", trial, err)
					}
					live := context.Background()
					var ticket uint64
					var inBuf *Buffer
					if tc.large {
						inBuf, err = h.NewBuffer(8192)
						if err != nil {
							_ = h.Close()
							t.Fatalf("trial %d: NewBuffer: %v", trial, err)
						}
						b := inBuf.Bytes()
						b[0] = 9
						b[1] = 30
						b[2] = 0
						ticket, err = h.Submit(live, inBuf)
					} else {
						ticket, err = h.Submit(live, []byte{9, 30})
					}
					if err != nil {
						if inBuf != nil {
							_ = inBuf.Free()
						}
						_ = h.Close()
						t.Fatalf("trial %d: Submit: %v", trial, err)
					}

					type result struct {
						err error
						at  time.Time
					}
					resCh := make(chan result, 1)
					go func() {
						var err error
						if tc.viaBuffer {
							var buf *Buffer
							buf, err = h.WaitBuffer(live, ticket)
							if buf != nil {
								_ = buf.Free()
							}
						} else {
							_, err = h.Wait(live, ticket)
						}
						resCh <- result{err: err, at: time.Now()}
					}()
					parkDeadline := time.Now().Add(5 * time.Second)
					for !waiterParked(h.state, ticket) {
						if time.Now().After(parkDeadline) {
							if inBuf != nil {
								_ = inBuf.Free()
							}
							_ = h.Close()
							t.Fatalf("trial %d: waiter did not park", trial)
						}
						runtime.Gosched()
					}

					closeDone := make(chan error, 1)
					t0 := time.Now()
					go func() { closeDone <- h.Close() }()

					r := <-resCh
					closeErr := <-closeDone
					if inBuf != nil {
						_ = inBuf.Free()
					}
					if closeErr != nil {
						t.Fatalf("trial %d: Close: %v", trial, closeErr)
					}
					if r.err == nil {
						t.Fatalf("trial %d: got nil error during Close, want ErrClosed", trial)
					}
					if !errors.Is(r.err, ErrClosed) {
						t.Fatalf("trial %d: got %v, want ErrClosed", trial, r.err)
					}
					latencies = append(latencies, r.at.Sub(t0))
				}
				med := medianDuration(latencies)
				t.Logf("Exp3 %s unblock latencies: %v (median %v)", tc.name, latencies, med)
				if med >= closeUnblockLimit {
					t.Fatalf("Exp3 %s median unblock latency = %v, want < %v", tc.name, med, closeUnblockLimit)
				}
			})
		}
	})

	t.Run("Exp4_CancelThenDiscardMatchesCancelledWait", func(t *testing.T) {
		var waitLatencies, discardLatencies []time.Duration
		for trial := range trials {
			// Measure cancelled Wait permit release on 300 ms cooperative mode 5 job.
			h1, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("trial %d: Open h1: %v", trial, err)
			}
			live := context.Background()
			tk1, err := h1.Submit(live, []byte{5, 30})
			if err != nil {
				_ = h1.Close()
				t.Fatalf("trial %d: Submit h1: %v", trial, err)
			}
			canceledCtx, cancel := context.WithCancel(live)
			cancel()
			t0 := time.Now()
			_, _ = h1.Wait(canceledCtx, tk1)
			if _, err := h1.Call(live, []byte{0, 1}); err != nil {
				_ = h1.Close()
				t.Fatalf("trial %d: follow-up Call h1: %v", trial, err)
			}
			waitLatencies = append(waitLatencies, time.Since(t0))
			_ = h1.Close()

			// Measure Cancel then Discard permit release on 300 ms cooperative mode 5 job.
			h2, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("trial %d: Open h2: %v", trial, err)
			}
			tk2, err := h2.Submit(live, []byte{5, 30})
			if err != nil {
				_ = h2.Close()
				t.Fatalf("trial %d: Submit h2: %v", trial, err)
			}
			t1 := time.Now()
			if err := h2.Cancel(tk2); err != nil {
				_ = h2.Close()
				t.Fatalf("trial %d: Cancel: %v", trial, err)
			}
			if err := h2.Discard(tk2); err != nil {
				_ = h2.Close()
				t.Fatalf("trial %d: Discard: %v", trial, err)
			}
			if _, err := h2.Call(live, []byte{0, 1}); err != nil {
				_ = h2.Close()
				t.Fatalf("trial %d: follow-up Call h2: %v", trial, err)
			}
			discardLatencies = append(discardLatencies, time.Since(t1))
			_ = h2.Close()
		}
		waitMed := medianDuration(waitLatencies)
		discardMed := medianDuration(discardLatencies)
		t.Logf("Exp4 cancelled Wait: %v (median %v); Cancel then Discard: %v (median %v)",
			waitLatencies, waitMed, discardLatencies, discardMed)
		if discardMed >= 100*time.Millisecond {
			t.Fatalf("Exp4 Cancel then Discard median permit release = %v, want << 300ms", discardMed)
		}
		// Allow 2x of cancelled Wait median (with a 15ms floor for mode 5's 10ms sleep quantum).
		limit := max(2*waitMed, 15*time.Millisecond)
		if discardMed > limit {
			t.Fatalf("Exp4 Cancel then Discard median (%v) exceeded 2x cancelled Wait (%v, limit %v)",
				discardMed, waitMed, limit)
		}
	})
}

// Discard drops the result and nothing else: a cooperative job, which would stop
// within 10 ms of a cancel, still runs its full 300 ms and keeps its permit
// until then (I4). A sleep never ends early, so load can only lengthen it.
func TestDiscard_DoesNotCancelACooperativeJob(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := context.Background()
	start := time.Now()
	ticket, err := h.Submit(ctx, []byte{5, 30})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Discard(ticket); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	// Needs the only permit, so it returns once the discarded job has stopped.
	if _, err := h.Call(ctx, []byte{0, 1}); err != nil {
		t.Fatalf("follow-up Call: %v", err)
	}
	if ran := time.Since(start); ran < 290*time.Millisecond {
		t.Fatalf("the discarded job stopped after %v, want its full 300ms: Discard cancelled it", ran)
	}
}

func TestCancel_StopsCooperativeJobEarly(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	// Mode 5, 2.55 s cooperative sleep loop.
	start := time.Now()
	ticket, err := h.Submit(ctx, []byte{5, 255})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Cancel(ticket); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, err = h.Wait(ctx, ticket)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait after Cancel = %v, want errors.Is(err, context.Canceled)", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("Cancel took %v to stop cooperative 2.55s job, want < 500ms", elapsed)
	}
}

func TestCancel_AlreadyCompletedReturnsNilAndKeepsResult(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	ticket, err := h.Submit(ctx, []byte{0, 42})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	discardTestWait(t, h.state, "ticket completion", func() bool {
		_, done := h.state.completed[ticket]
		return done
	})

	if err := h.Cancel(ticket); err != nil {
		t.Fatalf("Cancel on completed ticket = %v, want nil", err)
	}
	out, err := h.Wait(ctx, ticket)
	if err != nil {
		t.Fatalf("Wait after Cancel on completed ticket = %v, want nil", err)
	}
	if len(out) != 2 || out[0] != 0 || out[1] != 42 {
		t.Fatalf("Wait returned %v, want [0 42]", out)
	}
}

func TestCancel_UnknownAndAbandonedTickets(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if err := h.Cancel(1 << 62); !errors.Is(err, ErrUnknownTicket) {
		t.Fatalf("Cancel(unknown) = %v, want ErrUnknownTicket", err)
	}

	ctx := context.Background()
	ticket, err := h.Submit(ctx, []byte{9, 20}) // 200 ms non-cooperative
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Discard(ticket); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if err := h.Cancel(ticket); !errors.Is(err, ErrUnknownTicket) {
		t.Fatalf("Cancel(abandoned) = %v, want ErrUnknownTicket", err)
	}
}

func TestCancel_ClosedAndNilHandle(t *testing.T) {
	var nilHandle *Handle
	if err := nilHandle.Cancel(1); !errors.Is(err, ErrNilHandle) {
		t.Fatalf("nil.Cancel = %v, want ErrNilHandle", err)
	}

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Cancel(1); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed.Cancel = %v, want ErrClosed", err)
	}
}

func TestCloseContext_ReturnsCtxErrPromptlyOnNonCooperativeJob(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	live := context.Background()
	// 2 s non-cooperative mode 9 job. Closing cancels a job that is still
	// queued, and teardown then finishes at once, so let the worker start it.
	if _, err := h.Submit(live, []byte{9, 200}); err != nil {
		_ = h.Close()
		t.Fatalf("Submit: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	ctx, cancel := context.WithTimeout(live, 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = h.CloseContext(ctx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseContext = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("CloseContext took %v, want ~25ms (well below the 2s job)", elapsed)
	}

	// Wait for background teardown to complete so no goroutines linger.
	if err := h.Close(); err != nil {
		t.Fatalf("subsequent Close after CloseContext: %v", err)
	}
}

// A finished teardown is reported as finished even to an expired context. With
// both channels ready a single select answered at random.
func TestCloseContext_FinishedTeardownBeatsAnExpiredContext(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 200 {
		if err := h.CloseContext(ctx); err != nil {
			t.Fatalf("call %d: CloseContext on a closed handle = %v, want nil", i, err)
		}
	}
}

func TestCloseContext_ReturnsNilWhenWorkersExitBeforeCtx(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	live := context.Background()
	if _, err := h.Submit(live, []byte{5, 255}); err != nil {
		_ = h.Close()
		t.Fatalf("Submit: %v", err)
	}

	ctx, cancel := context.WithTimeout(live, 5*time.Second)
	defer cancel()
	if err := h.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext = %v, want nil", err)
	}
}

func TestCloseContext_NilContextAndNilHandle(t *testing.T) {
	var nilHandle *Handle
	if err := nilHandle.CloseContext(context.Background()); !errors.Is(err, ErrNilHandle) {
		t.Fatalf("nil.CloseContext = %v, want ErrNilHandle", err)
	}

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	//lint:ignore SA1012 a nil context is the input under test
	if err := h.CloseContext(nil); !errors.Is(err, ErrNilContext) {
		t.Fatalf("CloseContext(nil) = %v, want ErrNilContext", err)
	}
}

func TestCloseContext_ConcurrentCloseAndCloseContext(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	live := context.Background()
	if _, err := h.Submit(live, []byte{9, 10}); err != nil {
		_ = h.Close()
		t.Fatalf("Submit: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(live, 5*time.Second)
			defer cancel()
			errs <- h.CloseContext(ctx)
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- h.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent close returned %v, want nil", err)
		}
	}
}
