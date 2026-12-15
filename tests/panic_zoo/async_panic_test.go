package paniczoo_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestPanicZoo_AsyncPollPanicPoisonsHandleAndDropsStreams verifies I2 for
// futures polled on an external AsyncSpawner: a panic on a subsequent poll
// returns ErrPanic with source location, poisons the handle, and drops all
// active sibling streams cleanly.
func TestPanicZoo_AsyncPollPanicPoisonsHandleAndDropsStreams(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Open a live sibling stream before triggering the async poll panic.
	streamReq := make([]byte, 7)
	streamReq[0] = 0
	binary.LittleEndian.PutUint16(streamReq[1:3], 10)
	binary.LittleEndian.PutUint32(streamReq[3:7], 64)
	sibling, err := h.Stream(ctx, streamReq)
	if err != nil {
		t.Fatalf("open sibling stream: %v", err)
	}
	defer sibling.Close()

	// Pull one chunk to prove the sibling stream is active.
	if chunk, err := sibling.Next(ctx); err != nil || len(chunk) != 64 {
		t.Fatalf("sibling initial Next: got (%d bytes, %v)", len(chunk), err)
	}

	// Mode 20: DIAG_MODE_ASYNC_PANIC (yields Poll::Pending once, then panics on 2nd poll).
	_, err = h.Call(ctx, []byte{20})
	if err == nil {
		t.Fatal("expected ErrPanic from async poll panic, got nil")
	}
	if !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("expected ErrPanic, got %v", err)
	}
	var ffiErr *gusset.Error
	if !errors.As(err, &ffiErr) || ffiErr.File == "" || ffiErr.Line == 0 {
		t.Fatalf("expected source file/line on async panic error, got %+v", ffiErr)
	}

	// Handle must now be poisoned: new Calls and new Streams are refused with ErrPoisoned.
	if _, err := h.Call(ctx, []byte{0}); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned on Call after async panic, got %v", err)
	}
	if _, err := h.Stream(ctx, streamReq); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned on Stream after async panic, got %v", err)
	}
	if _, err := sibling.Next(ctx); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned on sibling.Next after async panic, got %v", err)
	}
}

// TestPanicZoo_StreamPollPanicPoisonsHandle verifies that a panic inside an
// async stream's poll_next poisons the handle and returns ErrPanic.
func TestPanicZoo_StreamPollPanicPoisonsHandle(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// DiagnosticStream mode 1: emits 1 valid chunk, then panics on the 2nd poll.
	st, err := h.Stream(ctx, []byte{1})
	if err != nil {
		t.Fatalf("Stream(mode 1): %v", err)
	}
	defer st.Close()

	chunk, err := st.Next(ctx)
	if err != nil || len(chunk) != 3 || chunk[0] != 1 || chunk[1] != 2 || chunk[2] != 3 {
		t.Fatalf("first chunk: want ([1 2 3], nil), got (%v, %v)", chunk, err)
	}

	_, err = st.Next(ctx)
	if !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("second Next: expected ErrPanic, got %v", err)
	}

	if _, err := h.Call(ctx, []byte{0}); !errors.Is(err, gusset.ErrPoisoned) {
		t.Fatalf("expected ErrPoisoned after stream poll panic, got %v", err)
	}
}
