package gusset

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// TestBuffer_SurvivesHandleClose_ConcurrentStress exercises concurrent reads
// and writes to Buffer.Bytes() across Handle.Close() under -race for both
// NewBuffer and Rust-backed CallBuffer/WaitBuffer results.
func TestBuffer_SurvivesHandleClose_ConcurrentStress(t *testing.T) {
	const (
		numNewBufs  = 8
		numWaitBufs = 4
		bufSize     = 8192 // > inlineResultBytes (4096) so CallBuffer returns a Rust-backed buffer
	)

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithBufferBudget(4<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	state := h.state

	ctx := context.Background()
	bufs := make([]*Buffer, 0, numNewBufs+numWaitBufs)
	patterns := make([]byte, 0, numNewBufs+numWaitBufs)

	for i := range numNewBufs {
		b, err := h.NewBuffer(bufSize)
		if err != nil {
			t.Fatalf("NewBuffer[%d]: %v", i, err)
		}
		pat := byte(0x10 + i)
		s := b.Bytes()
		for j := range s {
			s[j] = pat
		}
		bufs = append(bufs, b)
		patterns = append(patterns, pat)
	}

	for i := range numWaitBufs {
		in, err := h.NewBuffer(bufSize)
		if err != nil {
			t.Fatalf("NewBuffer for CallBuffer[%d]: %v", i, err)
		}
		pat := byte(0x50 + i)
		inBytes := in.Bytes()
		inBytes[0] = 0 // diagnostic echo op
		for j := 1; j < len(inBytes); j++ {
			inBytes[j] = pat
		}
		out, err := h.CallBuffer(ctx, in)
		_ = in.Free()
		if err != nil {
			t.Fatalf("CallBuffer[%d]: %v", i, err)
		}
		if out.ID() == 0 {
			t.Fatalf("CallBuffer[%d] returned Go-heap buffer; expected Rust-backed buffer", i)
		}
		bufs = append(bufs, out)
		patterns = append(patterns, pat)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrently read/write every buffer's Bytes() while Handle.Close runs.
	for idx, b := range bufs {
		wg.Add(1)
		go func(idx int, b *Buffer, pat byte) {
			defer wg.Done()
			<-start
			for iter := range 200 {
				s := b.Bytes()
				if len(s) != bufSize {
					t.Errorf("buf[%d] iter %d: len(Bytes()) = %d, want %d", idx, iter, len(s), bufSize)
					return
				}
				if uintptr(unsafe.Pointer(&s[0]))%64 != 0 {
					t.Errorf("buf[%d] iter %d: not 64-byte aligned", idx, iter)
					return
				}
				// Verify sentinel bytes and write to a per-buffer offset.
				if idx < numNewBufs {
					if s[0] != pat || s[bufSize-1] != pat {
						t.Errorf("buf[%d] iter %d: data corrupted: got [%x, %x], want %x", idx, iter, s[0], s[bufSize-1], pat)
						return
					}
					s[1] = byte(iter)
				} else {
					if s[0] != 0 || s[bufSize-1] != pat {
						t.Errorf("waitBuf[%d] iter %d: data corrupted: got [%x, %x], want [0, %x]", idx, iter, s[0], s[bufSize-1], pat)
						return
					}
					s[1] = byte(iter)
				}
			}
		}(idx, b, patterns[idx])
	}

	// Close the handle concurrently with the readers/writers.
	closeDone := make(chan error, 1)
	go func() {
		<-start
		closeDone <- h.Close()
	}()

	close(start)
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	// Closed handle must still refuse Submit, CallBuffer, and NewBuffer with ErrClosed.
	if _, err := h.Submit(ctx, []byte{0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit after Close: got %v, want ErrClosed", err)
	}
	if _, err := h.CallBuffer(ctx, bufs[0]); !errors.Is(err, ErrClosed) {
		t.Fatalf("CallBuffer after Close: got %v, want ErrClosed", err)
	}
	if _, err := h.NewBuffer(64); !errors.Is(err, ErrClosed) {
		t.Fatalf("NewBuffer after Close: got %v, want ErrClosed", err)
	}

	// Free all buffers post-Close and verify Bytes() becomes nil and budget returns to 0.
	for i, b := range bufs {
		if err := b.Free(); err != nil {
			t.Fatalf("buf[%d].Free() after Close: %v", i, err)
		}
		if b.Bytes() != nil {
			t.Fatalf("buf[%d].Bytes() after Free() = non-nil, want nil", i)
		}
	}
	if got := state.bufBytes.Load(); got != 0 {
		t.Fatalf("WithBufferBudget counter after freeing all buffers post-Close = %d, want 0", got)
	}
}

// TestBuffer_FreeAfterClose_ReleasesLiveBytesAndBudget verifies that calling
// (*Buffer).Free() after Handle.Close() releases Rust memory (dropping
// Stats().LiveBytes) and returns the WithBufferBudget charge.
func TestBuffer_FreeAfterClose_ReleasesLiveBytesAndBudget(t *testing.T) {
	// Settle any prior background cleanups before sampling baseline.
	runtime.GC()
	runtime.GC()

	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithBufferBudget(1<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	state := h.state

	const newBufSize = 64 << 10
	const callBufSize = 16 << 10

	b1, err := h.NewBuffer(newBufSize)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	want1 := bytes.Repeat([]byte{0x42}, newBufSize)
	copy(b1.Bytes(), want1)

	in, err := h.NewBuffer(callBufSize)
	if err != nil {
		t.Fatalf("NewBuffer(in): %v", err)
	}
	want2 := make([]byte, callBufSize)
	want2[0] = 0 // echo
	for i := 1; i < len(want2); i++ {
		want2[i] = byte(i)
	}
	copy(in.Bytes(), want2)
	b2, err := h.CallBuffer(context.Background(), in)
	_ = in.Free()
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	if b2.ID() == 0 {
		t.Fatal("CallBuffer returned Go-heap buffer; expected Rust-backed buffer")
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Both buffers must remain valid and readable after Close.
	if !bytes.Equal(b1.Bytes(), want1) {
		t.Fatal("b1.Bytes() corrupted after Close")
	}
	if !bytes.Equal(b2.Bytes(), want2) {
		t.Fatal("b2.Bytes() corrupted after Close")
	}
	if got := state.bufBytes.Load(); got != newBufSize {
		t.Fatalf("bufBytes while b1 still live after Close = %d, want %d", got, newBufSize)
	}

	liveBeforeFree := Stats().LiveBytes

	if err := b1.Free(); err != nil {
		t.Fatalf("b1.Free() after Close: %v", err)
	}
	if err := b2.Free(); err != nil {
		t.Fatalf("b2.Free() after Close: %v", err)
	}
	if b1.Bytes() != nil || b2.Bytes() != nil {
		t.Fatal("Bytes() returned non-nil after Free()")
	}
	if got := state.bufBytes.Load(); got != 0 {
		t.Fatalf("bufBytes after Free() = %d, want 0", got)
	}

	liveAfterFree := Stats().LiveBytes
	if liveBeforeFree < liveAfterFree || liveBeforeFree-liveAfterFree < newBufSize+callBufSize {
		t.Fatalf("Stats().LiveBytes did not drop by at least %d after post-Close Free(): before=%d after=%d",
			newBufSize+callBufSize, liveBeforeFree, liveAfterFree)
	}
}

// TestBuffer_ForgottenAfterClose_ReclaimedByCleanup verifies that un-freed
// *Buffer objects whose Handle was closed are reclaimed by runtime.AddCleanup
// (releaseForgottenBuffer) without leaking Rust memory or budget charge.
func TestBuffer_ForgottenAfterClose_ReclaimedByCleanup(t *testing.T) {
	const allocSize = 64 << 10

	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithBufferBudget(1<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	state := h.state

	// Allocate in a helper so no local reference stays live on our stack.
	liveWithForgotten := func() uint64 {
		b, err := h.NewBuffer(allocSize)
		if err != nil {
			t.Fatalf("NewBuffer: %v", err)
		}
		b.Bytes()[0] = 0x99

		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Still valid right after Close.
		if b.Bytes()[0] != 0x99 {
			t.Fatal("buffer corrupted after Close")
		}
		return Stats().LiveBytes
	}()

	deadline := time.Now().Add(10 * time.Second)
	for state.bufBytes.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("forgotten post-Close buffer was not reclaimed within 10s: bufBytes=%d", state.bufBytes.Load())
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}

	liveAfterGC := Stats().LiveBytes
	if liveWithForgotten < liveAfterGC || liveWithForgotten-liveAfterGC < allocSize {
		t.Fatalf("Stats().LiveBytes did not drop by at least %d after GC cleanup: before=%d after=%d",
			allocSize, liveWithForgotten, liveAfterGC)
	}
}
