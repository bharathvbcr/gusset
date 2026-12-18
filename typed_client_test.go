package gusset_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// diagEchoJSONCodec prefixes JSON payloads with diagnostic mode 0 (echo) so
// TypedClient can round-trip typed Go structs directly against the built-in
// diagnostic engine without needing a custom Rust archive.
type diagEchoJSONCodec struct{}

func (diagEchoJSONCodec) Marshal(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 1+len(b))
	out[0] = 0 // diagnostic echo mode
	copy(out[1:], b)
	return out, nil
}

func (diagEchoJSONCodec) Unmarshal(data []byte, v any) error {
	if len(data) == 0 || data[0] != 0 {
		return errors.New("unexpected diagnostic echo prefix")
	}
	return json.Unmarshal(data[1:], v)
}

func TestEngineOpcode_DeterministicAndMatchesFNV1a(t *testing.T) {
	cases := []struct {
		name string
		want uint32
	}{
		{"solver", 0xe75143e6},
		{"selftest", 0x9692f9c3},
		{"uniffi", 0x682cfab8},
		{"stream_demo", 0xd3025a11},
	}
	for _, tc := range cases {
		got := gusset.EngineOpcode(tc.name)
		if got == 0 {
			t.Fatalf("EngineOpcode(%q) returned 0, must always be nonzero", tc.name)
		}
		if got != tc.want {
			t.Errorf("EngineOpcode(%q) = %#08x, want %#08x", tc.name, got, tc.want)
		}
	}
}

func TestWithEngineName_EmptyRefusedWithBadArg(t *testing.T) {
	h, err := gusset.Open(gusset.WithEngineName(""))
	if h != nil {
		_ = h.Close()
		t.Fatal("Open(WithEngineName(\"\")) returned a non-nil handle")
	}
	if !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("Open(WithEngineName(\"\")) err = %v, want ErrBadArg", err)
	}

	// Valid name opens cleanly and routes to that nonzero opcode (refused as unregistered).
	h2, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithEngineName("unregistered_engine"))
	if err != nil {
		t.Fatalf("Open(WithEngineName(valid)): %v", err)
	}
	defer h2.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = h2.Call(ctx, []byte{0})
	if err == nil || !strings.Contains(err.Error(), "no engine handler registered for opcode") {
		t.Fatalf("Call on unregistered named engine = %v, want unregistered opcode error", err)
	}

	// ContextWithEngineName overrides handle opcode for one call.
	ctx2 := gusset.ContextWithEngineName(ctx, "another_unregistered")
	_, err = h2.Call(ctx2, []byte{0})
	if err == nil || !strings.Contains(err.Error(), "no engine handler registered for opcode") {
		t.Fatalf("Call with ContextWithEngineName = %v, want unregistered opcode error", err)
	}
}

func TestTypedClient_InlineAndCallBufferWithZeroLeaks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	type payload struct {
		ID   int    `json:"id"`
		Body string `json:"body"`
	}

	client := gusset.NewTypedClient[payload, payload](h, diagEchoJSONCodec{})

	baseLive := gusset.Stats().LiveBytes

	// 1. Inline path (<= 4 KiB): exercises Handle.Call.
	small := payload{ID: 1, Body: "hello inline"}
	gotSmall, err := client.Call(ctx, small)
	if err != nil {
		t.Fatalf("TypedClient inline Call: %v", err)
	}
	if gotSmall != small {
		t.Fatalf("inline mismatch: got %+v, want %+v", gotSmall, small)
	}

	// 2. Large path (> 4 KiB): automatically switches to NewBuffer + CallBuffer
	// and frees every Buffer across repeated calls (zero leaks).
	large := payload{ID: 2, Body: strings.Repeat("A", 32<<10)}
	for i := 0; i < 50; i++ {
		large.ID = i
		got, err := client.Call(ctx, large)
		if err != nil {
			t.Fatalf("TypedClient large Call iter %d: %v", i, err)
		}
		if got.ID != large.ID || len(got.Body) != len(large.Body) {
			t.Fatalf("large mismatch iter %d: got id=%d len=%d", i, got.ID, len(got.Body))
		}
	}

	if after := gusset.Stats().LiveBytes; after != baseLive {
		t.Fatalf("live Rust bytes after 50 large TypedClient calls = %d, want baseline %d (buffer leak)", after, baseLive)
	}

	// 3. JSONCodec itself marshals and unmarshals cleanly.
	var jc gusset.JSONCodec
	raw, err := jc.Marshal(small)
	if err != nil {
		t.Fatalf("JSONCodec.Marshal: %v", err)
	}
	var decoded payload
	if err := jc.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("JSONCodec.Unmarshal: %v", err)
	}
	if decoded != small {
		t.Fatalf("JSONCodec roundtrip mismatch: got %+v, want %+v", decoded, small)
	}

	// 4. Defensive argument checks.
	if _, err := (*gusset.TypedClient[payload, payload])(nil).Call(ctx, small); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil client err = %v, want ErrNilHandle", err)
	}
	if _, err := gusset.NewTypedClient[payload, payload](h, nil).Call(ctx, small); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("nil codec err = %v, want ErrBadArg", err)
	}
	//lint:ignore SA1012 intentionally testing nil context refusal
	if _, err := client.Call(nil, small); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("nil ctx err = %v, want ErrNilContext", err)
	}
}

func TestOpenSession_DefensiveValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := (*gusset.Handle)(nil).OpenSession(ctx, nil); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil handle OpenSession = %v, want ErrNilHandle", err)
	}
	h, err := gusset.Open(gusset.WithPoolSize(1))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	//lint:ignore SA1012 intentionally testing nil context refusal
	if _, err := h.OpenSession(nil, nil); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("nil ctx OpenSession = %v, want ErrNilContext", err)
	}
	if _, err := h.OpenSession(ctx, nil, nil); !errors.Is(err, gusset.ErrBadArg) {
		t.Fatalf("nil SessionOption OpenSession = %v, want ErrBadArg", err)
	}
	var nilSess *gusset.Session
	if nilSess.ID() != 0 {
		t.Fatal("nil Session.ID() != 0")
	}
	if err := nilSess.Close(); err != nil {
		t.Fatalf("nil Session.Close() = %v", err)
	}
	if _, err := nilSess.Next(ctx); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil Session.Next() = %v, want ErrNilHandle", err)
	}
}
