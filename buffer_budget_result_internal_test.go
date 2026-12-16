package gusset

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestBufferBudget_ChargesResultBuffersAndReturnsToZero(t *testing.T) {
	const (
		budget  = 256 << 10 // 256 KiB
		bufSize = 64 << 10  // 64 KiB (> 4 KiB inline threshold -> Rust-backed)
	)
	h, err := Open(
		WithPoolSize(2),
		WithBufferBudget(budget),
		WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	inBytes := in.Bytes()
	inBytes[0] = 0 // diagnostic mode 0: echo

	if got := h.state.bufBytes.Load(); got != bufSize {
		t.Fatalf("bufBytes after NewBuffer = %d, want %d", got, bufSize)
	}

	ctx := context.Background()
	out1, err := h.CallBuffer(ctx, in)
	if err != nil {
		t.Fatalf("CallBuffer failed: %v", err)
	}
	if out1.ID() == 0 {
		t.Fatalf("expected Rust-backed result buffer (ID != 0) for %d-byte output", bufSize)
	}
	if got := h.state.bufBytes.Load(); got != 2*bufSize {
		t.Fatalf("bufBytes after CallBuffer = %d, want %d", got, 2*bufSize)
	}

	ticket, err := h.Submit(ctx, in)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	out2, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer failed: %v", err)
	}
	if out2.ID() == 0 {
		t.Fatalf("expected Rust-backed result buffer (ID != 0) for WaitBuffer %d-byte output", bufSize)
	}
	if got := h.state.bufBytes.Load(); got != 3*bufSize {
		t.Fatalf("bufBytes after WaitBuffer = %d, want %d", got, 3*bufSize)
	}

	// Freeing twice must be idempotent and never double-release bufBytes.
	if err := out1.Free(); err != nil {
		t.Fatalf("out1.Free failed: %v", err)
	}
	if err := out1.Free(); err != nil {
		t.Fatalf("second out1.Free failed: %v", err)
	}
	if got := h.state.bufBytes.Load(); got != 2*bufSize {
		t.Fatalf("bufBytes after double out1.Free = %d, want %d", got, 2*bufSize)
	}

	if err := out2.Free(); err != nil {
		t.Fatalf("out2.Free failed: %v", err)
	}
	if err := in.Free(); err != nil {
		t.Fatalf("in.Free failed: %v", err)
	}
	if got := h.state.bufBytes.Load(); got != 0 {
		t.Fatalf("bufBytes after freeing all buffers = %d, want 0", got)
	}
}

func TestBufferBudget_NeverDiscardsCompletedResultOnOvershoot(t *testing.T) {
	const (
		budget  = 96 << 10 // 96 KiB
		bufSize = 64 << 10 // 64 KiB
	)
	h, err := Open(
		WithPoolSize(2),
		WithBufferBudget(budget),
		WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer in.Free()
	in.Bytes()[0] = 0 // echo

	// 64 KiB input + 64 KiB output = 128 KiB > 96 KiB budget.
	// Completed work must still be returned, not discarded.
	out, err := h.CallBuffer(context.Background(), in)
	if err != nil {
		t.Fatalf("CallBuffer failed on soft overshoot: %v", err)
	}
	if len(out.Bytes()) != bufSize {
		t.Fatalf("CallBuffer result len = %d, want %d", len(out.Bytes()), bufSize)
	}
	if got := h.state.bufBytes.Load(); got != 2*bufSize {
		t.Fatalf("bufBytes after overshoot = %d, want %d", got, 2*bufSize)
	}

	// NewBuffer must be refused immediately with ErrBufferBudget.
	if b, err := h.NewBuffer(1); !errors.Is(err, ErrBufferBudget) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("NewBuffer while over budget: got err=%v, want ErrBufferBudget", err)
	}

	// CallBuffer must block on budget backpressure and return ErrBufferBudget + DeadlineExceeded.
	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if b, err := h.CallBuffer(shortCtx, in); !errors.Is(err, ErrBufferBudget) || !errors.Is(err, context.DeadlineExceeded) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("CallBuffer while over budget: got err=%v, want ErrBufferBudget + DeadlineExceeded", err)
	}

	// Freeing out drops bufBytes below budget; CallBuffer must succeed again.
	if err := out.Free(); err != nil {
		t.Fatalf("out.Free failed: %v", err)
	}
	out2, err := h.CallBuffer(context.Background(), in)
	if err != nil {
		t.Fatalf("CallBuffer after Free failed: %v", err)
	}
	_ = out2.Free()
}

func TestBufferBudget_BackpressureBeforeSemaphoreDoesNotStarvePool(t *testing.T) {
	const budget = 64 << 10
	h, err := Open(
		WithPoolSize(1),
		WithBufferBudget(budget),
		WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	// Fill the budget completely.
	held, err := h.NewBuffer(budget)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}

	const waiters = 3
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticket, err := h.Submit(ctx, []byte{0})
			if err != nil {
				errs <- err
				return
			}
			_, err = h.Wait(ctx, ticket)
			errs <- err
		}()
	}

	// Give waiters time to park on budget backpressure.
	time.Sleep(30 * time.Millisecond)

	// Parked submitters must NOT hold pool semaphore permits.
	if used := len(h.state.sem); used != 0 {
		t.Fatalf("parked submitters hold %d semaphore permits, want 0", used)
	}

	// Release the budget; all waiters must unblock and complete.
	if err := held.Free(); err != nil {
		t.Fatalf("held.Free failed: %v", err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("waiter failed after budget release: %v", err)
		}
	}
}

func callBufferAndForget(h *Handle, ctx context.Context, in *Buffer) error {
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return err
	}
	_ = len(out.Bytes())
	return nil
}

func TestBufferBudget_GCAssistReclaimsForgottenResultBuffers(t *testing.T) {
	const (
		budget  = 256 << 10 // 256 KiB
		bufSize = 64 << 10  // 64 KiB
	)
	h, err := Open(
		WithPoolSize(2),
		WithBufferBudget(budget),
		WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	in.Bytes()[0] = 0 // echo

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 12 x 64 KiB = 768 KiB > 256 KiB budget; must succeed via GC assist + AddCleanup.
	for i := 0; i < 12; i++ {
		if err := callBufferAndForget(h, ctx, in); err != nil {
			t.Fatalf("iteration %d failed: %v", i, err)
		}
	}

	if err := in.Free(); err != nil {
		t.Fatalf("in.Free failed: %v", err)
	}

	// After GC settles, bufBytes must return to 0.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.state.bufBytes.Load() == 0 {
			return
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("bufBytes did not return to 0 after GC: got %d", h.state.bufBytes.Load())
}
