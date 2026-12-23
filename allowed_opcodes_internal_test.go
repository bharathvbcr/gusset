package gusset

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestAllowedOpcodes_DeduplicatesAndCopiesInputSlice(t *testing.T) {
	input := []uint32{5, 0, 2, 5, 0, 2}
	opt := WithAllowedOpcodes(input...)

	// Mutating the caller's slice after constructing the Option must not affect Open.
	input[0] = 999
	input[1] = 888

	h1, err := Open(WithPoolSize(1), WithOpcode(0), opt)
	if err != nil {
		t.Fatalf("Open h1 failed: %v", err)
	}
	defer h1.Close()

	want := []uint32{0, 2, 5}
	if !slices.Equal(h1.state.allowedOpcodes, want) {
		t.Fatalf("h1.state.allowedOpcodes = %v, want %v", h1.state.allowedOpcodes, want)
	}

	// Reusing the same Option on a second handle with a different defaultOpcode works.
	h2, err := Open(WithPoolSize(1), WithOpcode(2), opt)
	if err != nil {
		t.Fatalf("Open h2 failed: %v", err)
	}
	defer h2.Close()

	if !slices.Equal(h2.state.allowedOpcodes, want) {
		t.Fatalf("h2.state.allowedOpcodes = %v, want %v", h2.state.allowedOpcodes, want)
	}
}

func TestCallHeaderIDs_AllowlistSmallAndLarge(t *testing.T) {
	small := []uint32{0, 2}
	large := make([]uint32, 32)
	for i := range large {
		large[i] = uint32(i * 3)
	}

	for _, tc := range []struct {
		name    string
		allowed []uint32
		hit     uint32
		miss    uint32
	}{
		{name: "small", allowed: small, hit: 2, miss: 0x7fff_0001},
		{name: "large", allowed: large, hit: 63, miss: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No context opcode keeps defaultOpcode.
			hdr, err := callHeaderIDs(context.Background(), 0, 0, tc.allowed, nil)
			if err != nil {
				t.Fatalf("no-opcode callHeaderIDs failed: %v", err)
			}
			if hdr.Reserved != 0 {
				t.Fatalf("hdr.Reserved = %d, want 0", hdr.Reserved)
			}

			// Allowed context opcode succeeds and sets header.Reserved.
			ctxHit := ContextWithOpcode(context.Background(), tc.hit)
			hdr, err = callHeaderIDs(ctxHit, 0, 0, tc.allowed, nil)
			if err != nil {
				t.Fatalf("allowed opcode %d failed: %v", tc.hit, err)
			}
			if hdr.Reserved != tc.hit {
				t.Fatalf("hdr.Reserved = %d, want %d", hdr.Reserved, tc.hit)
			}

			// Disallowed context opcode returns ErrOpcodeNotAllowed and names the opcode.
			ctxMiss := ContextWithOpcode(context.Background(), tc.miss)
			_, err = callHeaderIDs(ctxMiss, 0, 0, tc.allowed, nil)
			if !errors.Is(err, ErrOpcodeNotAllowed) {
				t.Fatalf("disallowed opcode %d: got %v, want ErrOpcodeNotAllowed", tc.miss, err)
			}
			if !strings.Contains(err.Error(), "opcode") {
				t.Fatalf("error %q should include rejected opcode", err.Error())
			}
		})
	}
}

func TestCallHeaderIDs_AllowlistCheckIsZeroAlloc(t *testing.T) {
	allowed := []uint32{0, 2, 7, 42}
	ctxAllowed := ContextWithOpcode(context.Background(), 2)
	allocs := testing.AllocsPerRun(1000, func() {
		hdr, err := callHeaderIDs(ctxAllowed, 0, 0, allowed, nil)
		if err != nil || hdr.Reserved != 2 {
			t.Fatalf("unexpected result: hdr=%+v err=%v", hdr, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("callHeaderIDs with allowed opcode allocated %.1f allocs/run, want 0", allocs)
	}
}

func TestCallAndSubmitWithAllowedOpcodes_NoExtraAllocs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping alloc comparison in -short mode")
	}
	h, err := Open(WithPoolSize(4), WithDiagnosticEngine(), WithAllowedOpcodes(0, 2))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	ctx := ContextWithOpcode(context.Background(), 0)
	payload := []byte{0}

	// Warm up pool and waitChan cache.
	for i := 0; i < 8; i++ {
		if _, err := h.Call(ctx, payload); err != nil {
			t.Fatalf("warmup Call failed: %v", err)
		}
	}

	callAllocs := testing.AllocsPerRun(100, func() {
		res, err := h.Call(ctx, payload)
		if err != nil {
			t.Fatalf("Call failed: %v", err)
		}
		_ = res
	})
	if callAllocs > 1 {
		t.Fatalf("Call with WithAllowedOpcodes allocated %.1f allocs/run, want <= 1", callAllocs)
	}

	submitAllocs := testing.AllocsPerRun(100, func() {
		ticket, err := h.Submit(ctx, payload)
		if err != nil {
			t.Fatalf("Submit failed: %v", err)
		}
		res, err := h.Wait(ctx, ticket)
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		_ = res
	})
	if submitAllocs > 1 {
		t.Fatalf("Submit+Wait with WithAllowedOpcodes allocated %.1f allocs/run, want <= 1", submitAllocs)
	}
}
