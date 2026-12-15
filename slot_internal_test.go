package gusset

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestCallSlot_FastPathAndBufferRoundTrips(t *testing.T) {
	h, err := Open(WithPoolSize(4), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if i%4 == 0 {
					// Large zero-copy CallBuffer (> 4 KiB)
					in, err := h.NewBuffer(8192)
					if err != nil {
						errs <- err
						return
					}
					b := in.Bytes()
					b[0] = 0
					for j := 1; j < len(b); j++ {
						b[j] = byte(g + i + j)
					}
					out, err := h.CallBuffer(ctx, in)
					if err != nil {
						_ = in.Free()
						errs <- err
						return
					}
					if !bytes.Equal(out.Bytes(), in.Bytes()) {
						_ = out.Free()
						_ = in.Free()
						errs <- errors.New("CallBuffer output mismatch")
						return
					}
					_ = out.Free()
					_ = in.Free()
					continue
				}
				in := []byte{0, byte(g), byte(i), byte(g ^ i)}
				out, err := h.Call(ctx, in)
				if err != nil {
					errs <- err
					return
				}
				if !bytes.Equal(out, in) {
					errs <- errors.New("Call output mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	s := h.state
	if n := s.inFlightPermits(); n != 0 {
		t.Fatalf("inFlightPermits=%d, want 0", n)
	}
	if n := s.uncollectedCount.Load(); n != 0 {
		t.Fatalf("uncollectedCount=%d, want 0", n)
	}
	if n := s.slotOverflow.Load(); n != 0 {
		t.Fatalf("slotOverflow=%d, want 0", n)
	}
	for i := range s.slots {
		if st := s.slots[i].state.Load(); st != slotIdle {
			t.Fatalf("slot %d state=%d, want slotIdle", i, st)
		}
		if tk := s.slots[i].ticket.Load(); tk != 0 {
			t.Fatalf("slot %d ticket=%d, want 0", i, tk)
		}
	}
}

func TestCallSlot_AbandonReclaimsPermitAndFreesLargeTake(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	baseLive := Stats().LiveBytes

	// Mode 9: sleep 100 ms (10 * 10ms) non-cooperatively, then echo input[2:] (> 4 KiB).
	in, err := h.NewBuffer(16 << 10)
	if err != nil {
		t.Fatal(err)
	}
	b := in.Bytes()
	b[0], b[1], b[2] = 9, 10, 0
	for i := 3; i < len(b); i++ {
		b[i] = byte(i)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	_, err = h.CallBuffer(ctx, in)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		_ = in.Free()
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// Permit must stay held while the non-cooperative worker runs (I4), then
	// return once deliver reclaims the abandoned slot.
	deadline := time.Now().Add(2 * time.Second)
	for h.state.inFlightPermits() != 0 {
		if time.Now().After(deadline) {
			_ = in.Free()
			t.Fatalf("abandoned slot permit not reclaimed within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = in.Free()

	// Next Call must succeed cleanly on the reclaimed slot.
	out, err := h.Call(context.Background(), []byte{0, 42})
	if err != nil || !bytes.Equal(out, []byte{0, 42}) {
		t.Fatalf("Call after abandon: %v, %v", out, err)
	}

	if live := Stats().LiveBytes; live > baseLive {
		t.Fatalf("Rust live bytes %d > baseline %d: abandoned take buffer leaked", live, baseLive)
	}
}

func TestCallSlot_DrainExitPublishesDrainExitedBeforeWakingSlot(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	done := make(chan error, 1)
	go func() {
		// Mode 9: sleep 500 ms non-cooperatively.
		_, err := h.Call(context.Background(), []byte{9, 50, 0})
		done <- err
	}()

	// Wait until the call is in flight on slot 0.
	deadline := time.Now().Add(2 * time.Second)
	for h.state.slots[0].state.Load() != slotWaiting {
		if time.Now().After(deadline) {
			t.Fatal("call did not enter slotWaiting")
		}
		time.Sleep(time.Millisecond)
	}

	// Force drainPipe to exit with a read error while the handle is still open.
	_ = h.state.pipe.SetReadDeadline(time.Now())

	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("expected ErrClosed on drain exit, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Call did not wake on drain exit")
	}

	if !h.state.drainExited.Load() {
		t.Fatal("drainExited was not published before waking synchronous slot waiter")
	}
	if _, err := h.Call(context.Background(), []byte{0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("subsequent Call after drain exit: want ErrClosed, got %v", err)
	}
}

func TestCallSlot_OverflowHintCollision(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	s := h.state
	stride := s.slotHintMask + 1
	t1 := uint64(5)
	t2 := uint64(5) + stride // collides with t1 in slotHint

	s.slots[0].ticket.Store(t1)
	s.registerSlotHint(t1, 0)
	s.slots[1].ticket.Store(t2)
	s.registerSlotHint(t2, 1)

	if s.slotOverflow.Load() != 1 {
		t.Fatalf("slotOverflow=%d, want 1", s.slotOverflow.Load())
	}
	if got := s.findSlot(t1); got != 0 {
		t.Fatalf("findSlot(t1)=%d, want 0", got)
	}
	if got := s.findSlot(t2); got != 1 {
		t.Fatalf("findSlot(t2)=%d, want 1", got)
	}

	s.unregisterSlotHint(t1, 0)
	s.slots[0].ticket.Store(0)
	if got := s.findSlot(t2); got != 1 {
		t.Fatalf("findSlot(t2) after t1 unregistered=%d, want 1", got)
	}

	s.unregisterSlotHint(t2, 1)
	s.slots[1].ticket.Store(0)
	if s.slotOverflow.Load() != 0 {
		t.Fatalf("slotOverflow=%d, want 0", s.slotOverflow.Load())
	}
}

func TestCallSlot_RespectsMaxUncollectedCeiling(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithMaxUncollected(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	tk1, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	tk2, err := h.Submit(ctx, []byte{0, 2})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for both async results to land in completed.
	deadline := time.Now().Add(2 * time.Second)
	for h.state.uncollectedCount.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("uncollected results did not land")
		}
		time.Sleep(time.Millisecond)
	}

	shortCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = h.Call(shortCtx, []byte{0, 3})
	cancel()
	if !errors.Is(err, ErrTooManyUncollected) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call at uncollected ceiling: got %v, want ErrTooManyUncollected+DeadlineExceeded", err)
	}

	if err := h.Discard(tk1); err != nil {
		t.Fatal(err)
	}
	out, err := h.Call(ctx, []byte{0, 3})
	if err != nil || !bytes.Equal(out, []byte{0, 3}) {
		t.Fatalf("Call after Discard: %v, %v", out, err)
	}
	if _, err := h.Wait(ctx, tk2); err != nil {
		t.Fatal(err)
	}
}
