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
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

func TestBufferPin_BasicAndIdempotentRelease(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(128)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	// Zero-value lease is safe to inspect and release.
	var zero gusset.BufferLease
	if got := zero.Bytes(); got != nil {
		t.Fatalf("zero lease Bytes() = %v, want nil", got)
	}
	zero.Release()

	lease, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	b := lease.Bytes()
	if len(b) != 128 {
		t.Fatalf("len(lease.Bytes()) = %d, want 128", len(b))
	}
	for i := range b {
		b[i] = byte(i)
	}

	// Value copy shares the same underlying lease state; concurrent releases are idempotent.
	leaseCopy := lease
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				lease.Release()
			} else {
				leaseCopy.Release()
			}
			_ = lease.Bytes()
		}(i)
	}
	wg.Wait()

	if got := lease.Bytes(); got != nil {
		t.Fatalf("lease.Bytes() after Release = %v, want nil", got)
	}
	if got := leaseCopy.Bytes(); got != nil {
		t.Fatalf("leaseCopy.Bytes() after Release = %v, want nil", got)
	}

	// Data written under lease persists on the buffer.
	dst := make([]byte, 128)
	n, err := buf.CopyTo(dst)
	if err != nil {
		t.Fatalf("CopyTo: %v", err)
	}
	if n != 128 {
		t.Fatalf("CopyTo n = %d, want 128", n)
	}
	for i, v := range dst {
		if v != byte(i) {
			t.Fatalf("dst[%d] = %d, want %d", i, v, byte(i))
		}
	}
}

func TestBufferPin_Errors(t *testing.T) {
	var nilBuf *gusset.Buffer
	if _, err := nilBuf.Pin(); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.Pin() err = %v, want ErrNilBuffer", err)
	}
	if n, err := nilBuf.CopyFrom([]byte("abc")); n != 0 || !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.CopyFrom() = (%d, %v), want (0, ErrNilBuffer)", n, err)
	}
	if n, err := nilBuf.CopyTo(make([]byte, 4)); n != 0 || !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.CopyTo() = (%d, %v), want (0, ErrNilBuffer)", n, err)
	}

	uninit := &gusset.Buffer{}
	if _, err := uninit.Pin(); err == nil {
		t.Fatal("uninitialized.Pin() = nil, want error")
	}
	if _, err := uninit.CopyFrom([]byte("a")); err == nil {
		t.Fatal("uninitialized.CopyFrom() = nil, want error")
	}
	if _, err := uninit.CopyTo(make([]byte, 1)); err == nil {
		t.Fatal("uninitialized.CopyTo() = nil, want error")
	}

	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	buf1, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer(buf1): %v", err)
	}
	if err := buf1.Free(); err != nil {
		t.Fatalf("buf1.Free(): %v", err)
	}
	if _, err := buf1.Pin(); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.Pin() = %v, want ErrClosed", err)
	}
	if _, err := buf1.CopyFrom([]byte("a")); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.CopyFrom() = %v, want ErrClosed", err)
	}
	if _, err := buf1.CopyTo(make([]byte, 1)); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.CopyTo() = %v, want ErrClosed", err)
	}

	buf2, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer(buf2): %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := buf2.Pin(); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.Pin() = %v, want ErrClosed", err)
	}
	if _, err := buf2.CopyFrom([]byte("a")); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.CopyFrom() = %v, want ErrClosed", err)
	}
	if _, err := buf2.CopyTo(make([]byte, 1)); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.CopyTo() = %v, want ErrClosed", err)
	}
}

func TestBufferPin_CopyFromAndCopyTo(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(16)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer buf.Free()

	// CopyFrom with longer src truncates to buffer length.
	src := bytes.Repeat([]byte{0xAB}, 32)
	n, err := buf.CopyFrom(src)
	if err != nil || n != 16 {
		t.Fatalf("CopyFrom(32) = (%d, %v), want (16, nil)", n, err)
	}

	// CopyFrom with shorter src overwrites prefix.
	prefix := []byte("hello")
	n, err = buf.CopyFrom(prefix)
	if err != nil || n != len(prefix) {
		t.Fatalf("CopyFrom(prefix) = (%d, %v), want (%d, nil)", n, err, len(prefix))
	}

	// CopyTo into shorter dst truncates to dst length.
	shortDst := make([]byte, 5)
	n, err = buf.CopyTo(shortDst)
	if err != nil || n != 5 || string(shortDst) != "hello" {
		t.Fatalf("CopyTo(5) = (%d, %v, %q), want (5, nil, \"hello\")", n, err, string(shortDst))
	}

	// CopyTo into larger dst copies buffer length.
	largeDst := make([]byte, 32)
	n, err = buf.CopyTo(largeDst)
	if err != nil || n != 16 {
		t.Fatalf("CopyTo(32) = (%d, %v), want (16, nil)", n, err)
	}
	want := append([]byte("hello"), bytes.Repeat([]byte{0xAB}, 11)...)
	if !bytes.Equal(largeDst[:16], want) {
		t.Fatalf("CopyTo(32) bytes = %x, want %x", largeDst[:16], want)
	}
}

func TestBufferPin_HeapBufferIDZero(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(32)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer in.Free()
	payload := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	if _, err := in.CopyFrom(payload); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	defer out.Free()
	if out.ID() != 0 {
		t.Fatalf("expected small WaitBuffer to have ID() == 0, got %d", out.ID())
	}

	lease, err := out.Pin()
	if err != nil {
		t.Fatalf("Pin(id==0): %v", err)
	}
	if len(lease.Bytes()) == 0 {
		t.Fatal("expected non-empty bytes from id==0 pinned buffer")
	}

	// Free while pinned marks freed and defers cleanup; new Pin fails with ErrClosed.
	if err := out.Free(); err != nil {
		t.Fatalf("out.Free(): %v", err)
	}
	if _, err := out.Pin(); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("Pin after Free on id==0 = %v, want ErrClosed", err)
	}
	lease.Release()
	if lease.Bytes() != nil {
		t.Fatal("lease.Bytes() should be nil after Release")
	}
}

func TestBufferPin_FreeWhilePinnedDefersDeallocationAndBudget(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const bufSize = 64 * 1024
	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithBufferBudget(bufSize),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	buf, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	pattern := bytes.Repeat([]byte{0x5A, 0xA5}, bufSize/2)
	if n, err := buf.CopyFrom(pattern); err != nil || n != bufSize {
		t.Fatalf("CopyFrom = (%d, %v), want (%d, nil)", n, err, bufSize)
	}

	lease1, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin 1: %v", err)
	}
	lease2, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin 2: %v", err)
	}

	// Free must return immediately without blocking while leases are active.
	if err := buf.Free(); err != nil {
		t.Fatalf("Free while pinned: %v", err)
	}
	if buf.Bytes() != nil {
		t.Fatal("buf.Bytes() should be nil after Free")
	}
	if buf.ID() != 0 {
		t.Fatalf("buf.ID() = %d after Free, want 0", buf.ID())
	}

	// Subsequent Pin must fail matching ErrClosed.
	if _, err := buf.Pin(); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("Pin after Free = %v, want ErrClosed", err)
	}

	// Subsequent Submit must fail.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Submit(ctx, buf); err == nil {
		t.Fatal("Submit after Free succeeded, want error")
	}

	// Budget must NOT be released while leases are still active.
	if b, err := h.NewBuffer(bufSize); !errors.Is(err, gusset.ErrBufferBudget) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("NewBuffer while pinned = %v, want ErrBufferBudget", err)
	}

	// Both leases still observe intact Rust memory.
	if !bytes.Equal(lease1.Bytes(), pattern) {
		t.Fatal("lease1 bytes corrupted after deferred Free")
	}
	if !bytes.Equal(lease2.Bytes(), pattern) {
		t.Fatal("lease2 bytes corrupted after deferred Free")
	}

	// Releasing the first lease must keep memory and budget held for lease2.
	lease1.Release()
	if lease1.Bytes() != nil {
		t.Fatal("lease1.Bytes() should be nil after Release")
	}
	if !bytes.Equal(lease2.Bytes(), pattern) {
		t.Fatal("lease2 bytes corrupted after lease1.Release")
	}
	if b, err := h.NewBuffer(bufSize); !errors.Is(err, gusset.ErrBufferBudget) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("NewBuffer with one lease still active = %v, want ErrBufferBudget", err)
	}

	// Second Free must be a safe no-op.
	if err := buf.Free(); err != nil {
		t.Fatalf("second Free: %v", err)
	}

	// Releasing the final lease must invoke deferred BufFree and release budget once.
	lease2.Release()
	if lease2.Bytes() != nil {
		t.Fatal("lease2.Bytes() should be nil after Release")
	}

	// Budget is now fully available again (and not over-released).
	buf2, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer after final Release failed: %v", err)
	}
	if b, err := h.NewBuffer(1); !errors.Is(err, gusset.ErrBufferBudget) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("NewBuffer(1) over exact budget = %v, want ErrBufferBudget", err)
	}
	if err := buf2.Free(); err != nil {
		t.Fatalf("buf2.Free(): %v", err)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	finalLive, ok := livebytes.Settle(baseLive)
	if !ok {
		t.Fatalf("LiveBytes leak after deferred free: baseline=%d final=%d", baseLive, finalLive)
	}
}

func TestBufferPin_CloseWaitsForActiveLeases(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const bufSize = 32 * 1024
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	buf, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	pattern := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, bufSize/4)
	if _, err := buf.CopyFrom(pattern); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}

	lease1, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin 1: %v", err)
	}
	lease2, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin 2: %v", err)
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- h.Close()
	}()

	// Wait until Close has marked the handle closed (Pin starts failing with ErrClosed).
	deadline := time.Now().Add(5 * time.Second)
	for {
		l, err := buf.Pin()
		if err != nil {
			if !errors.Is(err, gusset.ErrClosed) {
				t.Fatalf("Pin during Close = %v, want ErrClosed", err)
			}
			break
		}
		l.Release()
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Close to mark handle closed")
		}
		runtime.Gosched()
	}

	// Close must not return while leases are held.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned early (%v) while two leases were active", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Both leases must still read intact bytes.
	if !bytes.Equal(lease1.Bytes(), pattern) {
		t.Fatal("lease1 bytes corrupted while Close is waiting")
	}
	if !bytes.Equal(lease2.Bytes(), pattern) {
		t.Fatal("lease2 bytes corrupted while Close is waiting")
	}

	// Release first lease: Close must still wait for lease2.
	lease1.Release()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned early (%v) while lease2 was still active", err)
	case <-time.After(30 * time.Millisecond):
	}
	if !bytes.Equal(lease2.Bytes(), pattern) {
		t.Fatal("lease2 bytes corrupted while Close is waiting")
	}

	// Release final lease: Close must complete promptly.
	lease2.Release()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after final lease released")
	}

	finalLive, ok := livebytes.Settle(baseLive)
	if !ok {
		t.Fatalf("LiveBytes leak after Close with active leases: baseline=%d final=%d", baseLive, finalLive)
	}
}

func TestBufferPin_CloseThenFreeThenRelease(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const bufSize = 16 * 1024
	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithBufferBudget(bufSize),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	buf, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	lease, err := buf.Pin()
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- h.Close()
	}()

	// Wait until Close has begun.
	deadline := time.Now().Add(5 * time.Second)
	for {
		l, err := buf.Pin()
		if err != nil {
			break
		}
		l.Release()
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Close to start")
		}
		runtime.Gosched()
	}

	// Free while Close is waiting must return immediately without deadlocking.
	if err := buf.Free(); err != nil {
		t.Fatalf("Free while Close waiting: %v", err)
	}

	// Release unblocks Close without deadlocking on cgoMu.
	lease.Release()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close deadlocked after Free+Release")
	}

	finalLive, ok := livebytes.Settle(baseLive)
	if !ok {
		t.Fatalf("LiveBytes leak: baseline=%d final=%d", baseLive, finalLive)
	}
}

func TestBufferPin_LeaseKeepsBufferAndHandleAliveAcrossGC(t *testing.T) {
	const bufSize = 16 * 1024
	pattern := bytes.Repeat([]byte{0x42}, bufSize)

	acquire := func() gusset.BufferLease {
		h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		buf, err := h.NewBuffer(bufSize)
		if err != nil {
			t.Fatalf("NewBuffer: %v", err)
		}
		if _, err := buf.CopyFrom(pattern); err != nil {
			t.Fatalf("CopyFrom: %v", err)
		}
		lease, err := buf.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		return lease
	}

	lease := acquire()
	for i := 0; i < 5; i++ {
		runtime.GC()
		runtime.Gosched()
	}

	if !bytes.Equal(lease.Bytes(), pattern) {
		t.Fatal("lease bytes corrupted after GC with Handle and Buffer unreachable")
	}
	lease.Release()
}

func TestBufferPin_LeakedLeaseUnblocksCloseOnGC(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	buf, err := h.NewBuffer(4096)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}

	func() {
		lease, err := buf.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		_ = lease.Bytes()
		// Intentionally leak lease without calling Release().
	}()

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- h.Close()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
			return
		default:
			if time.Now().After(deadline) {
				t.Fatal("Close did not unblock after GC of leaked BufferLease")
			}
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestBufferPin_ConcurrentStressRace(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const rounds = 20
	const bufSize = 8192
	const numBuffers = 8

	for r := 0; r < rounds; r++ {
		h, err := gusset.Open(
			gusset.WithPoolSize(2),
			gusset.WithBufferBudget(numBuffers*bufSize),
			gusset.WithDiagnosticEngine(),
		)
		if err != nil {
			t.Fatalf("round %d: Open: %v", r, err)
		}

		bufs := make([]*gusset.Buffer, numBuffers)
		for i := range bufs {
			b, err := h.NewBuffer(bufSize)
			if err != nil {
				t.Fatalf("round %d: NewBuffer[%d]: %v", r, i, err)
			}
			fill := bytes.Repeat([]byte{byte(i + 1)}, bufSize)
			if _, err := b.CopyFrom(fill); err != nil {
				t.Fatalf("round %d: CopyFrom[%d]: %v", r, i, err)
			}
			bufs[i] = b
		}

		start := make(chan struct{})
		var wg sync.WaitGroup

		// Readers using Pin/Bytes/Release and CopyTo.
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(gid int) {
				defer wg.Done()
				<-start
				dst := make([]byte, bufSize)
				for iter := 0; iter < 40; iter++ {
					b := bufs[(gid+iter)%numBuffers]
					if iter%2 == 0 {
						lease, err := b.Pin()
						if err != nil {
							if !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("round %d: Pin unexpected err: %v", r, err)
							}
							continue
						}
						data := lease.Bytes()
						if len(data) != bufSize {
							t.Errorf("round %d: len(data) = %d, want %d", r, len(data), bufSize)
						} else {
							// Touch first, middle, and last bytes while pinned.
							_ = data[0] ^ data[len(data)/2] ^ data[len(data)-1]
						}
						if iter%5 == 0 {
							runtime.Gosched()
						}
						lease.Release()
					} else {
						n, err := b.CopyTo(dst)
						if err != nil {
							if !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("round %d: CopyTo unexpected err: %v", r, err)
							}
							continue
						}
						if n != bufSize {
							t.Errorf("round %d: CopyTo n = %d, want %d", r, n, bufSize)
						}
					}
				}
			}(g)
		}

		// Writers using CopyFrom on the second half of buffers.
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(gid int) {
				defer wg.Done()
				<-start
				src := bytes.Repeat([]byte{byte(0x80 + gid)}, 256)
				for iter := 0; iter < 20; iter++ {
					b := bufs[numBuffers/2+(gid+iter)%(numBuffers/2)]
					_, err := b.CopyFrom(src)
					if err != nil && !errors.Is(err, gusset.ErrClosed) {
						t.Errorf("round %d: CopyFrom unexpected err: %v", r, err)
					}
				}
			}(g)
		}

		// Concurrent Buffer.Free goroutines.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < numBuffers/2; i++ {
				runtime.Gosched()
				if err := bufs[i].Free(); err != nil {
					t.Errorf("round %d: Free[%d]: %v", r, i, err)
				}
			}
		}()

		// Concurrent Handle.Close goroutine.
		closeErrCh := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Millisecond)
			closeErrCh <- h.Close()
		}()

		close(start)
		wg.Wait()

		if err := <-closeErrCh; err != nil {
			t.Fatalf("round %d: Close: %v", r, err)
		}

		// Free any buffers not yet freed (must be safe after Close).
		for _, b := range bufs {
			_ = b.Free()
		}
	}

	finalLive, ok := livebytes.Settle(baseLive)
	if !ok {
		t.Fatalf("LiveBytes leak after concurrent stress: baseline=%d final=%d", baseLive, finalLive)
	}
}
