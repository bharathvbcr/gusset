package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestPitfall_ScopedBufferReadWriteRacingClose exercises concurrent Buffer.Read
// and Buffer.Write racing Handle.Close under -race and GOGC=1.
//
// Buffer.Bytes released cgoMu and b.mu before returning a raw Rust slice, so a
// concurrent Handle.Close could free the backing memory mid-read/write unless
// adopters maintained a process-global RWMutex. Scoped Read/Write hold
// cgoMu.RLock and b.mu across the callback and keep the *Buffer alive.
func TestPitfall_ScopedBufferReadWriteRacingClose(t *testing.T) {
	for iter := range 20 {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("iter %d: Open failed: %v", iter, err)
		}

		const bufSize = 8192
		buf, err := h.NewBuffer(bufSize)
		if err != nil {
			_ = h.Close()
			t.Fatalf("iter %d: NewBuffer failed: %v", iter, err)
		}

		if err := buf.Write(func(dst []byte) error {
			for i := range dst {
				dst[i] = byte(i ^ iter)
			}
			return nil
		}); err != nil {
			_ = buf.Free()
			_ = h.Close()
			t.Fatalf("iter %d: initial Write failed: %v", iter, err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})

		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := range 50 {
					var err error
					if id%2 == 0 {
						err = buf.Read(func(src []byte) error {
							if len(src) != bufSize {
								t.Errorf("Read got len %d, want %d", len(src), bufSize)
							}
							var sum byte
							for j := 0; j < len(src); j += 64 {
								sum ^= src[j]
							}
							_ = sum
							return nil
						})
					} else {
						err = buf.Write(func(dst []byte) error {
							if len(dst) != bufSize {
								t.Errorf("Write got len %d, want %d", len(dst), bufSize)
							}
							for j := 0; j < len(dst); j += 64 {
								dst[j] = byte(id + i)
							}
							return nil
						})
					}
					if err != nil {
						if !errors.Is(err, gusset.ErrClosed) {
							t.Errorf("iter %d goroutine %d: unexpected error %v", iter, id, err)
						}
						return
					}
					runtime.Gosched()
				}
			}(g)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			runtime.Gosched()
			if err := h.Close(); err != nil {
				t.Errorf("iter %d: Close failed: %v", iter, err)
			}
		}()

		close(start)
		wg.Wait()

		// After Close, both Read and Write must fail with ErrClosed without invoking fn.
		called := false
		if err := buf.Read(func([]byte) error { called = true; return nil }); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("iter %d: Read after Close = %v, want ErrClosed", iter, err)
		}
		if err := buf.Write(func([]byte) error { called = true; return nil }); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("iter %d: Write after Close = %v, want ErrClosed", iter, err)
		}
		if called {
			t.Fatalf("iter %d: callback invoked after Close", iter)
		}
		_ = buf.Free()
	}
}

// TestPitfall_ScopedBufferEdgeCases checks nil receiver, nil callback, freed
// buffer, callback error propagation, and Go-heap (id == 0) buffer views.
func TestPitfall_ScopedBufferEdgeCases(t *testing.T) {
	var nilBuf *gusset.Buffer
	if err := nilBuf.Read(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil Buffer.Read = %v, want ErrNilBuffer", err)
	}
	if err := nilBuf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil Buffer.Write = %v, want ErrNilBuffer", err)
	}

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}

	if err := buf.Read(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Read(nil) = %v, want ErrBadArg", err)
	}
	if err := buf.Write(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Write(nil) = %v, want ErrBadArg", err)
	}

	sentinel := errors.New("callback boom")
	if err := buf.Write(func([]byte) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("Write error propagation = %v, want %v", err, sentinel)
	}
	if err := buf.Read(func([]byte) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("Read error propagation = %v, want %v", err, sentinel)
	}

	// Go-heap result buffer (ID() == 0).
	ctx := context.Background()
	ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	heapBuf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer failed: %v", err)
	}
	if heapBuf.ID() != 0 {
		t.Fatalf("expected id-0 Go-heap buffer, got id %d", heapBuf.ID())
	}
	var got []byte
	if err := heapBuf.Read(func(src []byte) error {
		got = append([]byte(nil), src...)
		return nil
	}); err != nil {
		t.Fatalf("heapBuf.Read failed: %v", err)
	}
	if !bytes.Equal(got, []byte{0, 1, 2, 3}) {
		t.Fatalf("heapBuf.Read got %v, want [0 1 2 3]", got)
	}
	if err := heapBuf.Free(); err != nil {
		t.Fatalf("heapBuf.Free failed: %v", err)
	}
	if err := heapBuf.Read(func([]byte) error { return nil }); err == nil {
		t.Fatal("heapBuf.Read after Free must fail")
	}

	if err := buf.Free(); err != nil {
		t.Fatalf("buf.Free failed: %v", err)
	}
	if err := buf.Read(func([]byte) error { return nil }); err == nil {
		t.Fatal("buf.Read after Free must fail")
	}
	if err := buf.Write(func([]byte) error { return nil }); err == nil {
		t.Fatal("buf.Write after Free must fail")
	}
}

// TestPitfall_BufferWriteInFlightReturnsErrBufferInFlight verifies that writing
// to a *Buffer while a job submitted with it is in flight returns
// ErrBufferInFlight, while Buffer.Read remains allowed and Buffer.Write
// succeeds again once all in-flight jobs finish.
func TestPitfall_BufferWriteInFlightReturnsErrBufferInFlight(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()

	// Mode 9 sleeps 150ms without checking cancellation, then echoes the suffix.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 9
		dst[1] = 15 // 150ms
		dst[2] = 0  // mode 0 echo
		dst[3] = 0xAB
		return nil
	}); err != nil {
		t.Fatalf("initial Write failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Submit two concurrent jobs sharing the same input buffer.
	t1, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	t2, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit 2 failed: %v", err)
	}

	// While in flight: Write must return ErrBufferInFlight without invoking fn.
	writeCalled := atomic.Bool{}
	if err := buf.Write(func([]byte) error {
		writeCalled.Store(true)
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write while in-flight = %v, want ErrBufferInFlight", err)
	}
	if writeCalled.Load() {
		t.Fatal("Write callback was invoked while buffer was in flight")
	}

	// While in flight: Read must succeed.
	var magic byte
	if err := buf.Read(func(src []byte) error {
		magic = src[3]
		return nil
	}); err != nil {
		t.Fatalf("Read while in-flight failed: %v", err)
	}
	if magic != 0xAB {
		t.Fatalf("Read while in-flight got 0x%x, want 0xAB", magic)
	}

	// Wait for both jobs to complete.
	if _, err := h.Wait(ctx, t1); err != nil {
		t.Fatalf("Wait 1 failed: %v", err)
	}
	if _, err := h.Wait(ctx, t2); err != nil {
		t.Fatalf("Wait 2 failed: %v", err)
	}

	// Once both jobs have completed, Write must succeed again.
	if err := buf.Write(func(dst []byte) error {
		dst[0] = 0 // mode 0: echo
		dst[3] = 0xCD
		return nil
	}); err != nil {
		t.Fatalf("Write after completion failed: %v", err)
	}

	// Also verify a Rust buffer returned by WaitBuffer (id != 0) is pinned
	// when re-submitted as input.
	outBuf, err := h.CallBuffer(ctx, buf)
	if err != nil {
		t.Fatalf("CallBuffer failed: %v", err)
	}
	defer outBuf.Free()
	if outBuf.ID() == 0 {
		t.Fatalf("expected Rust-backed WaitBuffer output (id != 0), got 0")
	}
	if err := outBuf.Write(func(dst []byte) error {
		dst[0] = 9
		dst[1] = 15 // 150ms
		dst[2] = 0
		dst[3] = 0xEF
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Write before Submit failed: %v", err)
	}
	t3, err := h.Submit(ctx, outBuf)
	if err != nil {
		t.Fatalf("Submit(outBuf) failed: %v", err)
	}
	if err := outBuf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("outBuf.Write while in-flight = %v, want ErrBufferInFlight", err)
	}
	if _, err := h.Wait(ctx, t3); err != nil {
		t.Fatalf("Wait(t3) failed: %v", err)
	}
	if err := outBuf.Write(func(dst []byte) error {
		dst[3] = 0x12
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Write after completion failed: %v", err)
	}
}

// TestPitfall_AutoSpillCallOver4KiB verifies that Handle.Call automatically
// spills inputs above 4,096 bytes (up to MaxBufferBytes) without leaking Rust
// memory and respecting WithBufferBudget and ErrPoisoned, while Handle.Submit
// still refuses raw slices above 4,096 bytes with ErrInputTooLarge.
func TestPitfall_AutoSpillCallOver4KiB(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, size := range []int{4097, 64 * 1024} {
		in := make([]byte, size)
		for i := range in {
			in[i] = byte(i)
		}
		in[0] = 0 // mode 0: echo

		got, err := h.Call(ctx, in)
		if err != nil {
			t.Fatalf("Call(%d bytes) failed: %v", size, err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("Call(%d bytes) returned mismatched bytes (len %d)", size, len(got))
		}

		// Handle.Submit must still refuse raw []byte above 4,096 bytes.
		if _, err := h.Submit(ctx, in); !errors.Is(err, gusset.ErrInputTooLarge) {
			t.Fatalf("Submit(%d bytes) = %v, want ErrInputTooLarge", size, err)
		}
	}

	// Verify temporary spill buffers were explicitly freed (no GC needed).
	if finalLive, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("Rust LiveBytes leaked after auto-spill Calls: baseline=%d final=%d", baseLive, finalLive)
	}

	// Verify WithBufferBudget is enforced and released on auto-spill Call.
	budgeted, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gusset.WithBufferBudget(8192),
	)
	if err != nil {
		t.Fatalf("Open(WithBufferBudget) failed: %v", err)
	}
	defer budgeted.Close()

	tooBig := make([]byte, 8193)
	tooBig[0] = 0
	if _, err := budgeted.Call(ctx, tooBig); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("Call over budget = %v, want ErrBufferBudget", err)
	}

	fits := make([]byte, 4097)
	fits[0] = 0
	for i := range 4 {
		got, err := budgeted.Call(ctx, fits)
		if err != nil {
			t.Fatalf("budgeted Call iter %d failed (budget leak?): %v", i, err)
		}
		if len(got) != len(fits) {
			t.Fatalf("budgeted Call iter %d got len %d, want %d", i, len(got), len(fits))
		}
	}

	// With the whole budget held elsewhere, only a Call that has to spill is
	// refused: inline input does not touch the budget.
	held, err := budgeted.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer(whole budget) after spilled Calls = %v (budget leak?)", err)
	}
	if _, err := budgeted.Call(ctx, fits); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("spilled Call with the budget held = %v, want ErrBufferBudget", err)
	}
	if got, err := budgeted.Call(ctx, fits[:4096]); err != nil || len(got) != 4096 {
		t.Fatalf("inline Call with the budget held = (%d bytes, %v), want success", len(got), err)
	}
	if err := held.Free(); err != nil {
		t.Fatalf("Free: %v", err)
	}

	// The spill path makes the same argument checks as the inline one.
	var nilHandle *gusset.Handle
	if _, err := nilHandle.Call(ctx, fits); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil handle, spilled Call = %v, want ErrNilHandle", err)
	}
	//lint:ignore SA1012 a nil context is the input under test
	if _, err := budgeted.Call(nil, fits); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("nil context, spilled Call = %v, want ErrNilContext", err)
	}

	// Verify ErrPoisoned is enforced on auto-spill Call.
	poisoned, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open(poisoned) failed: %v", err)
	}
	defer poisoned.Close()

	if _, err := poisoned.Call(ctx, []byte{1}); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("expected ErrPanic to poison handle, got %v", err)
	}
	if _, err := poisoned.Call(ctx, fits); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("auto-spill Call on poisoned handle = %v, want ErrPoisoned", err)
	}
}
