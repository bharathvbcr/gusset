package pitfalls_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestUnifiedBufferBudget_ResultBuffersBackpressureSubmissions verifies that:
//  1. Worker BufferAlloc allocations over the handle budget fail cleanly with
//     gusset.ErrBufferBudget (diagnostic mode 16).
//  2. Promoted (> 4 KiB) result buffers returned by CallBuffer/WaitBuffer are
//     never silently discarded even when they push live bytes past the budget.
//  3. Result buffers count toward the handle's buffer budget and apply
//     admission backpressure to subsequent submissions until freed.
//  4. If a waiting submission's context expires while over budget, it returns
//     an error matching both gusset.ErrBufferBudget and context.DeadlineExceeded.
//  5. Submitting a single NewBuffer(budget) via CallBuffer does not self-deadlock.
func TestUnifiedBufferBudget_ResultBuffersBackpressureSubmissions(t *testing.T) {
	const budget = 16 * 1024

	h, err := gusset.Open(
		gusset.WithBufferBudget(budget),
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	// Diagnostic mode 16: allocates output via Rust BufferAlloc.
	makeAllocCmd := func(n uint32) []byte {
		var cmd [6]byte
		cmd[0] = 16
		binary.LittleEndian.PutUint32(cmd[1:5], n)
		cmd[5] = 0x5A
		return cmd[:]
	}

	// 1. Worker BufferAlloc requesting more than the handle budget must fail
	// cleanly with gusset.ErrBufferBudget.
	_, err = h.Call(context.Background(), makeAllocCmd(budget+4096))
	if !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("expected worker BufferAlloc over budget to fail with ErrBufferBudget, got: %v", err)
	}

	// 2. Produce two 12 KiB results (> 4 KiB promoted) concurrently / back-to-back:
	// First result (12 KiB) fits within 16 KiB budget.
	t1, err := h.Submit(context.Background(), makeAllocCmd(12*1024))
	if err != nil {
		t.Fatalf("Submit 1 failed: %v", err)
	}
	res1, err := h.WaitBuffer(context.Background(), t1)
	if err != nil {
		t.Fatalf("WaitBuffer 1 failed: %v", err)
	}
	if len(res1.Bytes()) != 12*1024 {
		t.Fatalf("expected 12 KiB result, got %d", len(res1.Bytes()))
	}

	// Second result: submit an echo of 8 KiB via NewBuffer? We only have 4 KiB
	// budget left, so submit a 4 KiB input or mode 16 of 4 KiB? Even better:
	// with 12 KiB held, submit a 4 KiB mode-16 allocation (exactly fills 16 KiB),
	// OR echo a 4 KiB buffer? Let's allocate 4 KiB via mode 16 -> total 16 KiB
	// (>= budget), which is already at the backpressure threshold!
	t2, err := h.Submit(context.Background(), makeAllocCmd(4*1024))
	if err != nil {
		t.Fatalf("Submit 2 failed: %v", err)
	}
	res2, err := h.WaitBuffer(context.Background(), t2)
	if err != nil {
		t.Fatalf("WaitBuffer 2 failed: %v", err)
	}
	if len(res2.Bytes()) != 4*1024 {
		t.Fatalf("expected 4 KiB result, got %d", len(res2.Bytes()))
	}

	// 3. While res1 + res2 hold 16 KiB (== budget), NewBuffer must be refused
	// immediately with ErrBufferBudget.
	if b, err := h.NewBuffer(1024); !errors.Is(err, gusset.ErrBufferBudget) {
		if b != nil {
			_ = b.Free()
		}
		t.Fatalf("expected ErrBufferBudget while results hold budget, got: %v", err)
	}

	// 4. A new submission while at/over budget must block and time out with an
	// error matching both ErrBufferBudget and context.DeadlineExceeded.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = h.Call(timeoutCtx, []byte{0, 1, 2, 3})
	if !errors.Is(err, gusset.ErrBufferBudget) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected error matching ErrBufferBudget and DeadlineExceeded, got: %v", err)
	}

	// 5. A blocked submission must unblock as soon as res1 is freed.
	unblockErr := make(chan error, 1)
	go func() {
		ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		out, err := h.Call(ctx, []byte{0, 7, 8, 9})
		if err != nil {
			unblockErr <- err
			return
		}
		if len(out) != 4 || out[1] != 7 {
			unblockErr <- errors.New("unexpected echo output")
			return
		}
		unblockErr <- nil
	}()

	time.Sleep(25 * time.Millisecond)
	if err := res1.Free(); err != nil {
		t.Fatalf("res1.Free failed: %v", err)
	}

	select {
	case err := <-unblockErr:
		if err != nil {
			t.Fatalf("blocked submission failed after res1.Free: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked submission did not unblock after res1.Free")
	}

	if err := res2.Free(); err != nil {
		t.Fatalf("res2.Free failed: %v", err)
	}

	// 6. Allocating an input buffer equal to the full budget and submitting it
	// via CallBuffer (mode 0 echo of 16 KiB -> promoted 16 KiB result while
	// input buffer is still live = 32 KiB peak > 16 KiB budget!) must NOT
	// self-deadlock AND must NOT discard the completed 16 KiB result.
	fullBuf, err := h.NewBuffer(budget)
	if err != nil {
		t.Fatalf("NewBuffer(budget) failed: %v", err)
	}
	fullBuf.Bytes()[0] = 0 // Mode 0: echo
	fullBuf.Bytes()[1] = 0x42
	ctx, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	res3, err := h.CallBuffer(ctx, fullBuf)
	_ = fullBuf.Free()
	if err != nil {
		t.Fatalf("CallBuffer(NewBuffer(budget)) failed (possible self-deadlock or discarded result): %v", err)
	}
	if len(res3.Bytes()) != budget || res3.Bytes()[1] != 0x42 {
		t.Fatalf("unexpected echoed result: len=%d", len(res3.Bytes()))
	}
	if err := res3.Free(); err != nil {
		t.Fatalf("res3.Free failed: %v", err)
	}
}
