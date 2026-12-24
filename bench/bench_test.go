//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.
package bench_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func verifyNoopEcho(res []byte) error {
	if len(res) != 1 || res[0] != 0 {
		return fmt.Errorf("noop echo result = %x (len %d), want [00]", res, len(res))
	}
	return nil
}

func verifyLargeEcho(res []byte, wantLen int) error {
	if len(res) != wantLen {
		return fmt.Errorf("large echo length = %d, want %d", len(res), wantLen)
	}
	if res[0] != 0 || res[1] != 1 || res[wantLen/2] != byte(wantLen/2) || res[wantLen-1] != byte(wantLen-1) {
		return fmt.Errorf("large echo sentinel bytes mismatch: [0]=%#x [1]=%#x [mid]=%#x [last]=%#x",
			res[0], res[1], res[wantLen/2], res[wantLen-1])
	}
	return nil
}

func TestEchoParityHelpers(t *testing.T) {
	if err := verifyNoopEcho([]byte{0}); err != nil {
		t.Fatalf("valid noop echo rejected: %v", err)
	}
	if err := verifyNoopEcho(nil); err == nil {
		t.Fatal("empty noop echo was accepted")
	}
	if err := verifyNoopEcho([]byte{1}); err == nil {
		t.Fatal("wrong noop echo byte was accepted")
	}
	if err := verifyNoopEcho([]byte{0, 0}); err == nil {
		t.Fatal("oversized noop echo was accepted")
	}

	const bufSize = 64 * 1024
	buf := make([]byte, bufSize)
	for i := range buf {
		buf[i] = byte(i)
	}
	buf[0] = 0
	if err := verifyLargeEcho(buf, bufSize); err != nil {
		t.Fatalf("valid large echo rejected: %v", err)
	}
	if err := verifyLargeEcho(buf[:bufSize-1], bufSize); err == nil {
		t.Fatal("truncated large echo was accepted")
	}
	buf[bufSize-1] ^= 0xff
	if err := verifyLargeEcho(buf, bufSize); err == nil {
		t.Fatal("corrupted large echo tail byte was accepted")
	}
}

func BenchmarkGussetCallNoop(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	payload := []byte{0}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		res, err := h.Call(ctx, payload)
		if err != nil {
			b.Fatalf("Call failed: %v", err)
		}
		if len(res) != 1 || res[0] != 0 {
			b.Fatalf("Call parity mismatch: %v", verifyNoopEcho(res))
		}
	}
}

func BenchmarkGussetCallParallel(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(8), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	payload := []byte{0}

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, err := h.Call(ctx, payload)
			if err != nil {
				b.Errorf("Call failed: %v", err)
				return
			}
			if len(res) != 1 || res[0] != 0 {
				b.Errorf("Call parity mismatch: %v", verifyNoopEcho(res))
				return
			}
		}
	})
}

func BenchmarkGussetSubmitWait(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := context.Background()
	payload := []byte{0}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ticket, err := h.Submit(ctx, payload)
		if err != nil {
			b.Fatalf("Submit failed: %v", err)
		}
		res, err := h.Wait(ctx, ticket)
		if err != nil {
			b.Fatalf("Wait failed: %v", err)
		}
		if len(res) != 1 || res[0] != 0 {
			b.Fatalf("Wait parity mismatch: %v", verifyNoopEcho(res))
		}
	}
}

func BenchmarkGussetBufferLarge(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	const bufSize = 64 * 1024
	staging, err := h.NewStagingBuffer(bufSize)
	if err != nil {
		b.Fatalf("NewStagingBuffer failed: %v", err)
	}
	// Fill explicitly. The diagnostic engine dispatches on input[0], and this
	// benchmark never wrote the buffer, so every iteration ran whatever mode
	// the allocator's leftover byte selected — panics, and mode 16 asked for
	// multi-GiB outputs — and runs failed or measured the wrong work. Mode 0
	// echoes: a 64 KiB request and a 64 KiB result, as the name says.
	want := make([]byte, bufSize)
	for i := range want {
		want[i] = byte(i)
	}
	want[0] = 0
	if err := staging.Write(func(data []byte) error {
		copy(data, want)
		return nil
	}); err != nil {
		b.Fatalf("Write failed: %v", err)
	}
	buf, err := staging.Seal()
	if err != nil {
		b.Fatalf("Seal failed: %v", err)
	}
	defer buf.Free()

	ctx := context.Background()
	// Full byte-for-byte parity check once before timing; inside the timed loop
	// we check exact length and sentinel echo bytes to keep overhead O(1) and
	// zero-alloc.
	warmTicket, err := h.Submit(ctx, buf)
	if err != nil {
		b.Fatalf("warm-up Submit failed: %v", err)
	}
	warmRes, err := h.Wait(ctx, warmTicket)
	if err != nil {
		b.Fatalf("warm-up Wait failed: %v", err)
	}
	if !bytes.Equal(warmRes, want) {
		b.Fatalf("warm-up Wait echo mismatch: len=%d, want %d", len(warmRes), bufSize)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ticket, err := h.Submit(ctx, buf)
		if err != nil {
			b.Fatalf("Submit failed: %v", err)
		}
		res, err := h.Wait(ctx, ticket)
		if err != nil {
			b.Fatalf("Wait failed: %v", err)
		}
		if len(res) != bufSize || res[0] != 0 || res[1] != 1 || res[bufSize/2] != byte((bufSize/2)&0xff) || res[bufSize-1] != byte((bufSize-1)&0xff) {
			b.Fatalf("Wait parity mismatch: %v", verifyLargeEcho(res, bufSize))
		}
	}
}

func BenchmarkGussetBufferLargeZeroCopy(b *testing.B) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	const bufSize = 64 * 1024
	staging, err := h.NewStagingBuffer(bufSize)
	if err != nil {
		b.Fatalf("NewStagingBuffer failed: %v", err)
	}
	// Fill explicitly. The diagnostic engine dispatches on input[0], and this
	// benchmark never wrote the buffer, so every iteration ran whatever mode
	// the allocator's leftover byte selected — panics, and mode 16 asked for
	// multi-GiB outputs — and runs failed or measured the wrong work. Mode 0
	// echoes: a 64 KiB request and a 64 KiB result, as the name says.
	want := make([]byte, bufSize)
	for i := range want {
		want[i] = byte(i)
	}
	want[0] = 0
	if err := staging.Write(func(data []byte) error {
		copy(data, want)
		return nil
	}); err != nil {
		b.Fatalf("Write failed: %v", err)
	}
	buf, err := staging.Seal()
	if err != nil {
		b.Fatalf("Seal failed: %v", err)
	}
	defer buf.Free()

	ctx := context.Background()
	warmTicket, err := h.Submit(ctx, buf)
	if err != nil {
		b.Fatalf("warm-up Submit failed: %v", err)
	}
	warmOut, err := h.WaitBuffer(ctx, warmTicket)
	if err != nil {
		b.Fatalf("warm-up WaitBuffer failed: %v", err)
	}
	var warmMismatch int
	if err := warmOut.Read(func(res []byte) error {
		if !bytes.Equal(res, want) {
			warmMismatch = len(res)
		}
		return nil
	}); err != nil {
		_ = warmOut.Free()
		b.Fatalf("warm-up Read failed: %v", err)
	}
	if warmMismatch != 0 {
		_ = warmOut.Free()
		b.Fatalf("warm-up WaitBuffer echo mismatch: len=%d, want %d", warmMismatch, bufSize)
	}
	if err := warmOut.Free(); err != nil {
		b.Fatalf("warm-up Free failed: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ticket, err := h.Submit(ctx, buf)
		if err != nil {
			b.Fatalf("Submit failed: %v", err)
		}
		outBuf, err := h.WaitBuffer(ctx, ticket)
		if err != nil {
			b.Fatalf("WaitBuffer failed: %v", err)
		}
		if err := outBuf.Read(func(res []byte) error {
			if len(res) != bufSize || res[0] != 0 || res[1] != 1 || res[bufSize/2] != byte((bufSize/2)&0xff) || res[bufSize-1] != byte((bufSize-1)&0xff) {
				return verifyLargeEcho(res, bufSize)
			}
			return nil
		}); err != nil {
			_ = outBuf.Free()
			b.Fatalf("WaitBuffer parity mismatch: %v", err)
		}
		if err := outBuf.Free(); err != nil {
			b.Fatalf("Free failed: %v", err)
		}
	}
}

func BenchmarkChannelHop(b *testing.B) {
	ch := make(chan uint64, 256)
	done := make(chan struct{})
	go func() {
		for range ch {
		}
		close(done)
	}()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ch <- uint64(i)
	}
	close(ch)
	<-done
}
