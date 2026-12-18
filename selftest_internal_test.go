package gusset

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSelfTest_SucceedsAndLeavesConcurrentHandleHealthy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Warm call before SelfTest.
	payload := []byte{0, 1, 2, 3, 4}
	out, err := h.Call(ctx, payload)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("pre-SelfTest Call: got (%x, %v), want (%x, nil)", out, err, payload)
	}

	// Run concurrent calls on the open handle while SelfTest executes.
	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				got, callErr := h.Call(ctx, payload)
				if callErr != nil {
					errCh <- callErr
					return
				}
				if !bytes.Equal(got, payload) {
					errCh <- errors.New("payload echo mismatch")
					return
				}
			}
		}()
	}

	for i := range 3 {
		if err := SelfTest(ctx); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("SelfTest iteration %d failed: %v", i, err)
		}
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)
	for callErr := range errCh {
		t.Fatalf("concurrent adopter handle call failed during SelfTest: %v", callErr)
	}

	// Post-SelfTest call on the same handle must still succeed.
	out, err = h.Call(ctx, payload)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("post-SelfTest Call: got (%x, %v), want (%x, nil)", out, err, payload)
	}
}

func TestSelfTest_RejectsNilContext(t *testing.T) {
	var nilCtx context.Context
	if err := SelfTest(nilCtx); !errors.Is(err, ErrNilContext) {
		t.Fatalf("SelfTest(nil) = %v, want ErrNilContext", err)
	}
}

func TestSelfTest_RespectsContextCancellationAndDeadline(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SelfTest(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("SelfTest(canceled) = %v, want context.Canceled", err)
	}

	expiredCtx, expireCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expireCancel()
	if err := SelfTest(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SelfTest(expired) = %v, want context.DeadlineExceeded", err)
	}
}

func TestSelfTest_RequiresVerifiedABI(t *testing.T) {
	saved := abiAtInit.verified
	abiAtInit.verified = false
	defer func() { abiAtInit.verified = saved }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := SelfTest(ctx); err == nil {
		t.Fatal("SelfTest succeeded when abiAtInit.verified was false")
	}
}

func TestSelfTest_IgnoresOpcodeInContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = ContextWithOpcode(ctx, 0x1234)
	if err := SelfTest(ctx); err != nil {
		t.Fatalf("SelfTest with nonzero opcode in context failed: %v", err)
	}
}
