package gusset_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func diagAsyncSleepPayload(ms uint16) []byte {
	b := make([]byte, 3)
	b[0] = 19 // DIAG_MODE_ASYNC_SLEEP
	binary.LittleEndian.PutUint16(b[1:3], ms)
	return b
}

func diagStreamChunksPayload(count uint16, chunkSize uint32) []byte {
	b := make([]byte, 7)
	b[0] = 0 // DiagnosticStream mode 0: count (u16 LE) chunks of chunkSize (u32 LE) bytes
	binary.LittleEndian.PutUint16(b[1:3], count)
	binary.LittleEndian.PutUint32(b[3:7], chunkSize)
	return b
}

func TestWithMaxInFlightValidation(t *testing.T) {
	for _, bad := range []int{0, -1, gusset.MaxInFlight + 1} {
		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithMaxInFlight(bad))
		if err == nil {
			_ = h.Close()
			t.Fatalf("WithMaxInFlight(%d): expected ErrBadArg, got nil", bad)
		}
		if !errors.Is(err, gusset.ErrBadArg) {
			t.Fatalf("WithMaxInFlight(%d): expected ErrBadArg, got %v", bad, err)
		}
	}
}

func TestStream_NextAndNextBufferAndEmptyChunk(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Small inline chunks via Next.
	st, err := h.Stream(ctx, diagStreamChunksPayload(4, 32))
	if err != nil {
		t.Fatalf("Stream(small): %v", err)
	}
	for i := 0; i < 4; i++ {
		chunk, err := st.Next(ctx)
		if err != nil {
			t.Fatalf("Next %d: %v", i, err)
		}
		if len(chunk) != 32 {
			t.Fatalf("Next %d: want len 32, got %d", i, len(chunk))
		}
		want := bytes.Repeat([]byte{byte(i)}, 32)
		if !bytes.Equal(chunk, want) {
			t.Fatalf("Next %d: payload mismatch", i)
		}
	}
	if chunk, err := st.Next(ctx); !errors.Is(err, io.EOF) || chunk != nil {
		t.Fatalf("after 4 chunks: want (nil, io.EOF), got (%v, %v)", chunk, err)
	}
	// Idempotent Close after EOF.
	if err := st.Close(); err != nil {
		t.Fatalf("Close after EOF: %v", err)
	}

	// 2. Large (>4 KiB) zero-copy BufferAlloc chunks via NextBuffer.
	stLarge, err := h.Stream(ctx, diagStreamChunksPayload(3, 16*1024))
	if err != nil {
		t.Fatalf("Stream(large): %v", err)
	}
	defer stLarge.Close()

	for i := 0; i < 3; i++ {
		buf, err := stLarge.NextBuffer(ctx)
		if err != nil {
			t.Fatalf("NextBuffer %d: %v", i, err)
		}
		if len(buf.Bytes()) != 16*1024 {
			_ = buf.Free()
			t.Fatalf("NextBuffer %d: want len 16384, got %d", i, len(buf.Bytes()))
		}
		if buf.Bytes()[0] != byte(i) || buf.Bytes()[len(buf.Bytes())-1] != byte(i) {
			_ = buf.Free()
			t.Fatalf("NextBuffer %d: content mismatch", i)
		}
		if err := buf.Free(); err != nil {
			t.Fatalf("buf.Free %d: %v", i, err)
		}
	}
	if buf, err := stLarge.NextBuffer(ctx); !errors.Is(err, io.EOF) || buf != nil {
		t.Fatalf("large stream EOF: want (nil, io.EOF), got (%v, %v)", buf, err)
	}

	// 3. Zero-byte non-EOF chunk must NOT be misclassified as io.EOF (mode 3).
	stEmpty, err := h.Stream(ctx, []byte{3})
	if err != nil {
		t.Fatalf("Stream(empty-chunk): %v", err)
	}
	defer stEmpty.Close()

	c0, err := stEmpty.Next(ctx)
	if err != nil || len(c0) != 0 {
		t.Fatalf("0-byte chunk: want (empty, nil), got (%v, %v)", c0, err)
	}
	c1, err := stEmpty.Next(ctx)
	if err != nil || string(c1) != "after-empty" {
		t.Fatalf("post-empty chunk: want (after-empty, nil), got (%q, %v)", string(c1), err)
	}
	if _, err := stEmpty.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("final EOF: want io.EOF, got %v", err)
	}
}

// TestAsyncDispatch_256ConcurrentJobsOn4Workers verifies that 256 simultaneous
// async I/O jobs execute concurrently on a 4-worker handle while keeping OS
// thread count bounded under R11, and that context cancellation wakes all 256
// futures immediately.
func TestAsyncDispatch_256ConcurrentJobsOn4Workers(t *testing.T) {
	const (
		poolSize = 4
		jobs     = 256
	)

	h, err := gusset.Open(
		gusset.WithPoolSize(poolSize),
		gusset.WithMaxInFlight(jobs),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Warm up workers and async runtime before sampling baseline threads.
	warmCtx, warmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := h.Call(warmCtx, diagAsyncSleepPayload(1)); err != nil {
		warmCancel()
		t.Fatalf("warmup Call: %v", err)
	}
	warmCancel()

	baseThreads := gusset.Threads()

	// Phase 1: 256 concurrent 40ms async I/O sleeps on 4 workers.
	// If workers were blocked synchronously, 256/4 * 40ms = 2.56s+.
	// Async dispatch completes all 256 in ~40-250ms with bounded threads.
	start := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, jobs)
	peakThreads := baseThreads

	var mu sync.Mutex
	payload40 := diagAsyncSleepPayload(40)
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out, err := h.Call(ctx, payload40)
			if err != nil {
				errCh <- err
				return
			}
			if len(out) != 1 || out[0] != 19 {
				errCh <- errors.New("unexpected async output")
			}
		}()
	}

	// Sample thread count while all 256 jobs are in flight.
	for i := 0; i < 4; i++ {
		time.Sleep(10 * time.Millisecond)
		if cur := gusset.Threads(); cur > 0 {
			mu.Lock()
			if cur > peakThreads {
				peakThreads = cur
			}
			mu.Unlock()
		}
	}

	wg.Wait()
	close(errCh)
	elapsed := time.Since(start)

	for err := range errCh {
		t.Fatalf("concurrent async job failed: %v", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("256 concurrent 40ms async jobs took %v (workers appear blocked synchronously)", elapsed)
	}
	if baseThreads > 0 && peakThreads > 0 {
		delta := peakThreads - baseThreads
		// R11 bound: 256 concurrent jobs must never cause Go to spawn 256 OS threads.
		if delta > 32 {
			t.Fatalf("R11 violation: OS threads grew by %d (base=%d peak=%d) during 256 async jobs", delta, baseThreads, peakThreads)
		}
		t.Logf("256 async jobs on 4 workers: elapsed=%v threads base=%d peak=%d delta=%d", elapsed, baseThreads, peakThreads, delta)
	}

	// Phase 2: Immediate cancellation of 256 simultaneous long-sleeping async jobs.
	cancelCtx, cancelAll := context.WithCancel(context.Background())
	payloadLong := diagAsyncSleepPayload(10_000) // 10s
	cancelErrs := make(chan error, jobs)
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.Call(cancelCtx, payloadLong)
			cancelErrs <- err
		}()
	}

	time.Sleep(30 * time.Millisecond)
	cancelStart := time.Now()
	cancelAll()
	wg.Wait()
	cancelElapsed := time.Since(cancelStart)
	close(cancelErrs)

	if cancelElapsed > time.Second {
		t.Fatalf("cancelling 256 in-flight async jobs took %v (expected immediate wake)", cancelElapsed)
	}
	for err := range cancelErrs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on cancelled async job, got %v", err)
		}
	}
	t.Logf("cancelled 256 in-flight async jobs in %v", cancelElapsed)
}
