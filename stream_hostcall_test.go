package gusset_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func mode19Payload(chunks, chunkSize uint16, seed byte, delayUs uint16) []byte {
	var b [8]byte
	b[0] = 19
	binary.LittleEndian.PutUint16(b[1:3], chunks)
	binary.LittleEndian.PutUint16(b[3:5], chunkSize)
	b[5] = seed
	binary.LittleEndian.PutUint16(b[6:8], delayUs)
	return b[:]
}

func mode20Payload(hostOp uint32, submode byte, payload []byte) []byte {
	b := make([]byte, 6+len(payload))
	b[0] = 20
	binary.LittleEndian.PutUint32(b[1:5], hostOp)
	b[5] = submode
	copy(b[6:], payload)
	return b
}

func TestStream_1MiB_MemoryCapAndFirstChunkLatency(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	const (
		chunks    = 64
		chunkSize = 16 * 1024
		totalSize = chunks * chunkSize // 1 MiB
		seed      = 0x5A
	)

	// 1. Zero-delay 1 MiB stream: verify byte-for-byte integrity and live Rust
	// buffer memory stays strictly below 64 KiB throughout streaming.
	baseLive := gusset.Stats().LiveBytes
	st, err := h.Stream(context.Background(), mode19Payload(chunks, chunkSize, seed, 0))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var (
		received     int
		chunkCount   int
		peakLiveDiff int64
	)
	for {
		chunk, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = st.Close()
			t.Fatalf("Stream.Next (chunk %d): %v", chunkCount, err)
		}
		if len(chunk) != chunkSize {
			_ = st.Close()
			t.Fatalf("chunk %d len = %d, want %d", chunkCount, len(chunk), chunkSize)
		}
		for j, v := range chunk {
			want := byte(received+j) ^ seed
			if v != want {
				_ = st.Close()
				t.Fatalf("byte %d = 0x%02x, want 0x%02x", received+j, v, want)
			}
		}
		received += len(chunk)
		chunkCount++

		live := gusset.Stats().LiveBytes
		if live > baseLive {
			diff := int64(live - baseLive)
			if diff > peakLiveDiff {
				peakLiveDiff = diff
			}
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Stream.Close: %v", err)
	}
	if chunkCount != chunks || received != totalSize {
		t.Fatalf("received %d chunks / %d bytes, want %d / %d", chunkCount, received, chunks, totalSize)
	}
	if peakLiveDiff >= 64*1024 {
		t.Fatalf("peak live Rust buffer delta during 1 MiB stream = %d bytes, want < 65536", peakLiveDiff)
	}
	t.Logf("1 MiB stream: %d chunks, peak live Rust buffer delta = %d bytes (< 64 KiB)", chunkCount, peakLiveDiff)

	// 2. First-chunk latency vs single-shot Handle.CallBuffer latency on the
	// same 1 MiB / 16 KiB workload with realistic per-chunk generation work
	// (250 us per chunk -> ~16 ms total).
	const delayUs = 250
	payload := mode19Payload(chunks, chunkSize, seed, delayUs)

	inBuf, err := h.NewBuffer(len(payload))
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	copy(inBuf.Bytes(), payload)
	singleStart := time.Now()
	outBuf, err := h.CallBuffer(context.Background(), inBuf)
	singleDur := time.Since(singleStart)
	_ = inBuf.Free()
	if err != nil {
		t.Fatalf("CallBuffer: %v", err)
	}
	if len(outBuf.Bytes()) != totalSize {
		_ = outBuf.Free()
		t.Fatalf("CallBuffer len = %d, want %d", len(outBuf.Bytes()), totalSize)
	}
	_ = outBuf.Free()

	streamStart := time.Now()
	st2, err := h.Stream(context.Background(), payload)
	if err != nil {
		t.Fatalf("Stream (timed): %v", err)
	}
	firstChunk, err := st2.Next()
	firstChunkDur := time.Since(streamStart)
	if err != nil {
		_ = st2.Close()
		t.Fatalf("Stream.Next (first): %v", err)
	}
	if len(firstChunk) != chunkSize {
		_ = st2.Close()
		t.Fatalf("first chunk len = %d, want %d", len(firstChunk), chunkSize)
	}
	// Drain remaining chunks cleanly.
	for {
		_, err := st2.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = st2.Close()
			t.Fatalf("Stream.Next (drain): %v", err)
		}
	}
	_ = st2.Close()

	t.Logf("1 MiB first-chunk latency = %v vs single-shot CallBuffer = %v (ratio %.2f%%)",
		firstChunkDur, singleDur, 100*float64(firstChunkDur)/float64(singleDur))
	if firstChunkDur*2 >= singleDur {
		t.Fatalf("first-chunk latency %v is not < 50%% of single-shot CallBuffer %v", firstChunkDur, singleDur)
	}
}

func TestStream_InlineChunksAndEarlyClose(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Inline chunks (32 bytes <= 48 byte inline record limit).
	const (
		chunks    = 20
		chunkSize = 32
		seed      = 0x33
	)
	st, err := h.Stream(context.Background(), mode19Payload(chunks, chunkSize, seed, 0))
	if err != nil {
		t.Fatalf("Stream (inline): %v", err)
	}
	got := 0
	for {
		chunk, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next (inline): %v", err)
		}
		if len(chunk) != chunkSize {
			t.Fatalf("inline chunk len = %d, want %d", len(chunk), chunkSize)
		}
		got++
	}
	_ = st.Close()
	if got != chunks {
		t.Fatalf("got %d inline chunks, want %d", got, chunks)
	}

	// Early close mid-stream must cancel Rust worker and release the pool permit.
	st2, err := h.Stream(context.Background(), mode19Payload(200, 16*1024, 1, 500))
	if err != nil {
		t.Fatalf("Stream (early close): %v", err)
	}
	if _, err := st2.Next(); err != nil {
		t.Fatalf("first Next before Close: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Verify handle remains healthy and permits are not leaked.
	for i := 0; i < 4; i++ {
		out, err := h.Call(context.Background(), []byte{0, byte(i)})
		if err != nil {
			t.Fatalf("post-close Call %d: %v", i, err)
		}
		if !bytes.Equal(out, []byte{0, byte(i)}) {
			t.Fatalf("post-close Call %d = %x", i, out)
		}
	}
}

func TestHostCall_PoolSizeConcurrencyNoDeadlock(t *testing.T) {
	const poolSize = 8
	var (
		inFlight atomic.Int32
		allReady = make(chan struct{})
		once     sync.Once
	)

	// Barrier test: all `poolSize` workers invoke host_call concurrently; the
	// handler blocks until all `poolSize` workers are inside the Go handler at
	// the same time. If drainPipe or Handle.sem were blocked by host callbacks,
	// this would deadlock.
	h, err := gusset.Open(
		gusset.WithPoolSize(poolSize),
		gusset.WithDiagnosticEngine(),
		gusset.WithHostHandler(func(ctx context.Context, op uint32, payload []byte) ([]byte, error) {
			switch op {
			case 1:
				if inFlight.Add(1) == poolSize {
					once.Do(func() { close(allReady) })
				}
				select {
				case <-allReady:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				out := make([]byte, len(payload))
				for i, b := range payload {
					out[i] = b ^ 0xFF
				}
				return out, nil
			case 2:
				// Echo with large >4 KiB reply to exercise buffer-backed resume.
				out := make([]byte, 8192)
				for i := range out {
					out[i] = byte(i) ^ payload[i%len(payload)]
				}
				return out, nil
			default:
				return nil, fmt.Errorf("unknown host op %d", op)
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, poolSize)
	for i := 0; i < poolSize; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := []byte(fmt.Sprintf("worker-%02d", id))
			out, err := h.Call(ctx, mode20Payload(1, 0, msg))
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", id, err)
				return
			}
			want := make([]byte, len(msg))
			for j, b := range msg {
				want[j] = b ^ 0xFF
			}
			if !bytes.Equal(out, want) {
				errs <- fmt.Errorf("worker %d: got %x, want %x", id, out, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Stress 40 concurrent calls (5x poolSize) including large >4 KiB host
	// replies and two sequential host_calls per job (submode 2).
	const totalCalls = poolSize * 5
	errs2 := make(chan error, totalCalls)
	for i := 0; i < totalCalls; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				// Large reply via op 2.
				seed := []byte{byte(id + 1)}
				out, err := h.Call(ctx, mode20Payload(2, 0, seed))
				if err != nil {
					errs2 <- fmt.Errorf("large call %d: %w", id, err)
					return
				}
				if len(out) != 8192 || out[0] != (0^seed[0]) || out[8191] != (byte(8191&0xFF)^seed[0]) {
					errs2 <- fmt.Errorf("large call %d: unexpected len=%d", id, len(out))
				}
			} else {
				// Sequential double host_call via op 1, submode 2.
				msg := []byte(fmt.Sprintf("seq-%d", id))
				out, err := h.Call(ctx, mode20Payload(1, 2, msg))
				if err != nil {
					errs2 <- fmt.Errorf("seq call %d: %w", id, err)
					return
				}
				// First call inverts bytes; second call inverts back.
				want := make([]byte, 2*len(msg))
				for j, b := range msg {
					want[j] = b ^ 0xFF
					want[len(msg)+j] = b
				}
				if !bytes.Equal(out, want) {
					errs2 <- fmt.Errorf("seq call %d: got %x, want %x", id, out, want)
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs2)
	for err := range errs2 {
		t.Fatal(err)
	}
}

func TestHostCall_CancellationAndPanicContainment(t *testing.T) {
	handlerEntered := make(chan struct{}, 1)
	handlerCanceled := make(chan struct{}, 1)

	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithDiagnosticEngine(),
		gusset.WithHostHandler(func(ctx context.Context, op uint32, payload []byte) ([]byte, error) {
			switch op {
			case 10:
				// Block until context is cancelled.
				select {
				case handlerEntered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case handlerCanceled <- struct{}{}:
				default:
				}
				return nil, ctx.Err()
			case 11:
				// Panic inside Go host handler.
				panic("deliberate go host handler panic")
			case 12:
				return []byte("ok"), nil
			default:
				return nil, fmt.Errorf("unexpected op %d", op)
			}
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// 1. Context cancellation propagates to both Rust worker and Go host handler.
	cancelCtx, cancel := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		_, err := h.Call(cancelCtx, mode20Payload(10, 0, []byte("wait")))
		callDone <- err
	}()
	select {
	case <-handlerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("host handler was not entered")
	}
	cancel()
	select {
	case err := <-callDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Call err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled Call did not return")
	}
	select {
	case <-handlerCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("host handler ctx was not cancelled")
	}

	// 2. Panic inside Go host handler is contained, returned as error, and does
	// NOT poison the handle.
	_, err = h.Call(context.Background(), mode20Payload(11, 0, []byte("boom")))
	if err == nil {
		t.Fatal("expected error from panicking host handler, got nil")
	}
	out, err := h.Call(context.Background(), mode20Payload(12, 0, []byte("probe")))
	if err != nil || string(out) != "ok" {
		t.Fatalf("handle unhealthy after Go host panic: out=%q err=%v", out, err)
	}

	// 3. Panic inside Rust after host_call is contained (ErrPanic), poisons the
	// handle, and does NOT abort the process.
	_, err = h.Call(context.Background(), mode20Payload(12, 1, []byte("rust-boom")))
	if !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("Rust post-host_call panic err = %v, want ErrPanic", err)
	}
	_, err = h.Call(context.Background(), []byte{0})
	if !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("post-panic Call err = %v, want ErrPoisoned", err)
	}
}
