//go:build gusset_uniffi_engine

package uniffi_bindgen_go_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	uniffi "github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go"
)

// compiledEngineRan guards the one golden replay this process may run (the
// engine's operations counter is process-wide).
var compiledEngineRan atomic.Bool

// The typed client against the compiled Rust engine, through a real Gusset
// handle with zero manual cgo init shims: `gusset_core::export_engines!`
// installed `"uniffi"` automatically inside `gusset_init`, and Go opens it via
// `gusset.WithEngineName("uniffi")`. Run by `make test-uniffi-link`.
func TestCompiledEngine_TypedClientMatchesGolden(t *testing.T) {
	if !compiledEngineRan.CompareAndSwap(false, true) {
		t.Fatal("the engine's operations counter is process-wide, and the golden replay needs a fresh counter; run this test with -count=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithEngineName("uniffi"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	tr := uniffi.NewGussetTransport(h)
	client := uniffi.NewClient(tr)
	upper := uniffi.TextTransformRequest{Text: "straße", ToUppercase: true}

	// Rust's str::to_uppercase applies Unicode's special casing, ß -> SS. Go's
	// strings.ToUpper, which the Go reference engine uses, leaves ß alone and
	// answers STRAßE. Only the auto-registered compiled engine gives this answer.
	res, err := client.TransformText(ctx, upper)
	if err != nil || res.Transformed != "STRASSE" || res.Length != 7 {
		t.Fatalf("TransformText(straße, upper): got %+v, %v; want STRASSE, length 7", res, err)
	}

	// Every golden vector, opcodes 1-4 in file order, byte for byte. The
	// counter is still fresh: TransformText does not count operations.
	replayGolden(t, "compiled Rust engine", tr)

	// The last vector panicked inside Rust. Gusset contained it, and the
	// handle that ran it is poisoned.
	if _, err := client.TransformText(ctx, upper); !errors.Is(err, uniffi.ErrHandlePoisoned) {
		t.Fatalf("after the panic vector: got %v, want ErrHandlePoisoned", err)
	}

	// A fresh handle reaches the same auto-registered engine: its process-wide
	// counter carries on from the five golden operations.
	h2, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithEngineName("uniffi"))
	if err != nil {
		t.Fatalf("Open after the panic: %v", err)
	}
	defer h2.Close()
	calc, err := uniffi.NewClient(uniffi.NewGussetTransport(h2)).Calculate(ctx,
		uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 2, B: 3})
	if err != nil || calc.Result != 5 || calc.OperationsTotal != 6 {
		t.Fatalf("Calculate on a fresh handle: got %+v, %v; want 5 with OperationsTotal 6", calc, err)
	}
}

func encodeStreamDemoConfig(totalBytes, pageSize, hostTurns, holdBytes, panicOnTurn uint32) []byte {
	cfg := make([]byte, 20)
	binary.LittleEndian.PutUint32(cfg[0:4], totalBytes)
	binary.LittleEndian.PutUint32(cfg[4:8], pageSize)
	binary.LittleEndian.PutUint32(cfg[8:12], hostTurns)
	binary.LittleEndian.PutUint32(cfg[12:16], holdBytes)
	binary.LittleEndian.PutUint32(cfg[16:20], panicOnTurn)
	return cfg
}

// Verifies acceptance criterion: Handle.OpenSession streams a 1 MiB payload in
// 64 KiB pages with peak live Rust buffer bytes under 128 KiB, and executes 500
// host-callback turns without deadlocking a 4-worker pool.
func TestCompiledEngine_OpenSessionStreamingAndHostCallbacks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithEngineName("stream_demo"))
	if err != nil {
		t.Fatalf("Open stream_demo: %v", err)
	}
	defer h.Close()

	baseLive := gusset.Stats().LiveBytes

	// 1. Stream 1 MiB in 64 KiB pages + 500 host-callback turns.
	const (
		totalBytes = 1 << 20 // 1 MiB
		pageSize   = 64 << 10
		hostTurns  = 500
	)
	var hostCalls int
	sess, err := h.OpenSession(
		ctx,
		encodeStreamDemoConfig(totalBytes, pageSize, hostTurns, 0, 0),
		gusset.WithHostHandler(func(_ context.Context, _ []byte) ([]byte, error) {
			hostCalls++
			var reply [8]byte
			binary.LittleEndian.PutUint64(reply[:], 1)
			return reply[:], nil
		}),
	)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer sess.Close()

	var (
		received     int
		peakLiveDiff uint64
		donePayload  []byte
	)
	for {
		chunk, err := sess.Next(ctx)
		if live := gusset.Stats().LiveBytes; live > baseLive && live-baseLive > peakLiveDiff {
			peakLiveDiff = live - baseLive
		}
		if errors.Is(err, io.EOF) {
			donePayload = chunk
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if len(chunk) != pageSize {
			t.Fatalf("page size = %d, want %d", len(chunk), pageSize)
		}
		for i, b := range chunk {
			if want := byte((received + i) & 0xff); b != want {
				t.Fatalf("byte %d = %d, want %d", received+i, b, want)
			}
		}
		received += len(chunk)
	}

	if received != totalBytes {
		t.Fatalf("received %d bytes, want %d", received, totalBytes)
	}
	if hostCalls != hostTurns {
		t.Fatalf("hostCalls = %d, want %d", hostCalls, hostTurns)
	}
	if len(donePayload) != 8 || binary.LittleEndian.Uint64(donePayload) != hostTurns {
		t.Fatalf("final accumulator = %x, want %d", donePayload, hostTurns)
	}
	if peakLiveDiff >= 128<<10 {
		t.Fatalf("peak live Rust bytes delta = %d, want < %d (128 KiB)", peakLiveDiff, 128<<10)
	}
	if after := gusset.Stats().LiveBytes; after != baseLive {
		t.Fatalf("live Rust bytes after stream completion = %d, want baseline %d", after, baseLive)
	}

	// 2. Concurrent host-callback sessions exceeding the 4-worker pool size (8 sessions x 20 turns).
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := h.OpenSession(
				ctx,
				encodeStreamDemoConfig(8192, 4096, 20, 0, 0),
				gusset.WithHostHandler(func(_ context.Context, _ []byte) ([]byte, error) {
					var r [8]byte
					binary.LittleEndian.PutUint64(r[:], 1)
					return r[:], nil
				}),
			)
			if err != nil {
				errCh <- err
				return
			}
			defer s.Close()
			for {
				_, err := s.Next(ctx)
				if errors.Is(err, io.EOF) {
					return
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent session failed: %v", err)
	}
}

// Verifies acceptance criterion: closing a handle, cancelling a session context,
// or hitting ErrPanic releases all Rust session state (gusset_alloc_stats returns
// to baseline live bytes), and per-handle session limits are enforced.
func TestCompiledEngine_SessionCleanupAndLimits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	const holdBytes = 32 << 10 // 32 KiB per session in BufferAlloc

	// 1. Handle.Close drops abandoned sessions and restores baseline LiveBytes.
	baseLive := gusset.Stats().LiveBytes
	h1, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithEngineName("stream_demo"))
	if err != nil {
		t.Fatalf("Open h1: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := h1.OpenSession(ctx, encodeStreamDemoConfig(65536, 4096, 0, holdBytes, 0)); err != nil {
			t.Fatalf("OpenSession %d: %v", i, err)
		}
	}
	if live := gusset.Stats().LiveBytes; live < baseLive+4*holdBytes {
		t.Fatalf("expected live bytes >= %d while 4 sessions open, got %d", baseLive+4*holdBytes, live)
	}
	if err := h1.Close(); err != nil {
		t.Fatalf("h1.Close: %v", err)
	}
	if after := gusset.Stats().LiveBytes; after != baseLive {
		t.Fatalf("live bytes after Handle.Close = %d, want baseline %d", after, baseLive)
	}

	// 2. Context cancellation releases session state while handle stays open.
	h2, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithEngineName("stream_demo"))
	if err != nil {
		t.Fatalf("Open h2: %v", err)
	}
	defer h2.Close()

	baseLive = gusset.Stats().LiveBytes
	sess, err := h2.OpenSession(ctx, encodeStreamDemoConfig(65536, 4096, 0, holdBytes, 0))
	if err != nil {
		t.Fatalf("OpenSession h2: %v", err)
	}
	if live := gusset.Stats().LiveBytes; live < baseLive+holdBytes {
		t.Fatalf("expected live bytes >= %d with open session, got %d", baseLive+holdBytes, live)
	}
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, err := sess.Next(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next with cancelled ctx: got %v, want context.Canceled", err)
	}
	if after := gusset.Stats().LiveBytes; after != baseLive {
		t.Fatalf("live bytes after session context cancel = %d, want baseline %d", after, baseLive)
	}

	// 3. Panic inside a session poisons the handle and drops all session state on it.
	h3, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithEngineName("stream_demo"))
	if err != nil {
		t.Fatalf("Open h3: %v", err)
	}
	defer h3.Close()

	baseLive = gusset.Stats().LiveBytes
	// Open a sibling session holding 32 KiB plus a panicking session holding 32 KiB.
	if _, err := h3.OpenSession(ctx, encodeStreamDemoConfig(65536, 4096, 0, holdBytes, 0)); err != nil {
		t.Fatalf("OpenSession sibling: %v", err)
	}
	panicSess, err := h3.OpenSession(ctx, encodeStreamDemoConfig(65536, 4096, 0, holdBytes, 1))
	if err != nil {
		t.Fatalf("OpenSession panicSess: %v", err)
	}
	if _, err := panicSess.Next(ctx); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("panicSess.Next: got %v, want ErrPanic", err)
	}
	if after := gusset.Stats().LiveBytes; after != baseLive {
		t.Fatalf("live bytes after ErrPanic = %d, want baseline %d", after, baseLive)
	}

	// 4. Per-handle session limit (64) is enforced.
	h4, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithEngineName("stream_demo"))
	if err != nil {
		t.Fatalf("Open h4: %v", err)
	}
	defer h4.Close()
	for i := 0; i < 64; i++ {
		if _, err := h4.OpenSession(ctx, encodeStreamDemoConfig(1024, 512, 0, 0, 0)); err != nil {
			t.Fatalf("OpenSession %d within limit failed: %v", i, err)
		}
	}
	if _, err := h4.OpenSession(ctx, encodeStreamDemoConfig(1024, 512, 0, 0, 0)); err == nil {
		t.Fatal("65th concurrent session on one handle succeeded, want per-handle session limit error")
	}
}
