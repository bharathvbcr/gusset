package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"time"

	"github.com/bharathvbcr/gusset"
)

// ScenarioSpec describes a built-in adversarial scenario and its default tuning.
type ScenarioSpec struct {
	Name          string
	Description   string
	DefaultMode   string
	DefaultRate   float64
	DefaultBurst  int
	DefaultPool   int
	DefaultConc   int
	DefaultMaxInf int
	DefaultSpin   uint32
	DefaultMaxMiB int
	DefaultMemMiB int
}

var builtinScenarios = []ScenarioSpec{
	{
		Name:          "oversubscribed",
		Description:   "Open-loop CPU-bound overload (mode 11) measuring queueing + service tail latency (p50/p95/p99/p99.9)",
		DefaultMode:   "open",
		DefaultRate:   2000,
		DefaultBurst:  1,
		DefaultPool:   4,
		DefaultConc:   64,
		DefaultMaxInf: 1024,
		DefaultSpin:   500_000,
	},
	{
		Name:          "deadline-storm",
		Description:   "Concurrent cooperative (mode 5) and non-cooperative (mode 9) deadline expirations and cancellations",
		DefaultMode:   "open",
		DefaultRate:   200,
		DefaultBurst:  1,
		DefaultPool:   8,
		DefaultConc:   64,
		DefaultMaxInf: 512,
	},
	{
		Name:          "panic-storm",
		Description:   "Concurrent Rust panic containment and poisoned-handle recovery (modes 1, 12, and 15)",
		DefaultMode:   "open",
		DefaultRate:   400,
		DefaultBurst:  1,
		DefaultPool:   4,
		DefaultConc:   32,
		DefaultMaxInf: 256,
	},
	{
		Name:          "large-transfer",
		Description:   "1 MiB to 64 MiB round-trip zero-copy (mode 0) and chunked BufferAlloc (mode 16) transfers",
		DefaultMode:   "closed",
		DefaultRate:   8,
		DefaultBurst:  1,
		DefaultPool:   4,
		DefaultConc:   2,
		DefaultMaxInf: 4,
		DefaultMaxMiB: 64,
	},
	{
		Name:          "memlimit",
		Description:   "GOMEMLIMIT + gusset.AdviseMemoryLimit dual-heap pressure under Rust buffer and Go heap churn",
		DefaultMode:   "open",
		DefaultRate:   80,
		DefaultBurst:  1,
		DefaultPool:   4,
		DefaultConc:   8,
		DefaultMaxInf: 32,
		DefaultMaxMiB: 4,
		DefaultMemMiB: 256,
	},
	{
		Name:          "soak-mixed",
		Description:   "Combined long-running mixed adversarial soak checking RSS drift, FD leaks, panics, GC stalls, and ring stalls",
		DefaultMode:   "open",
		DefaultRate:   250,
		DefaultBurst:  1,
		DefaultPool:   4,
		DefaultConc:   32,
		DefaultMaxInf: 256,
		DefaultSpin:   250_000,
		DefaultMaxMiB: 4,
		DefaultMemMiB: 256,
	},
}

func lookupScenario(name string) (ScenarioSpec, bool) {
	for _, s := range builtinScenarios {
		if s.Name == name {
			return s, true
		}
	}
	return ScenarioSpec{}, false
}

// scenarioRuntime holds the resources created for a scenario execution and
// exposes a WorkFunc + Cleanup hook.
type scenarioRuntime struct {
	work    WorkFunc
	cleanup func()
}

func buildScenario(cfg RunConfig) (*scenarioRuntime, error) {
	switch cfg.Scenario {
	case "oversubscribed":
		return buildOversubscribed(cfg)
	case "deadline-storm":
		return buildDeadlineStorm(cfg)
	case "panic-storm":
		return buildPanicStorm(cfg)
	case "large-transfer":
		return buildLargeTransfer(cfg)
	case "memlimit":
		return buildMemLimit(cfg)
	case "soak-mixed":
		return buildSoakMixed(cfg)
	default:
		return nil, fmt.Errorf("unknown scenario %q (run 'loadgen list' to see built-in scenarios)", cfg.Scenario)
	}
}

func buildOversubscribed(cfg RunConfig) (*scenarioRuntime, error) {
	h, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, fmt.Errorf("open handle: %w", err)
	}
	spinIters := cfg.SpinIters
	if spinIters == 0 {
		spinIters = 500_000
	}
	payload := make([]byte, 5)
	payload[0] = 11
	binary.LittleEndian.PutUint32(payload[1:5], spinIters)

	work := func(ctx context.Context, _ int, _ uint64, _ time.Time) RequestOutcome {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		res, err := h.Call(callCtx, payload)
		return classifyStandardOutcome(err, len(res) == 8, int64(len(payload)+len(res)))
	}
	return &scenarioRuntime{
		work:    work,
		cleanup: func() { _ = h.Close() },
	}, nil
}

func buildDeadlineStorm(cfg RunConfig) (*scenarioRuntime, error) {
	h, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, fmt.Errorf("open handle: %w", err)
	}
	seed := cfg.Seed

	work := func(ctx context.Context, _ int, seq uint64, _ time.Time) RequestOutcome {
		rng := rand.New(rand.NewPCG(seed, seq))
		roll := rng.IntN(100)
		switch {
		case roll < 40:
			// Cooperative mode 5: 20 * 10ms = 200ms work with 10..40ms deadline.
			dl := time.Duration(10+rng.IntN(30)) * time.Millisecond
			callCtx, cancel := context.WithTimeout(ctx, dl)
			defer cancel()
			res, err := h.Call(callCtx, []byte{5, 20})
			return classifyDeadlineOutcome(err, int64(2+len(res)))
		case roll < 75:
			// Non-cooperative mode 9: 3 * 10ms = 30ms sleep ignoring ctx.check()
			// with tight 5..20ms deadline so caller detaches and drainPipe reclaims.
			dl := time.Duration(5+rng.IntN(15)) * time.Millisecond
			callCtx, cancel := context.WithTimeout(ctx, dl)
			defer cancel()
			res, err := h.Call(callCtx, []byte{9, 3, 0, byte(seq)})
			return classifyDeadlineOutcome(err, int64(4+len(res)))
		case roll < 90:
			// Explicit cancellation on cooperative mode 5.
			callCtx, cancel := context.WithCancel(ctx)
			cancelDelay := time.Duration(5+rng.IntN(15)) * time.Millisecond
			timer := time.AfterFunc(cancelDelay, cancel)
			res, err := h.Call(callCtx, []byte{5, 20})
			timer.Stop()
			cancel()
			return classifyDeadlineOutcome(err, int64(2+len(res)))
		default:
			// Fast mode 0 echo to prove forward progress during deadline storms.
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			payload := []byte{0, byte(seq), byte(seq >> 8)}
			res, err := h.Call(callCtx, payload)
			return classifyStandardOutcome(err, len(res) == len(payload), int64(len(payload)+len(res)))
		}
	}
	return &scenarioRuntime{
		work:    work,
		cleanup: func() { _ = h.Close() },
	}, nil
}

// recoverableHandle coordinates closing and reopening a Gusset handle when a
// concurrent panic poisons it (R10).
type recoverableHandle struct {
	mu       sync.RWMutex
	h        *gusset.Handle
	gen      uint64
	poolSize int
	closed   bool
}

func newRecoverableHandle(poolSize int) (*recoverableHandle, error) {
	h, err := gusset.Open(gusset.WithPoolSize(poolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, err
	}
	return &recoverableHandle{h: h, gen: 1, poolSize: poolSize}, nil
}

func (rh *recoverableHandle) get() (*gusset.Handle, uint64) {
	rh.mu.RLock()
	h, gen := rh.h, rh.gen
	rh.mu.RUnlock()
	return h, gen
}

func (rh *recoverableHandle) recover(failedGen uint64) (recovered bool, err error) {
	rh.mu.Lock()
	defer rh.mu.Unlock()
	if rh.closed || rh.gen != failedGen {
		return false, nil
	}
	old := rh.h
	rh.h = nil
	if old != nil {
		_ = old.Close()
	}
	fresh, err := gusset.Open(gusset.WithPoolSize(rh.poolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return false, err
	}
	rh.h = fresh
	rh.gen++
	return true, nil
}

func (rh *recoverableHandle) close() {
	rh.mu.Lock()
	rh.closed = true
	old := rh.h
	rh.h = nil
	rh.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func buildPanicStorm(cfg RunConfig) (*scenarioRuntime, error) {
	rh, err := newRecoverableHandle(cfg.PoolSize)
	if err != nil {
		return nil, fmt.Errorf("open handle: %w", err)
	}
	seed := cfg.Seed

	work := func(ctx context.Context, _ int, seq uint64, _ time.Time) RequestOutcome {
		return runPanicRequest(ctx, rh, seed, seq)
	}
	return &scenarioRuntime{
		work:    work,
		cleanup: rh.close,
	}, nil
}

func runPanicRequest(ctx context.Context, rh *recoverableHandle, seed, seq uint64) RequestOutcome {
	h, gen := rh.get()
	if h == nil {
		return RequestOutcome{Poisoned: true}
	}
	rng := rand.New(rand.NewPCG(seed^0x9e3779b97f4a7c15, seq))
	roll := rng.IntN(100)

	var payload []byte
	switch {
	case roll < 4:
		payload = []byte{1} // Mode 1: plain panic
	case roll < 7:
		payload = []byte{12} // Mode 12: 1 MiB string panic payload truncation
	case roll < 10:
		payload = []byte{15, 2} // Mode 15: drop-bomb destructor panic
	default:
		payload = []byte{0, byte(seq), byte(seq >> 8)} // Mode 0: healthy echo
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := h.Call(callCtx, payload)
	if err == nil {
		return RequestOutcome{
			Succeeded:        true,
			BytesTransferred: int64(len(payload) + len(res)),
		}
	}

	var out RequestOutcome
	switch {
	case errors.Is(err, gusset.ErrPanic):
		out.Panic = true
		rec, recErr := rh.recover(gen)
		if recErr != nil {
			out.UnexpectedError = true
		} else if rec {
			out.Recovered = true
		}
	case errors.Is(err, gusset.ErrPoisoned) || errors.Is(err, gusset.ErrClosed):
		out.Poisoned = true
		rec, recErr := rh.recover(gen)
		if recErr != nil {
			out.UnexpectedError = true
		} else if rec {
			out.Recovered = true
		}
	case errors.Is(err, context.DeadlineExceeded):
		out.DeadlineExceeded = true
	case errors.Is(err, context.Canceled):
		out.Canceled = true
	default:
		out.UnexpectedError = true
	}
	return out
}

func buildLargeTransfer(cfg RunConfig) (*scenarioRuntime, error) {
	h, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, fmt.Errorf("open handle: %w", err)
	}
	maxMiB := cfg.MaxPayloadMiB
	if maxMiB < 1 {
		maxMiB = 64
	}
	sizes := payloadSizesMiB(maxMiB)
	seed := cfg.Seed

	work := func(ctx context.Context, _ int, seq uint64, _ time.Time) RequestOutcome {
		rng := rand.New(rand.NewPCG(seed^0x517cc1b727220a95, seq))
		sizeBytes := sizes[int(seq)%len(sizes)] * 1024 * 1024
		seedByte := byte(rng.Uint32())
		if seq%2 == 0 {
			return runMode0BufferRoundTrip(ctx, h, sizeBytes, seedByte)
		}
		return runMode16ChunkedAlloc(ctx, h, sizeBytes, seedByte)
	}
	return &scenarioRuntime{
		work:    work,
		cleanup: func() { _ = h.Close() },
	}, nil
}

func payloadSizesMiB(maxMiB int) []int {
	candidates := []int{1, 4, 16, 64}
	var out []int
	for _, c := range candidates {
		if c <= maxMiB {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		out = []int{1}
	}
	return out
}

func runMode0BufferRoundTrip(ctx context.Context, h *gusset.Handle, size int, seedByte byte) RequestOutcome {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	inBuf, err := h.NewBuffer(size)
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	defer func() { _ = inBuf.Free() }()

	err = inBuf.Write(func(data []byte) error {
		if len(data) != size {
			return fmt.Errorf("buffer holds %d bytes, want %d", len(data), size)
		}
		// Header, midpoint, and tail sentinels (mode 0 echoes the full buffer).
		data[0] = 0
		data[1] = seedByte
		data[size/2] = seedByte ^ 0x5A
		data[size-1] = seedByte ^ 0xA5
		return nil
	})
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}

	outBuf, err := h.CallBuffer(callCtx, inBuf)
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	defer func() { _ = outBuf.Free() }()

	var ok bool
	err = outBuf.Read(func(p []byte) error {
		ok = len(p) == size &&
			p[0] == 0 &&
			p[1] == seedByte &&
			p[size/2] == (seedByte^0x5A) &&
			p[size-1] == (seedByte^0xA5)
		return nil
	})
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	return RequestOutcome{
		Succeeded:        ok,
		UnexpectedError:  !ok,
		BytesTransferred: int64(size * 2),
	}
}

func runMode16ChunkedAlloc(ctx context.Context, h *gusset.Handle, size int, seedByte byte) RequestOutcome {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req := make([]byte, 6)
	req[0] = 16
	binary.LittleEndian.PutUint32(req[1:5], uint32(size))
	req[5] = seedByte

	ticket, err := h.Submit(callCtx, req)
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	outBuf, err := h.WaitBuffer(callCtx, ticket)
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	defer func() { _ = outBuf.Free() }()

	var ok bool
	err = outBuf.Read(func(p []byte) error {
		ok = len(p) == size &&
			p[0] == seedByte &&
			p[size/2] == (byte(size/2)^seedByte) &&
			p[size-1] == (byte(size-1)^seedByte)
		return nil
	})
	if err != nil {
		return classifyStandardOutcome(err, false, 0)
	}
	return RequestOutcome{
		Succeeded:        ok,
		UnexpectedError:  !ok,
		BytesTransferred: int64(len(req) + size),
	}
}

func buildMemLimit(cfg RunConfig) (*scenarioRuntime, error) {
	h, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, fmt.Errorf("open handle: %w", err)
	}
	budgetMiB := cfg.MemBudgetMiB
	if budgetMiB < 32 {
		budgetMiB = 256
	}
	budgetBytes := int64(budgetMiB) * 1024 * 1024
	prevLimit := debug.SetMemoryLimit(-1)
	gusset.AdviseMemoryLimit(budgetBytes)

	stopCh := make(chan struct{})
	var adviserWG sync.WaitGroup
	adviserWG.Add(1)
	go func() {
		defer adviserWG.Done()
		tk := time.NewTicker(50 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				gusset.AdviseMemoryLimit(budgetBytes)
			case <-stopCh:
				return
			}
		}
	}()

	maxMiB := cfg.MaxPayloadMiB
	if maxMiB < 1 {
		maxMiB = 4
	}
	seed := cfg.Seed

	work := func(ctx context.Context, _ int, seq uint64, _ time.Time) RequestOutcome {
		rng := rand.New(rand.NewPCG(seed^0x2545f4914f6cdd1d, seq))
		// Churn Go heap alongside Rust buffers so GOMEMLIMIT + AdviseMemoryLimit
		// actively pace GC.
		goChurn := make([]byte, (256+rng.IntN(768))*1024)
		goChurn[0] = byte(seq)
		goChurn[len(goChurn)-1] = byte(seq >> 8)

		sizeMiB := 1 + rng.IntN(maxMiB)
		sizeBytes := sizeMiB * 1024 * 1024
		seedByte := byte(rng.Uint32())

		var out RequestOutcome
		if seq%2 == 0 {
			out = runMode0BufferRoundTrip(ctx, h, sizeBytes, seedByte)
		} else {
			out = runMode16ChunkedAlloc(ctx, h, sizeBytes, seedByte)
		}
		gusset.AdviseMemoryLimit(budgetBytes)
		_ = goChurn[0]
		return out
	}

	return &scenarioRuntime{
		work: work,
		cleanup: func() {
			close(stopCh)
			adviserWG.Wait()
			_ = h.Close()
			debug.SetMemoryLimit(prevLimit)
		},
	}, nil
}

func buildSoakMixed(cfg RunConfig) (*scenarioRuntime, error) {
	mainH, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return nil, fmt.Errorf("open main handle: %w", err)
	}
	panicRH, err := newRecoverableHandle(max(2, cfg.PoolSize/2))
	if err != nil {
		_ = mainH.Close()
		return nil, fmt.Errorf("open panic handle: %w", err)
	}

	budgetMiB := cfg.MemBudgetMiB
	if budgetMiB < 32 {
		budgetMiB = 256
	}
	budgetBytes := int64(budgetMiB) * 1024 * 1024
	prevLimit := debug.SetMemoryLimit(-1)
	gusset.AdviseMemoryLimit(budgetBytes)

	stopCh := make(chan struct{})
	var adviserWG sync.WaitGroup
	adviserWG.Add(1)
	go func() {
		defer adviserWG.Done()
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				gusset.AdviseMemoryLimit(budgetBytes)
			case <-stopCh:
				return
			}
		}
	}()

	spinIters := cfg.SpinIters
	if spinIters == 0 {
		spinIters = 250_000
	}
	spinPayload := make([]byte, 5)
	spinPayload[0] = 11
	binary.LittleEndian.PutUint32(spinPayload[1:5], spinIters)

	maxMiB := cfg.MaxPayloadMiB
	if maxMiB < 1 {
		maxMiB = 4
	}
	seed := cfg.Seed

	work := func(ctx context.Context, _ int, seq uint64, _ time.Time) RequestOutcome {
		rng := rand.New(rand.NewPCG(seed, seq))
		roll := rng.IntN(100)
		switch {
		case roll < 45:
			// Oversubscribed CPU work (mode 11).
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			res, err := mainH.Call(callCtx, spinPayload)
			return classifyStandardOutcome(err, len(res) == 8, int64(len(spinPayload)+len(res)))
		case roll < 70:
			// Deadline storm (modes 5 and 9).
			if roll < 58 {
				dl := time.Duration(10+rng.IntN(25)) * time.Millisecond
				callCtx, cancel := context.WithTimeout(ctx, dl)
				defer cancel()
				res, err := mainH.Call(callCtx, []byte{5, 15})
				return classifyDeadlineOutcome(err, int64(2+len(res)))
			}
			dl := time.Duration(5+rng.IntN(15)) * time.Millisecond
			callCtx, cancel := context.WithTimeout(ctx, dl)
			defer cancel()
			res, err := mainH.Call(callCtx, []byte{9, 2, 0, byte(seq)})
			return classifyDeadlineOutcome(err, int64(4+len(res)))
		case roll < 85:
			// Multi-MiB transfers (modes 0 and 16) + Go heap churn.
			goChurn := make([]byte, 256*1024)
			goChurn[0] = byte(seq)
			sizeBytes := (1 + rng.IntN(maxMiB)) * 1024 * 1024
			seedByte := byte(rng.Uint32())
			var out RequestOutcome
			if seq%2 == 0 {
				out = runMode0BufferRoundTrip(ctx, mainH, sizeBytes, seedByte)
			} else {
				out = runMode16ChunkedAlloc(ctx, mainH, sizeBytes, seedByte)
			}
			_ = goChurn[0]
			return out
		default:
			// Panic containment & recovery (modes 1, 12, 15 on isolated handle).
			return runPanicRequest(ctx, panicRH, seed, seq)
		}
	}

	return &scenarioRuntime{
		work: work,
		cleanup: func() {
			close(stopCh)
			adviserWG.Wait()
			_ = mainH.Close()
			panicRH.close()
			debug.SetMemoryLimit(prevLimit)
		},
	}, nil
}

func classifyStandardOutcome(err error, valid bool, bytes int64) RequestOutcome {
	if err == nil {
		return RequestOutcome{
			Succeeded:        valid,
			UnexpectedError:  !valid,
			BytesTransferred: bytes,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return RequestOutcome{DeadlineExceeded: true}
	}
	if errors.Is(err, context.Canceled) {
		return RequestOutcome{Canceled: true}
	}
	if errors.Is(err, gusset.ErrPanic) {
		return RequestOutcome{Panic: true, UnexpectedError: true}
	}
	if errors.Is(err, gusset.ErrPoisoned) {
		return RequestOutcome{Poisoned: true, UnexpectedError: true}
	}
	return RequestOutcome{UnexpectedError: true}
}

func classifyDeadlineOutcome(err error, bytes int64) RequestOutcome {
	if err == nil {
		return RequestOutcome{Succeeded: true, BytesTransferred: bytes}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return RequestOutcome{DeadlineExceeded: true}
	}
	if errors.Is(err, context.Canceled) {
		return RequestOutcome{Canceled: true}
	}
	return RequestOutcome{UnexpectedError: true}
}
