package pitfalls_test

import (
	"context"
	"errors"
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func submitWaitBuffer(h *gusset.Handle, input []byte) (*gusset.Buffer, error) {
	ctx := context.Background()
	tkt, err := h.Submit(ctx, input)
	if err != nil {
		return nil, err
	}
	return h.WaitBuffer(ctx, tkt)
}

// TestHardCap_BufferBudget_AllPaths verifies that WithBufferBudget(4 MiB) is
// enforced as a single shared hard ceiling across NewBuffer, worker BufferAlloc
// (Mode 16), and promoted > 4 KiB Vec<u8> results (Mode 0 echo), and that
// freeing immediately restores capacity.
func TestHardCap_BufferBudget_AllPaths(t *testing.T) {
	const budget = 4 << 20 // 4 MiB
	const oneMiB = 1 << 20

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gusset.WithBufferBudget(budget),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// 1. Single oversized Mode 16 (BufferAlloc) job > 4 MiB must fail cleanly
	//    with ErrBufferBudget (not abort or poison the handle).
	if _, err := submitWaitBuffer(h, allocatedInput(5*oneMiB, 1)); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("5 MiB BufferAlloc job under 4 MiB budget: want ErrBufferBudget, got %v", err)
	}

	// 2. Allocate a 16 KiB input buffer for Mode 0 echo (> 4 KiB triggers
	//    Vec<u8> promotion to a registry buffer), then fill the rest of the
	//    4 MiB budget with Mode 16 BufferAlloc results.
	echoIn, err := h.NewBuffer(16 << 10)
	if err != nil {
		t.Fatalf("NewBuffer(16 KiB): %v", err)
	}
	defer echoIn.Free()
	echoIn.Bytes()[0] = 0 // Mode 0 echo

	// Fill the remaining 4 MiB - 16 KiB: three 1 MiB + one 512 KiB BufferAlloc
	// results (power-of-two Vec growth capacities) plus a 496 KiB NewBuffer.
	held := make([]*gusset.Buffer, 0, 5)
	defer func() {
		for _, b := range held {
			_ = b.Free()
		}
	}()
	for i, sz := range []int{oneMiB, oneMiB, oneMiB, 512 << 10} {
		b, err := submitWaitBuffer(h, allocatedInput(sz, 1))
		if err != nil {
			t.Fatalf("BufferAlloc result #%d (%d bytes) should fit in 4 MiB budget: %v", i+1, sz, err)
		}
		if len(b.Bytes()) != sz {
			t.Fatalf("result #%d len = %d, want %d", i+1, len(b.Bytes()), sz)
		}
		held = append(held, b)
	}
	fill, err := h.NewBuffer((512 << 10) - (16 << 10))
	if err != nil {
		t.Fatalf("NewBuffer(496 KiB) to reach exact 4 MiB ceiling: %v", err)
	}
	held = append(held, fill)

	// At 4 MiB live: NewBuffer, Mode 16 BufferAlloc, and Mode 0 > 4 KiB
	// Vec<u8> promotion must all be refused with ErrBufferBudget.
	if _, err := h.NewBuffer(64 << 10); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("NewBuffer at full budget: want ErrBufferBudget, got %v", err)
	}
	if _, err := submitWaitBuffer(h, allocatedInput(oneMiB, 1)); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("5th 1 MiB BufferAlloc result: want ErrBufferBudget, got %v", err)
	}
	if _, err := h.CallBuffer(context.Background(), echoIn); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("promoted > 4 KiB Vec<u8> at full budget: want ErrBufferBudget, got %v", err)
	}

	// 3. Freeing 1 MiB restores capacity for NewBuffer, BufferAlloc, and promoted Vec<u8>.
	if err := held[0].Free(); err != nil {
		t.Fatalf("held[0].Free: %v", err)
	}
	held = held[1:]

	nb, err := h.NewBuffer(512 << 10)
	if err != nil {
		t.Fatalf("NewBuffer(512 KiB) after freeing 1 MiB: %v", err)
	}
	defer nb.Free()

	rb, err := submitWaitBuffer(h, allocatedInput(256<<10, 1))
	if err != nil {
		t.Fatalf("WaitBuffer(256 KiB) with 512 KiB remaining: %v", err)
	}
	defer rb.Free()

	// Promoted > 4 KiB Vec<u8> also fits in the remaining 256 KiB.
	pb, err := h.CallBuffer(context.Background(), echoIn)
	if err != nil {
		t.Fatalf("promoted 16 KiB Vec<u8> with 256 KiB remaining: %v", err)
	}
	defer pb.Free()
}

// TestAdviseMemoryLimit_LiveHeapAwareFloor verifies that under mixed 20 MiB Go
// heap + 24 MiB Rust buffer pressure with a 32 MiB total budget,
// AdviseMemoryLimit keeps Go's memory limit strictly above the live Go heap so
// the GC does not thrash.
func TestAdviseMemoryLimit_LiveHeapAwareFloor(t *testing.T) {
	prevLimit := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(prevLimit)

	// Retain a 20 MiB live Go heap.
	const goRetain = 20 << 20
	ballast := make([]byte, goRetain)
	for i := 0; i < len(ballast); i += 4096 {
		ballast[i] = byte(i)
	}
	defer runtime.KeepAlive(ballast)

	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Hold 24 MiB of live Rust buffers.
	const rustHold = 24 << 20
	rustBuf, err := h.NewBuffer(rustHold)
	if err != nil {
		t.Fatal(err)
	}
	defer rustBuf.Free()

	// Advise with total = 32 MiB (total - rustLive = 8 MiB < 20 MiB live Go heap).
	const totalBudget = 32 << 20
	_ = gusset.AdviseMemoryLimit(totalBudget)
	applied := gusset.AdviseMemoryLimit(-1)

	var sample [1]metrics.Sample
	sample[0].Name = "/memory/classes/heap/objects:bytes"
	metrics.Read(sample[:])
	liveGo := int64(sample[0].Value.Uint64())

	if applied <= liveGo {
		t.Fatalf("AdviseMemoryLimit(%d MiB) set limit %d <= live Go heap %d (would thrash GC)",
			totalBudget>>20, applied, liveGo)
	}
	// Verify headroom is at least 8 MiB above live Go heap.
	const minHeadroom = 8 << 20
	if applied < liveGo+minHeadroom-1<<20 {
		t.Fatalf("AdviseMemoryLimit applied %d, expected at least ~%d (liveGo %d + headroom)",
			applied, liveGo+minHeadroom, liveGo)
	}

	// Do light Go allocations and confirm GC does not thrash uncontrollably.
	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	for range 200 {
		tmp := make([]byte, 32<<10)
		tmp[0] = 1
	}
	runtime.ReadMemStats(&msAfter)
	gcs := msAfter.NumGC - msBefore.NumGC
	if gcs > 20 {
		t.Fatalf("GC thrashed under live-heap-aware AdviseMemoryLimit: %d GCs for 6.4 MiB transient allocs", gcs)
	}
}
