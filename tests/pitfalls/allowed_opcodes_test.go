//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.

package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func TestAllowedOpcodes_OpenValidation(t *testing.T) {
	cases := []struct {
		name string
		opts []gusset.Option
	}{
		{
			name: "empty allowlist",
			opts: []gusset.Option{gusset.WithAllowedOpcodes()},
		},
		{
			name: "default opcode not in allowlist (WithOpcode before WithAllowedOpcodes)",
			opts: []gusset.Option{gusset.WithOpcode(1), gusset.WithAllowedOpcodes(2)},
		},
		{
			name: "default opcode not in allowlist (WithAllowedOpcodes before WithOpcode)",
			opts: []gusset.Option{gusset.WithAllowedOpcodes(2), gusset.WithOpcode(1)},
		},
		{
			name: "implicit default opcode 0 not in allowlist",
			opts: []gusset.Option{gusset.WithAllowedOpcodes(1, 2)},
		},
		{
			name: "last WithAllowedOpcodes empty overrides earlier valid allowlist",
			opts: []gusset.Option{gusset.WithAllowedOpcodes(0), gusset.WithAllowedOpcodes()},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := gusset.Open(tc.opts...)
			if err == nil {
				_ = h.Close()
				t.Fatalf("expected Open to fail with ErrBadArg, got nil error")
			}
			if !errors.Is(err, gusset.ErrBadArg) {
				t.Fatalf("expected ErrBadArg, got: %v", err)
			}
		})
	}

	// Last option wins: a valid WithAllowedOpcodes after an empty one succeeds.
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithAllowedOpcodes(), gusset.WithAllowedOpcodes(0))
	if err != nil {
		t.Fatalf("expected later valid WithAllowedOpcodes to override empty one, got: %v", err)
	}
	_ = h.Close()
}

func TestAllowedOpcodes_EnforcedAcrossCallCallBufferAndSubmit(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gusset.WithAllowedOpcodes(0, 2),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. No context opcode uses default opcode 0 -> succeeds.
	res, err := h.Call(ctx, []byte{0, 11, 22})
	if err != nil {
		t.Fatalf("Call with default opcode failed: %v", err)
	}
	if !bytes.Equal(res, []byte{0, 11, 22}) {
		t.Fatalf("Call echo mismatch: got %v", res)
	}

	// 2. Explicit allowed opcode 0 -> succeeds.
	res, err = h.Call(gusset.ContextWithOpcode(ctx, 0), []byte{0, 33})
	if err != nil {
		t.Fatalf("Call with allowed opcode 0 failed: %v", err)
	}
	if !bytes.Equal(res, []byte{0, 33}) {
		t.Fatalf("Call opcode 0 echo mismatch: got %v", res)
	}

	// 3. Explicit allowed opcode 2 -> passes allowlist and reaches Rust
	//    (unregistered opcode fails in Rust, NOT with ErrOpcodeNotAllowed).
	_, err = h.Call(gusset.ContextWithOpcode(ctx, 2), []byte{0, 44})
	if err == nil {
		t.Fatal("expected unregistered opcode 2 to fail in Rust")
	}
	if errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("allowed opcode 2 must not fail with ErrOpcodeNotAllowed: %v", err)
	}
	if !strings.Contains(err.Error(), "no engine handler registered") {
		t.Fatalf("expected Rust 'no engine handler registered' error for opcode 2, got: %v", err)
	}

	// 4. Disallowed opcode 0x7fff_0001 -> fails with ErrOpcodeNotAllowed on Call, CallBuffer, and Submit.
	const disallowed uint32 = 0x7fff_0001
	disallowedStr := fmt.Sprintf("%d", disallowed)
	badCtx := gusset.ContextWithOpcode(ctx, disallowed)

	_, err = h.Call(badCtx, []byte{1}) // payload byte 1 would panic diagnostic engine if it reached Rust
	if !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Call with disallowed opcode: got %v, want ErrOpcodeNotAllowed", err)
	}
	if !strings.Contains(err.Error(), disallowedStr) {
		t.Fatalf("Call error %q does not include rejected opcode %s", err.Error(), disallowedStr)
	}

	staging, err := h.NewStagingBuffer(8)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	if err := staging.Write(func(b []byte) error {
		b[0] = 1
		return nil
	}); err != nil {
		_ = staging.Free()
		t.Fatalf("Write failed: %v", err)
	}
	buf, err := staging.Seal()
	if err != nil {
		_ = staging.Free()
		t.Fatalf("Seal failed: %v", err)
	}
	defer buf.Free()

	_, err = h.CallBuffer(badCtx, buf)
	if !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("CallBuffer with disallowed opcode: got %v, want ErrOpcodeNotAllowed", err)
	}
	if !strings.Contains(err.Error(), disallowedStr) {
		t.Fatalf("CallBuffer error %q does not include rejected opcode %s", err.Error(), disallowedStr)
	}

	_, err = h.Submit(badCtx, []byte{1})
	if !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Submit([]byte) with disallowed opcode: got %v, want ErrOpcodeNotAllowed", err)
	}

	_, err = h.Submit(badCtx, buf)
	if !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Submit(*Buffer) with disallowed opcode: got %v, want ErrOpcodeNotAllowed", err)
	}

	// 5. Non-uint32 integer stored under OpcodeContextKey is also enforced.
	nonUint32Ctx := context.WithValue(ctx, gusset.OpcodeContextKey, int(99))
	_, err = h.Call(nonUint32Ctx, []byte{0})
	if !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Call with non-uint32 disallowed opcode: got %v, want ErrOpcodeNotAllowed", err)
	}

	// 6. Handle is NOT poisoned by any of the rejected calls above.
	res, err = h.Call(ctx, []byte{0, 77})
	if err != nil {
		t.Fatalf("handle should remain healthy after rejected opcodes, got: %v", err)
	}
	if !bytes.Equal(res, []byte{0, 77}) {
		t.Fatalf("post-rejection echo mismatch: got %v", res)
	}
}

func TestAllowedOpcodes_FailsImmediatelyWhenPoolIsFull(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithDiagnosticEngine(),
		gusset.WithAllowedOpcodes(0),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Occupy the sole pool permit for 400ms (diagnostic mode 9 sleeps N*10ms).
	ticket, err := h.Submit(ctx, []byte{9, 40})
	if err != nil {
		t.Fatalf("Submit blocker failed: %v", err)
	}

	badCtx := gusset.ContextWithOpcode(ctx, 0x7fff_0001)
	staging, err := h.NewStagingBuffer(4)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	buf, err := staging.Seal()
	if err != nil {
		_ = staging.Free()
		t.Fatalf("Seal failed: %v", err)
	}
	defer buf.Free()

	start := time.Now()
	if _, err := h.Call(badCtx, []byte{0}); !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Call on full pool: got %v, want ErrOpcodeNotAllowed", err)
	}
	if _, err := h.CallBuffer(badCtx, buf); !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("CallBuffer on full pool: got %v, want ErrOpcodeNotAllowed", err)
	}
	if _, err := h.Submit(badCtx, []byte{0}); !errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("Submit on full pool: got %v, want ErrOpcodeNotAllowed", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("disallowed opcode calls blocked on full pool for %v (expected immediate return)", elapsed)
	}

	// Blocker completes normally and permit is cleanly returned.
	if _, err := h.Wait(ctx, ticket); err != nil {
		t.Fatalf("Wait for blocker failed: %v", err)
	}
	res, err := h.Call(ctx, []byte{0, 5})
	if err != nil {
		t.Fatalf("post-full-pool Call failed: %v", err)
	}
	if !bytes.Equal(res, []byte{0, 5}) {
		t.Fatalf("post-full-pool echo mismatch: got %v", res)
	}
}

func TestAllowedOpcodes_UnrestrictedByDefault(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Without WithAllowedOpcodes, arbitrary context opcodes still reach Rust.
	_, err = h.Call(gusset.ContextWithOpcode(ctx, 12345), []byte{0})
	if err == nil {
		t.Fatal("expected unregistered opcode 12345 to fail in Rust")
	}
	if errors.Is(err, gusset.ErrOpcodeNotAllowed) {
		t.Fatalf("handle without WithAllowedOpcodes must not return ErrOpcodeNotAllowed: %v", err)
	}
	if !strings.Contains(err.Error(), "no engine handler registered") {
		t.Fatalf("expected Rust 'no engine handler registered' error, got: %v", err)
	}
}
