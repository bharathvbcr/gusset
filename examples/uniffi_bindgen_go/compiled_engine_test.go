//go:build gusset_uniffi_engine

package uniffi_bindgen_go_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	uniffi "github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go"
)

// compiledEngineOpcode is the opcode the test registers the compiled engine
// under. Nonzero, so the engine never takes the global slot the other tests'
// WithDiagnosticEngine handles fall back from.
const compiledEngineOpcode = 0x55

// compiledEngineRegistered guards the one registration this process may make.
var compiledEngineRegistered atomic.Bool

func ensureCompiledEngineRegistered(t *testing.T) {
	t.Helper()
	if compiledEngineRegistered.CompareAndSwap(false, true) {
		if err := uniffi.RegisterCompiledEngine(compiledEngineOpcode); err != nil {
			t.Fatalf("RegisterCompiledEngine: %v", err)
		}
	}
}

// The typed client against the compiled Rust engine, through a real Gusset
// handle with no diagnostic engine: Go -> Client -> GussetTransport ->
// gusset_submit -> the engine init_uniffi_engine registered -> back. Run by
// `make test-uniffi-link`, which builds the umbrella archive and links this
// binary against it.
func TestCompiledEngine_TypedClientMatchesGolden(t *testing.T) {
	if !compiledEngineRegistered.CompareAndSwap(false, true) {
		t.Fatal("the engine registry and its operations counter are process-wide, and the golden replay needs a fresh counter; run this test with -count=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	tr := uniffi.NewGussetTransport(h)
	client := uniffi.NewClient(tr)
	upper := uniffi.TextTransformRequest{Text: "straße", ToUppercase: true}

	// Before registration the opcode has no engine, and Gusset refuses the
	// call without poisoning the handle. So every answer below comes from the
	// engine init_uniffi_engine registered, not from a fallback.
	_, err = client.TransformText(ctx, upper)
	refusal := fmt.Sprintf("no engine handler registered for opcode %d", compiledEngineOpcode)
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("before registration: got %v, want an error containing %q", err, refusal)
	}

	if err := uniffi.RegisterCompiledEngine(compiledEngineOpcode); err != nil {
		t.Fatal(err)
	}
	if err := uniffi.RegisterCompiledEngine(compiledEngineOpcode); err == nil {
		t.Fatal("a second registration of the same opcode was accepted")
	}

	// Rust's str::to_uppercase applies Unicode's special casing, ß -> SS. Go's
	// strings.ToUpper, which the Go reference engine uses, leaves ß alone and
	// answers STRAßE. Only the compiled engine gives this answer.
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

	// A fresh handle reaches the same registered engine: its process-wide
	// counter carries on from the five golden operations.
	h2, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		t.Fatalf("Open after the panic: %v", err)
	}
	defer h2.Close()
	c2 := uniffi.NewClient(uniffi.NewGussetTransport(h2))
	calc, err := c2.Calculate(ctx, uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 2, B: 3})
	if err != nil || calc.Result != 5 || calc.OperationsTotal != 6 {
		t.Fatalf("Calculate on a fresh handle: got %+v, %v; want 5 with OperationsTotal 6", calc, err)
	}

	// ResetCompiledEngine resets engine-scoped state (OPERATIONS_COUNTER -> 0).
	if err := uniffi.ResetCompiledEngine(); err != nil {
		t.Fatalf("ResetCompiledEngine: %v", err)
	}
	calcAfterReset, err := c2.Calculate(ctx, uniffi.CalculateRequest{Op: uniffi.OpAdd, A: 1, B: 1})
	if err != nil || calcAfterReset.Result != 2 || calcAfterReset.OperationsTotal != 1 {
		t.Fatalf("Calculate after reset: got %+v, %v; want 2 with OperationsTotal 1", calcAfterReset, err)
	}
}

// Verifies typed UniFFI calls at 4096 B, 4097 B, 64 KiB, and 1 MiB wire sizes
// succeed transparently without ErrInputTooLarge and leave Stats().LiveBytes == 0.
func TestCompiledEngine_LargePayloadsThresholdAndZeroLeaks(t *testing.T) {
	ensureCompiledEngineRegistered(t)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// TransformText wire framing overhead is 7 bytes:
	// 1 (fn_id) + 4 (string length) + 1 (to_uppercase) + 1 (reverse).
	const wireOverhead = 7
	wireSizes := []int{
		4096,        // exact inline ceiling (Handle.Call)
		4097,        // 1 byte over ceiling (Handle.NewBuffer + Handle.CallBuffer)
		64 * 1024,   // 64 KiB
		1024 * 1024, // 1 MiB
	}

	for _, wireSize := range wireSizes {
		t.Run(fmt.Sprintf("wire_%dB", wireSize), func(t *testing.T) {
			textLen := wireSize - wireOverhead
			input := strings.Repeat("a", textLen)
			want := strings.Repeat("A", textLen)

			resp, err := client.TransformText(ctx, uniffi.TextTransformRequest{
				Text:        input,
				ToUppercase: true,
				Reverse:     false,
			})
			if err != nil {
				t.Fatalf("TransformText(wire=%dB): %v", wireSize, err)
			}
			if errors.Is(err, gusset.ErrInputTooLarge) {
				t.Fatalf("TransformText(wire=%dB) unexpectedly returned ErrInputTooLarge", wireSize)
			}
			if resp.Length != int32(textLen) || resp.Transformed != want {
				t.Fatalf("TransformText(wire=%dB): length=%d (want %d), match=%v",
					wireSize, resp.Length, textLen, resp.Transformed == want)
			}
			if live := gusset.Stats().LiveBytes; live != 0 {
				t.Fatalf("after TransformText(wire=%dB): Stats().LiveBytes = %d, want 0", wireSize, live)
			}
		})
	}
}

// Verifies cooperative cancellation (I3, R9) through DispatchContext in the
// compiled Rust engine.
func TestCompiledEngine_CooperativeCancellation(t *testing.T) {
	ensureCompiledEngineRegistered(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err = client.ExecuteSlowJob(ctx, 5*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecuteSlowJob with 30ms deadline: got %v, want context.DeadlineExceeded", err)
	}
}

// Verifies concurrent 64 KiB typed calls under bounded pool concurrency with
// zero leaked Rust buffers.
func TestCompiledEngine_ConcurrentLargeTypedCalls(t *testing.T) {
	ensureCompiledEngineRegistered(t)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	const goroutines = 32
	const textLen = 64*1024 - 7
	input := strings.Repeat("b", textLen)

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			resp, err := client.TransformText(ctx, uniffi.TextTransformRequest{
				Text:        input,
				ToUppercase: true,
			})
			if err != nil {
				errCh <- err
				return
			}
			if resp.Length != int32(textLen) || resp.Transformed[0] != 'B' || resp.Transformed[textLen-1] != 'B' {
				errCh <- fmt.Errorf("unexpected response length=%d", resp.Length)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if live := gusset.Stats().LiveBytes; live != 0 {
		t.Fatalf("after concurrent 64KiB typed calls: Stats().LiveBytes = %d, want 0", live)
	}
}
