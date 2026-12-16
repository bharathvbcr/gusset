package pitfalls_test

import (
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

func callBufferAndDrop(h *gusset.Handle, ctx context.Context, in *gusset.Buffer) error {
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return err
	}
	if len(out.Bytes()) == 0 {
		return errors.New("empty result")
	}
	return nil
}

// TestPitfall_UnfreedCallBufferResultsBoundedByBudget verifies that unfreed
// 1 MiB CallBuffer outputs stay bounded by WithBufferBudget(4 MiB) via result
// budget charging, admission backpressure, and rate-limited GC assist, instead
// of growing unboundedly to 32+ MiB.
func TestPitfall_UnfreedCallBufferResultsBoundedByBudget(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const (
		budget  = 4 << 20 // 4 MiB
		bufSize = 1 << 20 // 1 MiB
		pool    = 4
	)
	h, err := gusset.Open(
		gusset.WithPoolSize(pool),
		gusset.WithBufferBudget(budget),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	in, err := h.NewBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewBuffer failed: %v", err)
	}
	defer in.Free()
	in.Bytes()[0] = 0 // diagnostic echo

	// Part A: unfreed but unreachable outputs must stay bounded via GC assist.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var peakDelta uint64
	const iterations = 24
	for i := 0; i < iterations; i++ {
		if err := callBufferAndDrop(h, ctx, in); err != nil {
			t.Fatalf("iteration %d failed: %v", i, err)
		}
		if live := gusset.Stats().LiveBytes; live > baseLive {
			if d := live - baseLive; d > peakDelta {
				peakDelta = d
			}
		}
	}

	// Peak live Rust bytes must stay bounded near budget + poolSize*bufSize,
	// well below the unbounded 24 MiB sum.
	const maxAllowed = uint64(budget + pool*bufSize + (2 << 20))
	if peakDelta > maxAllowed {
		t.Fatalf("peak live Rust delta = %.2f MiB, exceeds bound %.2f MiB (unfreed outputs bypassed budget)",
			float64(peakDelta)/(1<<20), float64(maxAllowed)/(1<<20))
	}
	t.Logf("unfreed 1 MiB CallBuffer x%d under 4 MiB budget: peak live Rust delta = %.2f MiB",
		iterations, float64(peakDelta)/(1<<20))

	// Part B: retained outputs cannot be GC'd; CallBuffer must block and fail
	// with ErrBufferBudget wrapped with context.DeadlineExceeded.
	var retained []*gusset.Buffer
	defer func() {
		for _, b := range retained {
			_ = b.Free()
		}
	}()

	var budgetErr error
	for i := 0; i < 8; i++ {
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		out, err := h.CallBuffer(shortCtx, in)
		shortCancel()
		if err != nil {
			budgetErr = err
			break
		}
		retained = append(retained, out)
	}
	if budgetErr == nil {
		t.Fatalf("retained %d x 1 MiB outputs without hitting ErrBufferBudget under 4 MiB budget", len(retained))
	}
	if !errors.Is(budgetErr, gusset.ErrBufferBudget) || !errors.Is(budgetErr, context.DeadlineExceeded) {
		t.Fatalf("expected ErrBufferBudget + DeadlineExceeded, got: %v", budgetErr)
	}
}

// TestPitfall_AdviseMemoryLimitRespectsLiveGoHeap verifies that when a service
// holds a 20 MiB live Go heap beside 24 MiB of Rust buffers under a 32 MiB
// container limit, AdviseMemoryLimit sets Go's limit above the live Go heap
// (preventing GC thrashing) and AdviseMemoryLimitStatus reports Oversubscribed.
func TestPitfall_AdviseMemoryLimitRespectsLiveGoHeap(t *testing.T) {
	origLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(origLimit) })

	// Retain a 20 MiB live Go heap and touch every page so it is resident.
	liveGo := make([]byte, 20<<20)
	for i := 0; i < len(liveGo); i += 4096 {
		liveGo[i] = byte(i)
	}
	defer runtime.KeepAlive(liveGo)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	rustBuf, err := h.NewBuffer(24 << 20)
	if err != nil {
		t.Fatalf("NewBuffer(24 MiB) failed: %v", err)
	}
	defer rustBuf.Free()

	ctx := context.Background()
	payload := make([]byte, 64)

	runCalls := func() uint32 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < 1000; i++ {
			if _, err := h.Call(ctx, payload); err != nil {
				t.Fatalf("Call failed: %v", err)
			}
		}
		runtime.ReadMemStats(&after)
		return after.NumGC - before.NumGC
	}

	// Baseline with 1 GiB Go limit.
	debug.SetMemoryLimit(1 << 30)
	baseGCs := runCalls()

	// Oversubscribed container budget: 32 MiB total < 20 MiB Go + 24 MiB Rust.
	status := gusset.AdviseMemoryLimitStatus(32 << 20)
	if !status.Oversubscribed {
		t.Fatalf("expected Oversubscribed=true for 32 MiB budget with 20 MiB Go + 24 MiB Rust; got %+v", status)
	}
	if status.RustLive < 24<<20 {
		t.Fatalf("expected RustLive >= 24 MiB, got %d", status.RustLive)
	}
	if status.LiveGoHeap < 16<<20 {
		t.Fatalf("expected LiveGoHeap >= 16 MiB, got %d", status.LiveGoHeap)
	}
	if status.AppliedLimit <= status.LiveGoHeap {
		t.Fatalf("AppliedLimit (%d) must exceed LiveGoHeap (%d) to avoid GC thrashing",
			status.AppliedLimit, status.LiveGoHeap)
	}
	if status.AppliedLimit < status.Floor {
		t.Fatalf("AppliedLimit (%d) below dynamic Floor (%d)", status.AppliedLimit, status.Floor)
	}

	advisedGCs := runCalls()
	maxAllowedGCs := baseGCs * 2
	if maxAllowedGCs < 10 {
		maxAllowedGCs = 10
	}
	if advisedGCs > maxAllowedGCs {
		t.Fatalf("GC thrashing detected: advisedGCs=%d vs baseGCs=%d (status=%+v)",
			advisedGCs, baseGCs, status)
	}
	t.Logf("mixed 20 MiB Go + 24 MiB Rust under 32 MiB limit: baseGCs=%d, advisedGCs=%d, appliedLimit=%.1f MiB, oversubscribed=%v",
		baseGCs, advisedGCs, float64(status.AppliedLimit)/(1<<20), status.Oversubscribed)

	// Non-destructive query (total < 0) must not change limit or claim oversubscription.
	q := gusset.AdviseMemoryLimitStatus(-1)
	if q.Oversubscribed {
		t.Fatalf("query with total < 0 must not report Oversubscribed: %+v", q)
	}
	if q.AppliedLimit != status.AppliedLimit || q.PreviousLimit != status.AppliedLimit {
		t.Fatalf("query returned %+v, want AppliedLimit/PreviousLimit == %d", q, status.AppliedLimit)
	}

	// Ample container budget (512 MiB) must not report Oversubscribed.
	ample := gusset.AdviseMemoryLimitStatus(512 << 20)
	if ample.Oversubscribed {
		t.Fatalf("expected Oversubscribed=false for 512 MiB budget, got %+v", ample)
	}
	if ample.AppliedLimit > (512<<20)-(24<<20) {
		t.Fatalf("expected AppliedLimit <= 488 MiB, got %d", ample.AppliedLimit)
	}
}
