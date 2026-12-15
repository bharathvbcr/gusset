package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestPitfall_BufferScopedBorrowKeepsBufferAliveUnderGC verifies that
// Buffer.Read and Buffer.Write keep the *Buffer reachable across aggressive GC
// (including GOGC=1) and block Buffer.Free with ErrBufferBorrowed while a
// callback is active.
func TestPitfall_BufferScopedBorrowKeepsBufferAliveUnderGC(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	const size = 8192
	want := bytes.Repeat([]byte{0x5A}, size)
	want[0] = 0 // echo mode

	// Allocate and fill via Write while forcing GC cycles and attempting Free
	// inside the callback; do not retain a separate reference to the buffer
	// outside the method call once the helper returns.
	runOnce := func() {
		buf, err := h.NewBuffer(size)
		if err != nil {
			t.Fatalf("NewBuffer failed: %v", err)
		}
		if err := buf.Write(func(b []byte) error {
			if len(b) != size {
				t.Fatalf("Write slice len = %d, want %d", len(b), size)
			}
			// Aggressive GC inside the callback must not trigger AddCleanup UAF.
			for range 4 {
				runtime.GC()
			}
			if freeErr := buf.Free(); !errors.Is(freeErr, gusset.ErrBufferBorrowed) {
				t.Fatalf("Free inside Write = %v, want ErrBufferBorrowed", freeErr)
			}
			copy(b, want)
			return nil
		}); err != nil {
			t.Fatalf("Write failed: %v", err)
		}

		out, err := h.CallBuffer(context.Background(), buf)
		if err != nil {
			t.Fatalf("CallBuffer failed: %v", err)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("Free input after CallBuffer failed: %v", err)
		}

		// Drop the local out reference inside a closure that only holds the
		// method receiver, proving Read's runtime.KeepAlive keeps out reachable
		// across GC cycles.
		if err := out.Read(func(b []byte) error {
			for range 4 {
				runtime.GC()
			}
			if freeErr := out.Free(); !errors.Is(freeErr, gusset.ErrBufferBorrowed) {
				t.Fatalf("Free inside Read = %v, want ErrBufferBorrowed", freeErr)
			}
			if !bytes.Equal(b, want) {
				t.Fatalf("Read mismatch: got first bytes %x, want %x", b[:4], want[:4])
			}
			return nil
		}); err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if err := out.Free(); err != nil {
			t.Fatalf("Free output after Read failed: %v", err)
		}
	}

	for range 16 {
		runOnce()
	}
}

// TestPitfall_BufferWriteRejectedWhileInFlight verifies that Buffer.Write
// returns ErrBufferInFlight while a submitted job is running in Rust, while
// concurrent Buffer.Read calls succeed, and that Buffer.Write succeeds again
// once the job completes.
func TestPitfall_BufferWriteRejectedWhileInFlight(t *testing.T) {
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

	if buf.InFlight() {
		t.Fatal("fresh buffer reported InFlight() == true")
	}

	// Non-cooperative 300ms sleep so the worker is definitely still running
	// when we attempt Write and Read right after Submit.
	payload := nonCoop(300 * time.Millisecond)
	if err := buf.Write(func(b []byte) error {
		copy(b, payload)
		return nil
	}); err != nil {
		t.Fatalf("initial Write failed: %v", err)
	}

	ticket, err := h.Submit(context.Background(), buf)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	if !buf.InFlight() {
		t.Fatal("expected InFlight() == true immediately after Submit")
	}
	if err := buf.Write(func(b []byte) error {
		b[0] = 0
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write while in flight = %v, want ErrBufferInFlight", err)
	}

	// Concurrent Read while in flight must succeed (matches Rust &[u8]).
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := buf.Read(func(b []byte) error {
				if b[0] != 9 {
					t.Errorf("Read saw b[0] = %d, want 9", b[0])
				}
				return nil
			}); err != nil {
				t.Errorf("Read while in flight failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if _, err := h.Wait(context.Background(), ticket); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}

	if buf.InFlight() {
		t.Fatal("expected InFlight() == false after Wait returned")
	}
	if err := buf.Write(func(b []byte) error {
		b[0] = 0
		return nil
	}); err != nil {
		t.Fatalf("Write after Wait failed: %v", err)
	}
}

// TestPitfall_BufferWriteFrozenAfterAbandonedWaitUntilDeliver verifies that
// after a timed-out Wait detaches from a non-cooperative Rust worker,
// Buffer.InFlight() remains true and Buffer.Write returns ErrBufferInFlight
// until the worker finishes and drainPipe delivers the completion.
func TestPitfall_BufferWriteFrozenAfterAbandonedWaitUntilDeliver(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()

	const engineRuns = 400 * time.Millisecond
	payload := nonCoop(engineRuns)
	if err := buf.Write(func(b []byte) error {
		copy(b, payload)
		return nil
	}); err != nil {
		t.Fatalf("initial Write failed: %v", err)
	}

	ticket, err := h.Submit(context.Background(), buf)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = h.Wait(waitCtx, ticket)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait = %v, want context.DeadlineExceeded", err)
	}

	// Worker is still running in Rust: InFlight must be true and Write must be frozen.
	if !buf.InFlight() {
		t.Fatal("expected InFlight() == true right after abandoned Wait")
	}
	if err := buf.Write(func(b []byte) error {
		b[0] = 0
		return nil
	}); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Write on abandoned buffer = %v, want ErrBufferInFlight", err)
	}

	// Wait until deliver clears inFlight when the non-cooperative worker exits.
	deadline := time.Now().Add(5 * time.Second)
	for buf.InFlight() {
		if time.Now().After(deadline) {
			t.Fatal("InFlight() stayed true after non-cooperative worker should have finished")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := buf.Write(func(b []byte) error {
		b[0] = 0
		return nil
	}); err != nil {
		t.Fatalf("Write after abandoned worker completed failed: %v", err)
	}
}

// TestPitfall_BufferInFlightClearedOnHandleClose verifies that Handle.Close
// clears InFlight() after workers join and that Read/Write return ErrClosed.
func TestPitfall_BufferInFlightClearedOnHandleClose(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer buf.Free()

	payload := nonCoop(200 * time.Millisecond)
	if err := buf.Write(func(b []byte) error {
		copy(b, payload)
		return nil
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	if _, err := h.Submit(context.Background(), buf); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if !buf.InFlight() {
		t.Fatal("expected InFlight() == true after Submit")
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if buf.InFlight() {
		t.Fatal("expected InFlight() == false after Handle.Close()")
	}
	if err := buf.Read(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("Read after Close = %v, want ErrClosed", err)
	}
	if err := buf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("Write after Close = %v, want ErrClosed", err)
	}
}

// TestPitfall_BufferMultipleConcurrentSubmitsStayInFlightUntilAllFinish verifies
// that submitting the same *Buffer concurrently keeps InFlight() true and Write
// rejected until every submitted job has finished.
func TestPitfall_BufferMultipleConcurrentSubmitsStayInFlightUntilAllFinish(t *testing.T) {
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

	payload := nonCoop(250 * time.Millisecond)
	if err := buf.Write(func(b []byte) error {
		copy(b, payload)
		return nil
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	t1, err := h.Submit(context.Background(), buf)
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	t2, err := h.Submit(context.Background(), buf)
	if err != nil {
		t.Fatalf("Submit 2 failed: %v", err)
	}

	if !buf.InFlight() {
		t.Fatal("expected InFlight() == true with two jobs running")
	}

	if _, err := h.Wait(context.Background(), t1); err != nil {
		t.Fatalf("Wait 1 failed: %v", err)
	}
	if _, err := h.Wait(context.Background(), t2); err != nil {
		t.Fatalf("Wait 2 failed: %v", err)
	}

	if buf.InFlight() {
		t.Fatal("expected InFlight() == false after both jobs completed")
	}
	if err := buf.Write(func(b []byte) error {
		b[0] = 0
		return nil
	}); err != nil {
		t.Fatalf("Write after both jobs completed failed: %v", err)
	}
}

// TestPitfall_BufferBorrowEdgeCases covers nil receiver, nil callback, panic
// inside callback restoring borrow count, freed buffer, and Go-heap (id == 0)
// result buffers.
func TestPitfall_BufferBorrowEdgeCases(t *testing.T) {
	var nilBuf *gusset.Buffer
	if nilBuf.InFlight() {
		t.Fatal("nil Buffer reported InFlight() == true")
	}
	if err := nilBuf.Read(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.Read = %v, want ErrNilBuffer", err)
	}
	if err := nilBuf.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.Write = %v, want ErrNilBuffer", err)
	}

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}

	if err := buf.Read(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Read(nil) = %v, want ErrBadArg", err)
	}
	if err := buf.Write(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Write(nil) = %v, want ErrBadArg", err)
	}

	// Panic inside Read must still decrement borrows so Free succeeds afterwards.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from callback")
			}
		}()
		_ = buf.Read(func([]byte) error {
			panic("boom")
		})
	}()

	if err := buf.Free(); err != nil {
		t.Fatalf("Free after panicked Read failed: %v", err)
	}
	if err := buf.Read(func([]byte) error { return nil }); err == nil {
		t.Fatal("Read on freed buffer succeeded, want error")
	}
	if err := buf.Write(func([]byte) error { return nil }); err == nil {
		t.Fatal("Write on freed buffer succeeded, want error")
	}

	// Go-heap result buffer (id == 0) also supports Read, Write, and ErrBufferBorrowed.
	ticket, err := h.Submit(context.Background(), []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit small failed: %v", err)
	}
	smallOut, err := h.WaitBuffer(context.Background(), ticket)
	if err != nil {
		t.Fatalf("WaitBuffer small failed: %v", err)
	}
	if smallOut.ID() != 0 {
		t.Fatalf("expected id == 0 for small result buffer, got %d", smallOut.ID())
	}
	if err := smallOut.Read(func(b []byte) error {
		if !bytes.Equal(b, []byte{0, 1, 2, 3}) {
			t.Fatalf("smallOut Read = %x, want 00010203", b)
		}
		if freeErr := smallOut.Free(); !errors.Is(freeErr, gusset.ErrBufferBorrowed) {
			t.Fatalf("Free inside smallOut.Read = %v, want ErrBufferBorrowed", freeErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("smallOut.Read failed: %v", err)
	}
	if err := smallOut.Free(); err != nil {
		t.Fatalf("smallOut.Free failed: %v", err)
	}
}
