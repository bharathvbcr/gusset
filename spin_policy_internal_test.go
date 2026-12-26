package gusset

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func TestSpinPolicy_InvalidRejectedWithErrBadArg(t *testing.T) {
	for _, bad := range []SpinPolicy{SpinPolicy(3), SpinPolicy(99), SpinPolicy(255)} {
		h, err := Open(WithSpinPolicy(bad), WithDiagnosticEngine())
		if h != nil {
			_ = h.Close()
			t.Fatalf("Open(WithSpinPolicy(%d)) returned non-nil handle", bad)
		}
		if !errors.Is(err, ErrBadArg) {
			t.Fatalf("Open(WithSpinPolicy(%d)) err = %v, want ErrBadArg", bad, err)
		}
	}

	// A later valid WithSpinPolicy clears an earlier invalid one.
	h, err := Open(WithSpinPolicy(SpinPolicy(99)), WithSpinPolicy(SpinLowCPU), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open with valid override failed: %v", err)
	}
	defer h.Close()
	if h.state.spinPolicy != SpinLowCPU {
		t.Fatalf("spinPolicy = %d, want SpinLowCPU (%d)", h.state.spinPolicy, SpinLowCPU)
	}
}

func TestSpinPolicy_PollResultDisabledUnderLowCPU(t *testing.T) {
	s := &handleState{
		sem:        make(chan struct{}, 4),
		spinPolicy: SpinLowCPU,
	}
	s.sem <- struct{}{}
	s.quietProcs.Store(true)

	ch := make(chan callResult, 1)
	start := time.Now()
	if _, ok := s.pollResult(context.Background(), ch); ok {
		t.Fatal("pollResult returned ok=true on empty channel under SpinLowCPU")
	}
	if elapsed := time.Since(start); elapsed >= waiterSpin/2 {
		t.Fatalf("pollResult spent %v under SpinLowCPU; expected immediate return", elapsed)
	}
}

func TestSpinPolicy_TicketReaderNoSpinBudgetIsZero(t *testing.T) {
	tr := &ticketReader{
		noSpin:   true,
		inFlight: func() bool { return true },
	}
	if got := tr.spinBudget(); got != 0 {
		t.Fatalf("spinBudget() = %v with noSpin=true, want 0", got)
	}
}

func TestSpinPolicy_AllPoliciesDeliverSerialAndConcurrent(t *testing.T) {
	policies := []struct {
		name   string
		policy SpinPolicy
	}{
		{"SpinBalanced", SpinBalanced},
		{"SpinLowCPU", SpinLowCPU},
		{"SpinLowLatency", SpinLowLatency},
	}

	for _, tc := range policies {
		t.Run(tc.name, func(t *testing.T) {
			h, err := Open(
				WithPoolSize(4),
				WithSpinPolicy(tc.policy),
				WithDiagnosticEngine(),
			)
			if err != nil {
				t.Fatalf("Open(%s) failed: %v", tc.name, err)
			}
			defer h.Close()

			ctx := context.Background()
			// Serial calls with idle gaps so workers cross park/wake boundaries.
			for i := range 50 {
				in := []byte{0, byte(i), byte(i >> 1)}
				out, err := h.Call(ctx, in)
				if err != nil {
					t.Fatalf("serial Call %d failed: %v", i, err)
				}
				if string(out) != string(in) {
					t.Fatalf("serial Call %d = %x, want %x", i, out, in)
				}
				if i%10 == 0 {
					time.Sleep(150 * time.Microsecond)
				}
			}

			// Concurrent calls under -race to verify zero deadlocks or missed wakeups.
			const goroutines = 8
			const callsPerG = 40
			var wg sync.WaitGroup
			for g := range goroutines {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for i := range callsPerG {
						in := []byte{0, byte(id), byte(i)}
						out, err := h.Call(ctx, in)
						if err != nil {
							t.Errorf("concurrent Call(%d,%d) failed: %v", id, i, err)
							return
						}
						if string(out) != string(in) {
							t.Errorf("concurrent Call(%d,%d) = %x, want %x", id, i, out, in)
							return
						}
					}
				}(g)
			}
			wg.Wait()
		})
	}
}

func TestSpinPolicy_FFIOpenFlagNoSpinCompatibility(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	wfd, err := syscall.Dup(int(w.Fd()))
	if err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	_ = w.Close()

	// Oversized pool with OpenFlagNoSpin set must still be refused as ErrBadArg.
	if _, err := ffi.HandleOpen((MaxPoolSize+1)|ffi.OpenFlagNoSpin, wfd); !errors.Is(err, ErrBadArg) {
		_ = syscall.Close(wfd)
		t.Fatalf("HandleOpen((MaxPoolSize+1)|OpenFlagNoSpin) err = %v, want ErrBadArg", err)
	}

	// Valid pool with OpenFlagNoSpin opens and closes cleanly.
	ptr, err := ffi.HandleOpen(2|ffi.OpenFlagNoSpin, wfd)
	if err != nil {
		_ = syscall.Close(wfd)
		t.Fatalf("HandleOpen(2|OpenFlagNoSpin) failed: %v", err)
	}
	if err := ffi.HandleClose(ptr); err != nil {
		t.Fatalf("HandleClose failed: %v", err)
	}
}

// A waiter that parks is counted in every state the reader polls quietly in,
// so the delivery that readies it makes the reader yield. SpinLowLatency polls
// quietly with two calls in flight, the other policies with one.
func TestSpinPolicy_ParkedWaitersCountedWhereReaderPolls(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   SpinPolicy
		inFlight int
		counted  bool
	}{
		{"SpinBalanced/1", SpinBalanced, 1, true},
		{"SpinBalanced/2", SpinBalanced, 2, false},
		{"SpinLowLatency/1", SpinLowLatency, 1, true},
		{"SpinLowLatency/2", SpinLowLatency, 2, true},
		{"SpinLowLatency/3", SpinLowLatency, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No drainPipe runs here: the test delivers, so nothing completes
			// before every waiter has parked.
			s := &handleState{
				sem:        make(chan struct{}, 4),
				closing:    make(chan struct{}),
				spinPolicy: tc.policy,
				semTickets: make(map[uint64]struct{}),
				pending:    make(map[uint64]chan callResult),
				completed:  make(map[uint64]callResult),
				abandoned:  make(map[uint64]struct{}),
				takeIDs:    make(map[uint64]uint64),
			}
			for i := range tc.inFlight {
				s.sem <- struct{}{}
				s.semTickets[uint64(i+1)] = struct{}{}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, tc.inFlight)
			for i := range tc.inFlight {
				go func() {
					_, _, err := s.waitInternal(ctx, uint64(i+1))
					done <- err
				}()
			}

			var want int32
			if tc.counted {
				want = int32(tc.inFlight)
			}
			ready := func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return len(s.pending) == tc.inFlight && s.parkedWaiters.Load() == want
			}
			for !ready() {
				if ctx.Err() != nil {
					t.Fatalf("parkedWaiters = %d with %d waiters parked, want %d",
						s.parkedWaiters.Load(), tc.inFlight, want)
				}
				time.Sleep(100 * time.Microsecond)
			}
			// A lone waiter may wake and uncount itself before deliver reads
			// the counter; with two, the other one is still parked.
			got := s.deliver(1, callResult{}, 0, slotTelemetry{}, false)
			if got != tc.counted && (got || tc.inFlight > 1) {
				t.Errorf("deliver readied = %v with %d in flight, want %v", got, tc.inFlight, tc.counted)
			}
			for i := 1; i < tc.inFlight; i++ {
				s.deliver(uint64(i+1), callResult{}, 0, slotTelemetry{}, false)
			}
			for range tc.inFlight {
				if err := <-done; err != nil {
					t.Fatalf("waitInternal: %v", err)
				}
			}
			if got := s.parkedWaiters.Load(); got != 0 {
				t.Fatalf("parkedWaiters = %d after every waiter returned, want 0", got)
			}
		})
	}
}
