package gusset

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// TestBufferWithBytes_CloseCannotFreeWhileActive is the deterministic
// regression test (following TestTakeResult_CloseCannotFreeTheViewBeingUsed)
// proving Handle.Close cannot finish deallocating Rust-backed buffers while a
// WithBytes callback is executing.
func TestBufferWithBytes_CloseCannotFreeWhileActive(t *testing.T) {
	const size = 8 << 10
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	s := h.state

	buf, err := h.NewBuffer(size)
	if err != nil {
		t.Fatal(err)
	}
	if buf.ID() == 0 {
		t.Fatal("NewBuffer returned id 0; expected Rust-backed buffer")
	}

	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i*31 + 7)
	}
	n, err := buf.CopyFrom(want)
	if err != nil || n != size {
		t.Fatalf("CopyFrom = (%d, %v), want (%d, nil)", n, err, size)
	}

	closeFinishedFirst := false
	got := make([]byte, size)
	err = buf.WithBytes(func(data []byte) {
		go func() { _ = h.Close() }()
		select {
		case <-s.closeDone:
			closeFinishedFirst = true
		case <-time.After(250 * time.Millisecond):
		}
		copy(got, data)
	})
	if err != nil {
		t.Fatalf("WithBytes: %v", err)
	}
	if closeFinishedFirst {
		t.Fatal("Handle.Close freed Rust buffers while WithBytes callback was still active")
	}
	if !bytes.Equal(got, want) {
		t.Fatal("bytes read inside WithBytes were corrupted")
	}

	// Once WithBytes returns, Close must complete promptly.
	select {
	case <-s.closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Handle.Close did not finish after WithBytes returned")
	}

	// Subsequent scoped accesses must cleanly report ErrClosed.
	if err := buf.WithBytes(func([]byte) { t.Error("callback ran after Close") }); !errors.Is(err, ErrClosed) {
		t.Fatalf("WithBytes after Close = %v, want ErrClosed", err)
	}
	if n, err := buf.CopyFrom(want); n != 0 || !errors.Is(err, ErrClosed) {
		t.Fatalf("CopyFrom after Close = (%d, %v), want (0, ErrClosed)", n, err)
	}
	if n, err := buf.CopyTo(got); n != 0 || !errors.Is(err, ErrClosed) {
		t.Fatalf("CopyTo after Close = (%d, %v), want (0, ErrClosed)", n, err)
	}
	if err := buf.Free(); err != nil {
		t.Fatalf("Free after Close: %v", err)
	}
}

// TestBufferWithBytes_FreeCannotDeallocateWhileActive proves deterministically
// that Buffer.Free waits until an active WithBytes callback returns before
// marking the buffer freed and calling state.bufFree.
func TestBufferWithBytes_FreeCannotDeallocateWhileActive(t *testing.T) {
	const size = 8 << 10
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(size)
	if err != nil {
		t.Fatal(err)
	}

	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i*17 + 3)
	}
	if n, err := buf.CopyFrom(want); err != nil || n != size {
		t.Fatalf("CopyFrom = (%d, %v), want (%d, nil)", n, err, size)
	}

	freeDone := make(chan error, 1)
	freeFinishedFirst := false
	got := make([]byte, size)
	err = buf.WithBytes(func(data []byte) {
		go func() { freeDone <- buf.Free() }()
		select {
		case <-freeDone:
			freeFinishedFirst = true
		case <-time.After(250 * time.Millisecond):
		}
		copy(got, data)
	})
	if err != nil {
		t.Fatalf("WithBytes: %v", err)
	}
	if freeFinishedFirst {
		t.Fatal("Buffer.Free completed while WithBytes callback was still active")
	}
	if !bytes.Equal(got, want) {
		t.Fatal("bytes read inside WithBytes were corrupted")
	}

	select {
	case ferr := <-freeDone:
		if ferr != nil {
			t.Fatalf("Free: %v", ferr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Buffer.Free did not finish after WithBytes returned")
	}

	// Subsequent scoped accesses must cleanly report the buffer is freed (not ErrClosed).
	if err := buf.WithBytes(func([]byte) { t.Error("callback ran after Free") }); err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("WithBytes after Free = %v, want non-nil non-ErrClosed freed error", err)
	}
	if n, err := buf.CopyFrom(want); n != 0 || err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("CopyFrom after Free = (%d, %v), want (0, freed error)", n, err)
	}
	if n, err := buf.CopyTo(got); n != 0 || err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("CopyTo after Free = (%d, %v), want (0, freed error)", n, err)
	}
}

// TestBufferBytes_UnsynchronizedWindowAllowsCloseAndFreeToComplete contrasts
// unhardened Buffer.Bytes with WithBytes: because Bytes releases cgoMu and b.mu
// before returning, both Handle.Close and Buffer.Free complete immediately
// while a caller still holds the returned slice (the UAF window WithBytes closes).
func TestBufferBytes_UnsynchronizedWindowAllowsCloseAndFreeToComplete(t *testing.T) {
	t.Run("Close", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		buf, err := h.NewBuffer(8 << 10)
		if err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()
		if len(raw) != 8<<10 {
			t.Fatalf("Bytes len = %d, want %d", len(raw), 8<<10)
		}
		// Do not dereference raw after Close; only observe that Close is NOT blocked.
		go func() { _ = h.Close() }()
		select {
		case <-h.state.closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("expected Handle.Close to complete immediately while raw Bytes slice is held")
		}
	})

	t.Run("Free", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		buf, err := h.NewBuffer(8 << 10)
		if err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()
		if len(raw) != 8<<10 {
			t.Fatalf("Bytes len = %d, want %d", len(raw), 8<<10)
		}
		freeDone := make(chan error, 1)
		go func() { freeDone <- buf.Free() }()
		select {
		case err := <-freeDone:
			if err != nil {
				t.Fatalf("Free: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected Buffer.Free to complete immediately while raw Bytes slice is held")
		}
	})
}

// TestBufferWithBytes_ConcurrentReadersRunInParallel proves Buffer.mu is a
// sync.RWMutex so concurrent WithBytes readers execute simultaneously without
// blocking each other.
func TestBufferWithBytes_ConcurrentReadersRunInParallel(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(8 << 10)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	entered1 := make(chan struct{})
	entered2 := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := buf.WithBytes(func([]byte) {
			close(entered1)
			<-release
		}); err != nil {
			t.Errorf("reader 1 WithBytes: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-entered1
		if err := buf.WithBytes(func([]byte) {
			close(entered2)
			<-release
		}); err != nil {
			t.Errorf("reader 2 WithBytes: %v", err)
		}
	}()

	select {
	case <-entered2:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("second concurrent WithBytes reader blocked behind first reader")
	}
	close(release)
	wg.Wait()
}

// TestBufferWithBytes_PanicReleasesLocks verifies that a panic inside the
// WithBytes callback releases both b.mu and cgoMu via defer so subsequent
// operations, Free, and Handle.Close do not deadlock.
func TestBufferWithBytes_PanicReleasesLocks(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	buf, err := h.NewBuffer(8 << 10)
	if err != nil {
		t.Fatal(err)
	}

	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = buf.WithBytes(func([]byte) {
			panic("boom inside WithBytes")
		})
	}()
	if !panicked {
		t.Fatal("expected panic to propagate out of WithBytes")
	}

	// Locks must be released: another WithBytes, Free, and Close must all succeed.
	if err := buf.WithBytes(func(b []byte) {
		if len(b) != 8<<10 {
			t.Errorf("len = %d, want %d", len(b), 8<<10)
		}
	}); err != nil {
		t.Fatalf("WithBytes after panic: %v", err)
	}
	if err := buf.Free(); err != nil {
		t.Fatalf("Free after panic: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close after panic: %v", err)
	}
}

// TestBufferAccessors_GoHeapBuffer verifies that id-0 Go-heap result buffers
// (<= 4 KiB from WaitBuffer/CallBuffer) support WithBytes, CopyFrom, and CopyTo
// with the same contracts as Rust-backed buffers, including Free blocking and
// ErrClosed after Close.
func TestBufferAccessors_GoHeapBuffer(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	payload := echoInput(128)
	tk, err := h.Submit(ctx, payload)
	if err != nil {
		t.Fatal(err)
	}
	buf, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	if buf.ID() != 0 {
		t.Fatalf("expected Go-heap result buffer (id 0), got id %d", buf.ID())
	}

	// CopyTo (full and partial)
	dst := make([]byte, len(payload))
	n, err := buf.CopyTo(dst)
	if err != nil || n != len(payload) || !bytes.Equal(dst, payload) {
		t.Fatalf("CopyTo full = (%d, %v), match=%v", n, err, bytes.Equal(dst, payload))
	}
	short := make([]byte, 16)
	n, err = buf.CopyTo(short)
	if err != nil || n != 16 || !bytes.Equal(short, payload[:16]) {
		t.Fatalf("CopyTo short = (%d, %v)", n, err)
	}

	// CopyFrom (partial) and verify via WithBytes
	patch := []byte("patched!")
	n, err = buf.CopyFrom(patch)
	if err != nil || n != len(patch) {
		t.Fatalf("CopyFrom = (%d, %v), want (%d, nil)", n, err, len(patch))
	}
	if err := buf.WithBytes(func(b []byte) {
		if !bytes.Equal(b[:len(patch)], patch) {
			t.Errorf("WithBytes prefix = %q, want %q", b[:len(patch)], patch)
		}
	}); err != nil {
		t.Fatalf("WithBytes on id-0 buffer: %v", err)
	}

	// Free waits for active WithBytes on id-0 buffer too.
	freeDone := make(chan error, 1)
	freeFinishedFirst := false
	if err := buf.WithBytes(func([]byte) {
		go func() { freeDone <- buf.Free() }()
		select {
		case <-freeDone:
			freeFinishedFirst = true
		case <-time.After(100 * time.Millisecond):
		}
	}); err != nil {
		t.Fatalf("WithBytes during Free: %v", err)
	}
	if freeFinishedFirst {
		t.Fatal("Free completed while WithBytes was active on id-0 buffer")
	}
	if err := <-freeDone; err != nil {
		t.Fatalf("Free: %v", err)
	}
	if err := buf.WithBytes(func([]byte) {}); err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("WithBytes after Free on id-0 buffer = %v, want freed error", err)
	}

	// Second id-0 buffer to verify Close returns ErrClosed.
	tk2, err := h.Submit(ctx, payload)
	if err != nil {
		t.Fatal(err)
	}
	buf2, err := h.WaitBuffer(ctx, tk2)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := buf2.WithBytes(func([]byte) {}); !errors.Is(err, ErrClosed) {
		t.Fatalf("WithBytes after Close on id-0 buffer = %v, want ErrClosed", err)
	}
	if n, err := buf2.CopyFrom(patch); n != 0 || !errors.Is(err, ErrClosed) {
		t.Fatalf("CopyFrom after Close on id-0 buffer = (%d, %v), want (0, ErrClosed)", n, err)
	}
	if n, err := buf2.CopyTo(dst); n != 0 || !errors.Is(err, ErrClosed) {
		t.Fatalf("CopyTo after Close on id-0 buffer = (%d, %v), want (0, ErrClosed)", n, err)
	}
}

// TestBufferAccessors_NilAndBadArgContracts verifies error returns for nil
// receivers, uninitialized Buffer values, and a nil WithBytes callback.
func TestBufferAccessors_NilAndBadArgContracts(t *testing.T) {
	var nilBuf *Buffer
	uninitBuf := &Buffer{}
	scratch := make([]byte, 8)

	for name, b := range map[string]*Buffer{"nil": nilBuf, "uninit": uninitBuf} {
		if err := b.WithBytes(func([]byte) {}); !errors.Is(err, ErrNilBuffer) {
			t.Errorf("%s.WithBytes = %v, want ErrNilBuffer", name, err)
		}
		if n, err := b.CopyFrom(scratch); n != 0 || !errors.Is(err, ErrNilBuffer) {
			t.Errorf("%s.CopyFrom = (%d, %v), want (0, ErrNilBuffer)", name, n, err)
		}
		if n, err := b.CopyTo(scratch); n != 0 || !errors.Is(err, ErrNilBuffer) {
			t.Errorf("%s.CopyTo = (%d, %v), want (0, ErrNilBuffer)", name, n, err)
		}
	}

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	buf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	if err := buf.WithBytes(nil); !errors.Is(err, ErrBadArg) {
		t.Fatalf("WithBytes(nil) = %v, want ErrBadArg", err)
	}
}

// TestBufferAccessors_CopyZeroAllocs verifies that CopyFrom and CopyTo perform
// zero heap allocations per call.
func TestBufferAccessors_CopyZeroAllocs(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	const size = 8 << 10
	buf, err := h.NewBuffer(size)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	src := make([]byte, size)
	dst := make([]byte, size)

	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := buf.CopyFrom(src); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("CopyFrom allocs/op = %v, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := buf.CopyTo(dst); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("CopyTo allocs/op = %v, want 0", allocs)
	}
}

// TestBufferAccessors_ConcurrentCloseAndFreeStress exercises concurrent
// WithBytes, CopyFrom, CopyTo, Free, and Close under -race.
func TestBufferAccessors_ConcurrentCloseAndFreeStress(t *testing.T) {
	const rounds = 20
	const size = 8 << 10
	src := make([]byte, size)
	for i := range src {
		src[i] = byte(i)
	}

	for r := range rounds {
		h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		buf, err := h.NewBuffer(size)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := buf.CopyFrom(src); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dst := make([]byte, size)
				for range 32 {
					_ = buf.WithBytes(func(b []byte) {
						_ = b[0]
						_ = b[len(b)-1]
					})
					_, _ = buf.CopyTo(dst)
				}
			}()
		}

		if r%2 == 0 {
			_ = h.Close()
		} else {
			_ = buf.Free()
		}
		wg.Wait()
		_ = buf.Free()
		_ = h.Close()
	}
}
