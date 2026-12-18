package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestPitfall_WriteFromAndReadIntoRaceClose races Buffer.WriteFrom and
// Buffer.ReadInto against Handle.Close under -race and GOGC=1. Because both
// methods hold cgoMu.RLock and b.mu.Lock across the copy and never expose
// b.data, neither can observe freed Rust memory or race Close.
func TestPitfall_WriteFromAndReadIntoRaceClose(t *testing.T) {
	const rounds = 40
	const bufSize = 8192

	src := make([]byte, bufSize)
	for i := range src {
		src[i] = byte(i%251) + 1
	}
	src[0] = 0

	for r := 0; r < rounds; r++ {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("round %d: Open failed: %v", r, err)
		}
		buf, err := h.NewBuffer(bufSize)
		if err != nil {
			_ = h.Close()
			t.Fatalf("round %d: NewBuffer failed: %v", r, err)
		}
		if err := buf.WriteFrom(src); err != nil {
			_ = buf.Free()
			_ = h.Close()
			t.Fatalf("round %d: initial WriteFrom failed: %v", r, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup

		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 64; i++ {
					if err := buf.WriteFrom(src); err != nil {
						if !errors.Is(err, gusset.ErrClosed) {
							t.Errorf("unexpected WriteFrom error during Close race: %v", err)
						}
						return
					}
				}
			}()
		}

		for rd := 0; rd < 4; rd++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dst := make([]byte, bufSize)
				<-start
				for i := 0; i < 64; i++ {
					n, err := buf.ReadInto(dst)
					if err != nil {
						if !errors.Is(err, gusset.ErrClosed) {
							t.Errorf("unexpected ReadInto error during Close race: %v", err)
						}
						return
					}
					if n != bufSize {
						t.Errorf("short ReadInto: got %d, want %d", n, bufSize)
						return
					}
					if !bytes.Equal(dst, src) {
						t.Errorf("corrupted bytes read during Close race")
						return
					}
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = h.Close()
		}()

		close(start)
		wg.Wait()

		// Post-close calls must fail with ErrClosed.
		if err := buf.WriteFrom(src); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("round %d: post-close WriteFrom = %v, want ErrClosed", r, err)
		}
		if _, err := buf.ReadInto(make([]byte, 16)); !errors.Is(err, gusset.ErrClosed) {
			t.Fatalf("round %d: post-close ReadInto = %v, want ErrClosed", r, err)
		}
		_ = buf.Free()
	}
}

// TestPitfall_WriteFromRefusedWhileInFlight verifies that Buffer.WriteFrom
// returns ErrBufferInFlight while a submitted job is reading the buffer, that
// Buffer.ReadInto still succeeds while in flight, and that WriteFrom succeeds
// again once Wait completes.
func TestPitfall_WriteFromRefusedWhileInFlight(t *testing.T) {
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

	// Diagnostic mode 5: sleep 15 * 10ms = 150ms checking ctx.check().
	payload := make([]byte, 8192)
	payload[0] = 5
	payload[1] = 15
	if err := buf.WriteFrom(payload); err != nil {
		t.Fatalf("WriteFrom before Submit failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ticket, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	// While the job is in flight, WriteFrom must refuse with ErrBufferInFlight.
	if err := buf.WriteFrom(payload); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("WriteFrom while in flight = %v, want ErrBufferInFlight", err)
	}

	// Reading while in flight is safe and must succeed.
	peek := make([]byte, 2)
	n, err := buf.ReadInto(peek)
	if err != nil || n != 2 || peek[0] != 5 || peek[1] != 15 {
		t.Fatalf("ReadInto while in flight = (%d, %v, %v), want (2, nil, [5 15])", n, err, peek)
	}

	res, err := h.Wait(ctx, ticket)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if !bytes.Equal(res, []byte{5, 0}) {
		t.Fatalf("unexpected Wait result: %v", res)
	}

	// Immediately after Wait returns, the buffer is no longer in flight.
	payload[0] = 0
	if err := buf.WriteFrom(payload); err != nil {
		t.Fatalf("WriteFrom after Wait failed: %v", err)
	}
}

// TestPitfall_WithBufferBudgetEvictsIdlePooledBuffers verifies that pooled
// scratch buffers from Handle.CallPooled are accounted against WithBufferBudget
// and Stats().LiveBytes, are evicted cleanly when NewBuffer needs budget
// headroom, and are completely freed on Handle.Close().
func TestPitfall_WithBufferBudgetEvictsIdlePooledBuffers(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const budget = 128 * 1024
	const pooledSize = 64 * 1024
	const newBufSize = 96 * 1024

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithBufferBudget(budget),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	payload := make([]byte, pooledSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	payload[0] = 0 // mode 0: echo

	ctx := context.Background()
	out, err := h.CallPooled(ctx, payload)
	if err != nil {
		_ = h.Close()
		t.Fatalf("CallPooled failed: %v", err)
	}
	if !bytes.Equal(out, payload) {
		_ = h.Close()
		t.Fatalf("CallPooled echoed wrong bytes")
	}

	// The 64 KiB scratch buffer is now idle in the pool, so LiveBytes includes it.
	if live := gusset.Stats().LiveBytes; live < baseLive+pooledSize {
		_ = h.Close()
		t.Fatalf("expected pooled buffer in Stats().LiveBytes (>= %d), got %d", baseLive+pooledSize, live)
	}

	// NewBuffer(96 KiB) needs 96 KiB out of 128 KiB budget. Without eviction
	// of the idle 64 KiB pooled buffer, 64 + 96 > 128 would fail with ErrBufferBudget.
	buf, err := h.NewBuffer(newBufSize)
	if err != nil {
		_ = h.Close()
		t.Fatalf("NewBuffer(%d) failed instead of evicting idle pooled buffer: %v", newBufSize, err)
	}

	// With 96 KiB live in buf, a 64 KiB NewBuffer must still fail with ErrBufferBudget.
	if extra, err := h.NewBuffer(pooledSize); !errors.Is(err, gusset.ErrBufferBudget) {
		if extra != nil {
			_ = extra.Free()
		}
		_ = buf.Free()
		_ = h.Close()
		t.Fatalf("NewBuffer(%d) over budget = %v, want ErrBufferBudget", pooledSize, err)
	}

	if err := buf.Free(); err != nil {
		_ = h.Close()
		t.Fatalf("buf.Free failed: %v", err)
	}

	// Re-populate the pool, then close the handle and verify LiveBytes returns to baseline.
	if _, err := h.CallPooled(ctx, payload); err != nil {
		_ = h.Close()
		t.Fatalf("second CallPooled failed: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if got, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("Stats().LiveBytes did not return to baseline %d after Close: got %d", baseLive, got)
	}
}

func TestBuffer_WriteFromAndReadIntoEdgeCases(t *testing.T) {
	// Nil receiver.
	var nilBuf *gusset.Buffer
	if err := nilBuf.WriteFrom([]byte{1}); !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil WriteFrom = %v, want ErrNilBuffer", err)
	}
	if n, err := nilBuf.ReadInto(make([]byte, 4)); n != 0 || !errors.Is(err, gusset.ErrNilBuffer) {
		t.Fatalf("nil ReadInto = (%d, %v), want (0, ErrNilBuffer)", n, err)
	}

	// Uninitialized Buffer struct.
	uninit := &gusset.Buffer{}
	if err := uninit.WriteFrom([]byte{1}); err == nil {
		t.Fatalf("uninit WriteFrom succeeded, want error")
	}
	if _, err := uninit.ReadInto(make([]byte, 4)); err == nil {
		t.Fatalf("uninit ReadInto succeeded, want error")
	}

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	buf, err := h.NewBuffer(16)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}

	// Oversized WriteFrom must fail with ErrBadArg.
	if err := buf.WriteFrom(make([]byte, 17)); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("oversized WriteFrom = %v, want ErrBadArg", err)
	}

	// Exact write and partial + full ReadInto.
	want := []byte("0123456789abcdef")
	if err := buf.WriteFrom(want); err != nil {
		t.Fatalf("WriteFrom failed: %v", err)
	}
	shortDst := make([]byte, 6)
	if n, err := buf.ReadInto(shortDst); err != nil || n != 6 || string(shortDst) != "012345" {
		t.Fatalf("short ReadInto = (%d, %v, %q), want (6, nil, \"012345\")", n, err, shortDst)
	}
	fullDst := make([]byte, 32)
	if n, err := buf.ReadInto(fullDst); err != nil || n != 16 || !bytes.Equal(fullDst[:n], want) {
		t.Fatalf("full ReadInto = (%d, %v, %q), want (16, nil, %q)", n, err, fullDst[:n], want)
	}

	// Freed buffer must refuse both WriteFrom and ReadInto.
	if err := buf.Free(); err != nil {
		t.Fatalf("Free failed: %v", err)
	}
	if err := buf.WriteFrom([]byte{1}); err == nil {
		t.Fatalf("freed WriteFrom succeeded, want error")
	}
	if _, err := buf.ReadInto(fullDst); err == nil {
		t.Fatalf("freed ReadInto succeeded, want error")
	}

	// Go-heap (id == 0) result buffer from WaitBuffer must also support ReadInto/WriteFrom.
	ctx := context.Background()
	ticket, err := h.Submit(ctx, []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	heapBuf, err := h.WaitBuffer(ctx, ticket)
	if err != nil {
		t.Fatalf("WaitBuffer failed: %v", err)
	}
	defer heapBuf.Free()
	if heapBuf.ID() != 0 {
		t.Fatalf("expected id-0 heap buffer, got id %d", heapBuf.ID())
	}
	got := make([]byte, 4)
	if n, err := heapBuf.ReadInto(got); err != nil || n != 4 || !bytes.Equal(got, []byte{0, 1, 2, 3}) {
		t.Fatalf("heapBuf.ReadInto = (%d, %v, %v), want (4, nil, [0 1 2 3])", n, err, got)
	}
	if err := heapBuf.WriteFrom([]byte{0, 9, 8, 7}); err != nil {
		t.Fatalf("heapBuf.WriteFrom failed: %v", err)
	}
	if n, err := heapBuf.ReadInto(got); err != nil || n != 4 || !bytes.Equal(got, []byte{0, 9, 8, 7}) {
		t.Fatalf("heapBuf.ReadInto after WriteFrom = (%d, %v, %v), want (4, nil, [0 9 8 7])", n, err, got)
	}
}

func TestHandle_CallPooled(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	// Nil handle and nil context checks.
	var nilH *gusset.Handle
	if _, err := nilH.CallPooled(context.Background(), []byte{0}); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil Handle.CallPooled = %v, want ErrNilHandle", err)
	}

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	//lint:ignore SA1012 intentionally testing nil context refusal
	if _, err := h.CallPooled(nil, []byte{0}); !errors.Is(err, gusset.ErrNilContext) {
		_ = h.Close()
		t.Fatalf("nil ctx CallPooled = %v, want ErrNilContext", err)
	}

	ctx := context.Background()

	// 1. Small inline payload (<= 4096B) routes to Call path.
	small := make([]byte, 4096)
	for i := range small {
		small[i] = byte(i)
	}
	small[0] = 0
	got, err := h.CallPooled(ctx, small)
	if err != nil || !bytes.Equal(got, small) {
		_ = h.Close()
		t.Fatalf("CallPooled(4096B) = (len %d, %v)", len(got), err)
	}

	// 2. Pooled payload (4097B and 64KiB): verify exact echo and pool reuse.
	for _, sz := range []int{4097, 64 * 1024} {
		payload := make([]byte, sz)
		for i := range payload {
			payload[i] = byte(i ^ 0x5A)
		}
		payload[0] = 0

		// Warm up the pool for this size.
		got, err := h.CallPooled(ctx, payload)
		if err != nil || !bytes.Equal(got, payload) {
			_ = h.Close()
			t.Fatalf("CallPooled(%dB) warm failed: err=%v len=%d", sz, err, len(got))
		}
		// Repeated calls reuse the pooled buffer without growing LiveBytes.
		liveAfterWarm := gusset.Stats().LiveBytes
		for i := 0; i < 10; i++ {
			payload[1] = byte(i)
			got, err := h.CallPooled(ctx, payload)
			if err != nil || !bytes.Equal(got, payload) {
				_ = h.Close()
				t.Fatalf("CallPooled(%dB) iter %d failed: err=%v", sz, i, err)
			}
		}
		if liveAfterLoop := gusset.Stats().LiveBytes; liveAfterLoop > liveAfterWarm {
			_ = h.Close()
			t.Fatalf("CallPooled(%dB) leaked pooled buffers: live grew from %d to %d", sz, liveAfterWarm, liveAfterLoop)
		}
	}

	// 3. Oversized payload (> 1 MiB pool ceiling) still succeeds and frees immediately.
	oversized := make([]byte, (1<<20)+128)
	oversized[0] = 0
	oversized[len(oversized)-1] = 0xAB
	liveBeforeOver := gusset.Stats().LiveBytes
	got, err = h.CallPooled(ctx, oversized)
	if err != nil || !bytes.Equal(got, oversized) {
		_ = h.Close()
		t.Fatalf("CallPooled(oversized) failed: err=%v len=%d", err, len(got))
	}
	if liveAfterOver := gusset.Stats().LiveBytes; liveAfterOver > liveBeforeOver {
		_ = h.Close()
		t.Fatalf("oversized CallPooled was pooled instead of freed: live %d -> %d", liveBeforeOver, liveAfterOver)
	}

	// 4. Concurrent CallPooled under multiple goroutines.
	var wg sync.WaitGroup
	var errs atomic.Int32
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			p := make([]byte, 8192)
			for i := range p {
				p[i] = byte(i + gid)
			}
			p[0] = 0
			for i := 0; i < 20; i++ {
				p[1] = byte(i)
				out, err := h.CallPooled(ctx, p)
				if err != nil || !bytes.Equal(out, p) {
					errs.Add(1)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if errs.Load() != 0 {
		_ = h.Close()
		t.Fatalf("concurrent CallPooled had %d failures", errs.Load())
	}

	// 5. Cancelled/timed-out CallPooled frees its buffer instead of recycling it.
	slowPayload := make([]byte, 4101)
	slowPayload[0] = 5
	slowPayload[1] = 30 // 300ms
	shortCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	_, err = h.CallPooled(shortCtx, slowPayload)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		_ = h.Close()
		t.Fatalf("timed-out CallPooled = %v, want DeadlineExceeded", err)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("Stats().LiveBytes did not return to baseline %d after Close: got %d", baseLive, got)
	}
}
