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
			for i := 0; i < 50; i++ {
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
			for g := 0; g < goroutines; g++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for i := 0; i < callsPerG; i++ {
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
