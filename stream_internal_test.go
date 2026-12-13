package gusset

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func mode19Input(count uint32, delayMs byte) []byte {
	var in [6]byte
	in[0] = 19
	binary.LittleEndian.PutUint32(in[1:5], count)
	in[5] = delayMs
	return in[:]
}

func TestCallStream_IncrementalDeliveryBeforeCompletion(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	// Diagnostic mode 19: emit 6 chunks with 25ms delay between each (~150ms total).
	const count = 6
	const delayMs = 25
	start := time.Now()
	var firstAt time.Duration
	var got []uint32

	_, err = h.CallStream(context.Background(), mode19Input(count, delayMs), func(chunk []byte) error {
		if len(got) == 0 {
			firstAt = time.Since(start)
		}
		if len(chunk) != 4 {
			t.Errorf("chunk len = %d, want 4", len(chunk))
			return nil
		}
		got = append(got, binary.LittleEndian.Uint32(chunk))
		return nil
	})
	total := time.Since(start)
	if err != nil {
		t.Fatalf("CallStream failed: %v", err)
	}

	if len(got) != count {
		t.Fatalf("got %d chunks, want %d: %v", len(got), count, got)
	}
	for i := 0; i < count; i++ {
		if got[i] != uint32(i) {
			t.Fatalf("chunk[%d] = %d, want %d", i, got[i], i)
		}
	}
	// First chunk must arrive well before the entire ~150ms job finishes.
	if firstAt >= total/2 {
		t.Fatalf("first chunk arrived at %v, total %v; expected incremental delivery before completion", firstAt, total)
	}
}

func TestCallStream_BackpressureWithSlowConsumer(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	// Emit more chunks than streamBufferCap (32) + ring capacity (2) with a slow consumer.
	const count = 80
	var got []uint32
	_, err = h.CallStream(context.Background(), mode19Input(count, 0), func(chunk []byte) error {
		if len(chunk) != 4 {
			t.Errorf("chunk len = %d, want 4", len(chunk))
			return nil
		}
		got = append(got, binary.LittleEndian.Uint32(chunk))
		time.Sleep(time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("CallStream failed: %v", err)
	}
	if len(got) != count {
		t.Fatalf("got %d chunks, want %d", len(got), count)
	}
	for i := 0; i < count; i++ {
		if got[i] != uint32(i) {
			t.Fatalf("chunk[%d] = %d, want %d", i, got[i], i)
		}
	}
}

func TestCallStream_CallbackStopCancelsRust(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	sentinel := errors.New("stop after 3")
	var got []uint32
	start := time.Now()
	// 100 chunks * 30ms = 3s if not cancelled.
	_, err = h.CallStream(context.Background(), mode19Input(100, 30), func(chunk []byte) error {
		got = append(got, binary.LittleEndian.Uint32(chunk))
		if len(got) == 3 {
			return sentinel
		}
		return nil
	})
	elapsed := time.Since(start)
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want %v", err, sentinel)
	}
	if len(got) != 3 {
		t.Fatalf("got %d chunks, want 3", len(got))
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("took %v; expected early cancellation well before 3s", elapsed)
	}

	// Worker must be free for subsequent calls.
	out, err := h.Call(context.Background(), []byte{0, 42})
	if err != nil {
		t.Fatalf("follow-up Call failed: %v", err)
	}
	if len(out) != 2 || out[0] != 0 || out[1] != 42 {
		t.Fatalf("follow-up Call = %v, want [0 42]", out)
	}
}

func TestCallStream_ContextCancel(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	var got int
	start := time.Now()
	_, err = h.CallStream(ctx, mode19Input(100, 25), func(chunk []byte) error {
		got++
		return nil
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("took %v; expected deadline cancellation", elapsed)
	}
	if got == 0 || got >= 100 {
		t.Fatalf("got %d chunks, expected partial stream (0 < got < 100)", got)
	}
}

func TestCallStreamBuffer_LargeInput(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = buf.Free() }()

	b := buf.Bytes()
	copy(b, mode19Input(4, 0))

	var got []uint32
	_, err = h.CallStreamBuffer(context.Background(), buf, func(chunk []byte) error {
		got = append(got, binary.LittleEndian.Uint32(chunk))
		return nil
	})
	if err != nil {
		t.Fatalf("CallStreamBuffer failed: %v", err)
	}
	if len(got) != 4 || got[0] != 0 || got[3] != 3 {
		t.Fatalf("got %v, want [0 1 2 3]", got)
	}
}

func TestCallStream_MidStreamPanicPoisonsHandle(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()

	var got []uint32
	// Diagnostic mode 20: emit 3 chunks then panic.
	_, err = h.CallStream(context.Background(), []byte{20, 3}, func(chunk []byte) error {
		got = append(got, binary.LittleEndian.Uint32(chunk))
		return nil
	})
	if err == nil {
		t.Fatal("expected error from panicking stream job, got nil")
	}
	if len(got) != 3 {
		t.Fatalf("got %d chunks before panic, want 3", len(got))
	}

	// Subsequent call must report ErrPoisoned.
	_, err = h.Call(context.Background(), []byte{0, 1})
	if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("post-panic Call err = %v, want ErrPoisoned", err)
	}
}
