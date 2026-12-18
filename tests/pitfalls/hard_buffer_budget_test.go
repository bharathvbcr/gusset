package pitfalls_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestHardBufferBudget_CapsConcurrentNewBufferAdoptAndMaterialize verifies that
// WithBufferBudget(65536) is enforced as a hard cap inside Rust across
// concurrent NewBuffer, adopt_output (JobOutput::Allocated), and
// materialize_result (JobResult::Ok > 48 bytes) without poisoning the handle.
func TestHardBufferBudget_CapsConcurrentNewBufferAdoptAndMaterialize(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const budget = 65536
	h, err := gusset.Open(
		gusset.WithPoolSize(4),
		gusset.WithBufferBudget(budget),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Concurrent NewBuffer + materialize_result (> 48B): Rust reserves budget
	// before allocating RawBuffer, so Stats().LiveBytes - baseLive never exceeds
	// budget at any instant.
	var (
		wg            sync.WaitGroup
		stopMonitor   atomic.Bool
		peakOver      atomic.Uint64
		budgetErrors  atomic.Int64
		successCount  atomic.Int64
		materializeIn = make([]byte, 24<<10) // 24 KiB > 48B -> materialize_result
	)
	materializeIn[0] = 0 // diagnostic echo
	inBuf, err := h.NewBuffer(len(materializeIn))
	if err != nil {
		t.Fatalf("NewBuffer input: %v", err)
	}
	copy(inBuf.Bytes(), materializeIn)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopMonitor.Load() {
			live := gusset.Stats().LiveBytes
			if live > baseLive+budget {
				over := live - (baseLive + budget)
				for {
					prev := peakOver.Load()
					if over <= prev || peakOver.CompareAndSwap(prev, over) {
						break
					}
				}
			}
		}
	}()

	var workers sync.WaitGroup
	// NewBuffer contenders
	for g := 0; g < 4; g++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 60; i++ {
				b, err := h.NewBuffer(24 << 10)
				if err != nil {
					if errors.Is(err, gusset.ErrBufferBudget) {
						budgetErrors.Add(1)
						continue
					}
					t.Errorf("unexpected NewBuffer error: %v", err)
					return
				}
				successCount.Add(1)
				_ = b.Free()
			}
		}()
	}

	// materialize_result contenders (echo 24 KiB via CallBuffer)
	for g := 0; g < 4; g++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 60; i++ {
				out, err := h.CallBuffer(ctx, inBuf)
				if err != nil {
					if errors.Is(err, gusset.ErrBufferBudget) {
						budgetErrors.Add(1)
						continue
					}
					t.Errorf("unexpected CallBuffer (materialize) error: %v", err)
					return
				}
				if out.ID() == 0 || len(out.Bytes()) != len(materializeIn) {
					t.Errorf("materialize output: id=%d len=%d", out.ID(), len(out.Bytes()))
				}
				successCount.Add(1)
				_ = out.Free()
			}
		}()
	}

	workers.Wait()
	stopMonitor.Store(true)
	wg.Wait()

	if err := inBuf.Free(); err != nil {
		t.Fatalf("Free input buffer: %v", err)
	}

	if over := peakOver.Load(); over > 0 {
		t.Fatalf("Stats().LiveBytes exceeded WithBufferBudget(%d) by %d bytes", budget, over)
	}
	if budgetErrors.Load() == 0 {
		t.Fatalf("expected ErrBufferBudget refusals under concurrent pressure, got 0 (successes=%d)", successCount.Load())
	}

	// 2. adopt_output (JobOutput::Allocated) enforcement: filling budget causes
	// adopted outputs to fail with ErrBufferBudget without poisoning the handle.
	hold, err := h.NewBuffer(48 << 10)
	if err != nil {
		t.Fatalf("NewBuffer(48KiB): %v", err)
	}
	if _, err := h.Call(ctx, allocatedInput(24<<10, 1)); !errors.Is(err, gusset.ErrBufferBudget) {
		_ = hold.Free()
		t.Fatalf("adopt_output over remaining budget must fail with ErrBufferBudget, got: %v", err)
	}
	if err := hold.Free(); err != nil {
		t.Fatalf("Free(hold): %v", err)
	}

	// Handle must not be poisoned; an adopted output within budget succeeds.
	tk, err := h.Submit(ctx, allocatedInput(32<<10, 1))
	if err != nil {
		t.Fatalf("Submit after ErrBufferBudget: %v", err)
	}
	adopted, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		t.Fatalf("WaitBuffer after ErrBufferBudget: %v", err)
	}
	if adopted.ID() == 0 || len(adopted.Bytes()) != 32<<10 {
		t.Fatalf("adopted buffer: id=%d len=%d", adopted.ID(), len(adopted.Bytes()))
	}
	if live := gusset.Stats().LiveBytes; live > baseLive+budget {
		t.Fatalf("LiveBytes %d exceeded base %d + budget %d", live, baseLive, budget)
	}
	if err := adopted.Free(); err != nil {
		t.Fatalf("Free(adopted): %v", err)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if finalLive, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("LiveBytes leaked after Close: base=%d final=%d", baseLive, finalLive)
	}
}

// TestAdviseMemoryLimit_AutoUpdatesOnLiveBytesDelta verifies that once
// AdviseMemoryLimit is configured, Go's memory limit automatically updates
// whenever Stats().LiveBytes changes by more than 1 MiB across NewBuffer,
// WaitBuffer, and Free.
func TestAdviseMemoryLimit_AutoUpdatesOnLiveBytesDelta(t *testing.T) {
	livebytes.Quiesce(t)

	const total = int64(256 << 20) // 256 MiB
	prev := gusset.AdviseMemoryLimit(total)
	t.Cleanup(func() {
		gusset.AdviseMemoryLimit(prev)
	})

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	initialLimit := gusset.AdviseMemoryLimit(-1)

	// 1. NewBuffer(4 MiB) > 1 MiB delta -> limit drops automatically.
	const chunk = 4 << 20
	b, err := h.NewBuffer(chunk)
	if err != nil {
		t.Fatalf("NewBuffer: %v", err)
	}
	afterAlloc := gusset.AdviseMemoryLimit(-1)
	if afterAlloc > initialLimit-chunk/2 {
		_ = b.Free()
		t.Fatalf("AdviseMemoryLimit did not auto-decrease after 4 MiB NewBuffer: before=%d after=%d", initialLimit, afterAlloc)
	}

	// Free() > 1 MiB delta -> limit rises back automatically.
	if err := b.Free(); err != nil {
		t.Fatalf("Free: %v", err)
	}
	afterFree := gusset.AdviseMemoryLimit(-1)
	if afterFree < afterAlloc+chunk/2 {
		t.Fatalf("AdviseMemoryLimit did not auto-increase after 4 MiB Free: afterAlloc=%d afterFree=%d", afterAlloc, afterFree)
	}

	// 2. WaitBuffer returning a 4 MiB Rust buffer -> limit drops automatically.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tk, err := h.Submit(ctx, allocatedInput(chunk, 1))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	resBuf, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		t.Fatalf("WaitBuffer: %v", err)
	}
	afterWait := gusset.AdviseMemoryLimit(-1)
	if afterWait > afterFree-chunk/2 {
		_ = resBuf.Free()
		t.Fatalf("AdviseMemoryLimit did not auto-decrease after 4 MiB WaitBuffer: before=%d after=%d", afterFree, afterWait)
	}
	if err := resBuf.Free(); err != nil {
		t.Fatalf("Free(resBuf): %v", err)
	}
	afterResFree := gusset.AdviseMemoryLimit(-1)
	if afterResFree < afterWait+chunk/2 {
		t.Fatalf("AdviseMemoryLimit did not auto-increase after 4 MiB WaitBuffer Free: afterWait=%d afterResFree=%d", afterWait, afterResFree)
	}
}
