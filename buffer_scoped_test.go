package gusset_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func TestBufferScoped_NilAndZeroReceiver(t *testing.T) {
	var nilBuf *gusset.Buffer
	if err := nilBuf.WithBytes(func([]byte) error {
		t.Fatal("callback must not run on nil receiver")
		return nil
	}); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.WithBytes(fn) = %v; want ErrNilBuffer", err)
	}
	if err := nilBuf.WithBytes(nil); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.WithBytes(nil) = %v; want ErrNilBuffer", err)
	}
	if n, err := nilBuf.CopyFrom([]byte("abc")); n != 0 || !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.CopyFrom = (%d, %v); want (0, ErrNilBuffer)", n, err)
	}
	if n, err := nilBuf.CopyTo(make([]byte, 4)); n != 0 || !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil.CopyTo = (%d, %v); want (0, ErrNilBuffer)", n, err)
	}

	zeroBuf := &gusset.Buffer{}
	if err := zeroBuf.WithBytes(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("zero.WithBytes(nil) = %v; want ErrBadArg", err)
	}
	if err := zeroBuf.WithBytes(func([]byte) error {
		t.Fatal("callback must not run on zero-value Buffer")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("zero.WithBytes(fn) = %v; want ErrClosed", err)
	}
	if n, err := zeroBuf.CopyFrom([]byte("abc")); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("zero.CopyFrom = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if n, err := zeroBuf.CopyTo(make([]byte, 4)); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("zero.CopyTo = (%d, %v); want (0, ErrClosed)", n, err)
	}
}

func TestBufferScoped_NilCallback(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	rustBuf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	defer rustBuf.Free()
	if rustBuf.ID() == 0 {
		t.Fatalf("expected Rust-backed buffer with non-zero ID")
	}
	if err := rustBuf.WithBytes(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("rustBuf.WithBytes(nil) = %v; want ErrBadArg", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	goBuf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer: %v", err)
	}
	defer goBuf.Free()
	if goBuf.ID() != 0 {
		t.Fatalf("expected Go-owned buffer with ID == 0, got %d", goBuf.ID())
	}
	if err := goBuf.WithBytes(nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("goBuf.WithBytes(nil) = %v; want ErrBadArg", err)
	}
}

func TestBufferScoped_RustBackedLifecycle(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	const bufLen = 8192
	in, err := h.NewBuffer(bufLen)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	if in.ID() == 0 {
		t.Fatalf("expected non-zero ID for Rust-backed buffer")
	}

	// CopyFrom: shorter, exact, longer, empty/nil.
	short := []byte{0, 0xAA, 0xBB, 0xCC}
	n, err := in.CopyFrom(short)
	if err != nil || n != len(short) {
		t.Fatalf("CopyFrom(short) = (%d, %v); want (%d, nil)", n, err, len(short))
	}
	n, err = in.CopyFrom(nil)
	if err != nil || n != 0 {
		t.Fatalf("CopyFrom(nil) = (%d, %v); want (0, nil)", n, err)
	}

	payload := make([]byte, bufLen)
	payload[0] = 0 // diagnostic echo mode
	for i := 1; i < len(payload); i++ {
		payload[i] = byte(i*31 + 7)
	}
	oversized := append(append([]byte(nil), payload...), 0xFF, 0xEE)
	n, err = in.CopyFrom(oversized)
	if err != nil || n != bufLen {
		t.Fatalf("CopyFrom(oversized) = (%d, %v); want (%d, nil)", n, err, bufLen)
	}

	// CopyTo: shorter, exact, longer, nil.
	dstShort := make([]byte, 16)
	n, err = in.CopyTo(dstShort)
	if err != nil || n != len(dstShort) || !bytes.Equal(dstShort, payload[:16]) {
		t.Fatalf("CopyTo(short) = (%d, %v), match=%v", n, err, bytes.Equal(dstShort, payload[:16]))
	}
	dstLong := make([]byte, bufLen+32)
	n, err = in.CopyTo(dstLong)
	if err != nil || n != bufLen || !bytes.Equal(dstLong[:bufLen], payload) {
		t.Fatalf("CopyTo(long) = (%d, %v), match=%v", n, err, bytes.Equal(dstLong[:bufLen], payload))
	}
	n, err = in.CopyTo(nil)
	if err != nil || n != 0 {
		t.Fatalf("CopyTo(nil) = (%d, %v); want (0, nil)", n, err)
	}

	// WithBytes: error propagation and in-place read/write.
	sentinel := errors.New("callback error")
	if err := in.WithBytes(func(b []byte) error {
		if len(b) != bufLen || !bytes.Equal(b, payload) {
			t.Fatalf("WithBytes saw unexpected slice len=%d", len(b))
		}
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("WithBytes error = %v; want %v", err, sentinel)
	}

	// End-to-end CallBuffer using CopyFrom -> CallBuffer -> CopyTo / WithBytes.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	defer out.Free()
	if out.ID() == 0 {
		t.Fatalf("expected Rust-backed output buffer for %d-byte result", bufLen)
	}

	got := make([]byte, bufLen)
	n, err = out.CopyTo(got)
	if err != nil || n != bufLen || !bytes.Equal(got, payload) {
		t.Fatalf("out.CopyTo = (%d, %v), match=%v", n, err, bytes.Equal(got, payload))
	}
	if err := out.WithBytes(func(b []byte) error {
		if !bytes.Equal(b, payload) {
			t.Fatalf("out.WithBytes content mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("out.WithBytes: %v", err)
	}

	// After Buffer.Free: all three methods must return ErrClosed without running fn or writing dst.
	if err := in.Free(); err != nil {
		t.Fatalf("in.Free: %v", err)
	}
	if err := in.WithBytes(func([]byte) error {
		t.Fatal("callback must not run on freed buffer")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.WithBytes = %v; want ErrClosed", err)
	}
	if n, err := in.CopyFrom(payload); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.CopyFrom = (%d, %v); want (0, ErrClosed)", n, err)
	}
	sentinelDst := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	if n, err := in.CopyTo(sentinelDst); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed.CopyTo = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if !bytes.Equal(sentinelDst, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Fatalf("freed.CopyTo modified dst: %x", sentinelDst)
	}

	// After Handle.Close: all three methods on a live buffer must return ErrClosed.
	buf2, err := h.NewBuffer(4096)
	if err != nil {
		t.Fatalf("NewBuffer(buf2): %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := buf2.WithBytes(func([]byte) error {
		t.Fatal("callback must not run after Handle.Close")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.WithBytes = %v; want ErrClosed", err)
	}
	if n, err := buf2.CopyFrom(short); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.CopyFrom = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if n, err := buf2.CopyTo(sentinelDst); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed.CopyTo = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if !bytes.Equal(sentinelDst, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Fatalf("closed.CopyTo modified dst: %x", sentinelDst)
	}
}

func TestBufferScoped_GoOwnedBuffer(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Small result (<= 4 KiB) produces a Go-owned Buffer (ID() == 0).
	req := []byte{0, 'h', 'e', 'l', 'l', 'o', ' ', 'g', 'u', 's', 's', 'e', 't'}
	ticket, err := h.Submit(ctx, req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	buf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer: %v", err)
	}
	if buf.ID() != 0 {
		t.Fatalf("expected Go-owned buffer with ID == 0, got %d", buf.ID())
	}

	// CopyTo
	dst := make([]byte, len(req))
	n, err := buf.CopyTo(dst)
	if err != nil || n != len(req) || !bytes.Equal(dst, req) {
		t.Fatalf("goBuf.CopyTo = (%d, %v), got=%q want=%q", n, err, dst, req)
	}

	// CopyFrom
	replacement := []byte{0, 'W', 'O', 'R', 'L', 'D'}
	n, err = buf.CopyFrom(replacement)
	if err != nil || n != len(replacement) {
		t.Fatalf("goBuf.CopyFrom = (%d, %v); want (%d, nil)", n, err, len(replacement))
	}

	// WithBytes
	wantErr := errors.New("go-owned callback err")
	if err := buf.WithBytes(func(b []byte) error {
		if !bytes.Equal(b[:len(replacement)], replacement) {
			t.Fatalf("goBuf.WithBytes prefix mismatch: got %x want %x", b[:len(replacement)], replacement)
		}
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("goBuf.WithBytes = %v; want %v", err, wantErr)
	}

	// Free Go-owned buffer and verify ErrClosed.
	if err := buf.Free(); err != nil {
		t.Fatalf("goBuf.Free: %v", err)
	}
	if err := buf.WithBytes(func([]byte) error {
		t.Fatal("callback must not run on freed Go-owned buffer")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed goBuf.WithBytes = %v; want ErrClosed", err)
	}
	if n, err := buf.CopyFrom(req); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed goBuf.CopyFrom = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if n, err := buf.CopyTo(dst); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("freed goBuf.CopyTo = (%d, %v); want (0, ErrClosed)", n, err)
	}

	// Zero-byte Go-owned buffer and Handle.Close check.
	ticketEmpty, err := h.Submit(ctx, []byte{})
	if err != nil {
		t.Fatalf("Submit(empty): %v", err)
	}
	emptyBuf, err := h.WaitBuffer(ctx, ticketEmpty)
	if err != nil {
		t.Fatalf("WaitBuffer(empty): %v", err)
	}
	if emptyBuf.ID() != 0 {
		t.Fatalf("expected ID == 0 for empty buffer, got %d", emptyBuf.ID())
	}
	if err := emptyBuf.WithBytes(func(b []byte) error {
		if len(b) != 0 {
			t.Fatalf("expected 0-length slice, got %d", len(b))
		}
		return nil
	}); err != nil {
		t.Fatalf("emptyBuf.WithBytes: %v", err)
	}
	if n, err := emptyBuf.CopyFrom([]byte{1, 2}); err != nil || n != 0 {
		t.Fatalf("emptyBuf.CopyFrom = (%d, %v); want (0, nil)", n, err)
	}
	if n, err := emptyBuf.CopyTo(make([]byte, 2)); err != nil || n != 0 {
		t.Fatalf("emptyBuf.CopyTo = (%d, %v); want (0, nil)", n, err)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := emptyBuf.WithBytes(func([]byte) error {
		t.Fatal("callback must not run after Close on Go-owned buffer")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed goBuf.WithBytes = %v; want ErrClosed", err)
	}
	if n, err := emptyBuf.CopyFrom(req); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed goBuf.CopyFrom = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if n, err := emptyBuf.CopyTo(dst); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed goBuf.CopyTo = (%d, %v); want (0, ErrClosed)", n, err)
	}
}

func TestBufferScoped_CallbackPanicReleasesLocks(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	check := func(name string, buf *gusset.Buffer) {
		t.Helper()
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = buf.WithBytes(func([]byte) error {
				panic("boom")
			})
		}()
		if recovered != "boom" {
			t.Fatalf("%s: expected panic 'boom', got %v", name, recovered)
		}
		// Locks must have been released on unwind so subsequent calls and Free succeed.
		if err := buf.WithBytes(func([]byte) error { return nil }); err != nil {
			t.Fatalf("%s: WithBytes after panic = %v; want nil", name, err)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("%s: Free after panic = %v; want nil", name, err)
		}
	}

	rustBuf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	check("rust-backed", rustBuf)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	goBuf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer: %v", err)
	}
	check("go-owned", goBuf)
}

func TestBufferScoped_DoesNotBlockBehindClose(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	buf, err := h.NewBuffer(64)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	if _, err := h.Submit(context.Background(), []byte{9, 200}); err != nil { // 2s job ignoring cancel
		t.Fatalf("Submit: %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		_ = h.Close()
		close(closed)
	}()

	// Wait until Close has set the closed latch.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		_, err := h.Submit(ctx, []byte{0})
		cancel()
		if err != nil && strings.Contains(err.Error(), "closed") {
			break
		}
	}

	start := time.Now()
	if err := buf.WithBytes(func([]byte) error {
		t.Fatal("WithBytes callback ran while handle is closing")
		return nil
	}); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("WithBytes during Close = %v; want ErrClosed", err)
	}
	if n, err := buf.CopyFrom([]byte("abc")); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("CopyFrom during Close = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if n, err := buf.CopyTo(make([]byte, 8)); n != 0 || !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("CopyTo during Close = (%d, %v); want (0, ErrClosed)", n, err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("scoped buffer methods blocked %v behind Close", took)
	}
	<-closed
}

func TestBufferScoped_ConcurrentFreeAndCloseRace(t *testing.T) {
	t.Run("ConcurrentFree", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		const rounds = 40
		const workers = 6
		src := bytes.Repeat([]byte{0x5A}, 8192)

		for r := range rounds {
			var buf *gusset.Buffer
			if r%3 == 0 {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3, 4, 5, 6, 7})
				if err != nil {
					cancel()
					t.Fatalf("Submit: %v", err)
				}
				buf, err = h.WaitBuffer(ctx, ticket)
				cancel()
				if err != nil {
					t.Fatalf("WaitBuffer: %v", err)
				}
			} else {
				buf, err = h.NewBuffer(8192)
				if err != nil {
					t.Fatalf("NewBuffer: %v", err)
				}
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			for w := range workers {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					dst := make([]byte, 8192)
					<-start
					for i := range 50 {
						switch (id + i) % 3 {
						case 0:
							if err := buf.WithBytes(func(b []byte) error {
								if len(b) > 0 {
									b[0] = byte(id)
									_ = b[len(b)-1]
								}
								return nil
							}); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("WithBytes unexpected error: %v", err)
								return
							}
						case 1:
							if _, err := buf.CopyFrom(src); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("CopyFrom unexpected error: %v", err)
								return
							}
						case 2:
							if _, err := buf.CopyTo(dst); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("CopyTo unexpected error: %v", err)
								return
							}
						}
					}
				}(w)
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = buf.Free()
			}()

			close(start)
			wg.Wait()
		}
	})

	t.Run("ConcurrentClose", func(t *testing.T) {
		const rounds = 20
		const workers = 6
		src := bytes.Repeat([]byte{0xA5}, 8192)

		for range rounds {
			h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			rustBuf, err := h.NewBuffer(8192)
			if err != nil {
				_ = h.Close()
				t.Fatalf("NewBuffer: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3, 4, 5, 6, 7})
			if err != nil {
				cancel()
				_ = h.Close()
				t.Fatalf("Submit: %v", err)
			}
			goBuf, err := h.WaitBuffer(ctx, ticket)
			cancel()
			if err != nil {
				_ = h.Close()
				t.Fatalf("WaitBuffer: %v", err)
			}

			bufs := []*gusset.Buffer{rustBuf, goBuf}
			start := make(chan struct{})
			var wg sync.WaitGroup

			for w := range workers {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					dst := make([]byte, 8192)
					<-start
					for i := range 60 {
						b := bufs[(id+i)%len(bufs)]
						switch (id + i) % 3 {
						case 0:
							if err := b.WithBytes(func(data []byte) error {
								if len(data) > 0 {
									data[0] = byte(i)
									_ = data[len(data)-1]
								}
								return nil
							}); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("WithBytes unexpected error: %v", err)
								return
							}
						case 1:
							if _, err := b.CopyFrom(src); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("CopyFrom unexpected error: %v", err)
								return
							}
						case 2:
							if _, err := b.CopyTo(dst); err != nil && !errors.Is(err, gusset.ErrClosed) {
								t.Errorf("CopyTo unexpected error: %v", err)
								return
							}
						}
					}
				}(w)
			}

			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_ = h.Close()
			}()
			go func() {
				defer wg.Done()
				<-start
				_ = rustBuf.Free()
				_ = goBuf.Free()
			}()

			close(start)
			wg.Wait()
		}
	})
}
