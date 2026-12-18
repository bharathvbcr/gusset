package gusset

import (
	"context"
	"testing"
	"time"
)

type spyOpcodeContext struct {
	context.Context
	opcodeLookups int
}

func (s *spyOpcodeContext) Value(key any) any {
	if key == OpcodeContextKey {
		s.opcodeLookups++
	}
	return s.Context.Value(key)
}

type pinnedTestTraceCarrier struct {
	traceID [16]byte
	spanID  [8]byte
}

func (c pinnedTestTraceCarrier) TraceID() [16]byte { return c.traceID }
func (c pinnedTestTraceCarrier) SpanID() [8]byte   { return c.spanID }

func TestCallHeaderIDs_PinnedOpcodeSkipsContextLookup(t *testing.T) {
	wantTrace := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	wantSpan := [8]byte{21, 22, 23, 24, 25, 26, 27, 28}

	base, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	base = context.WithValue(base, SpanContextKey, pinnedTestTraceCarrier{
		traceID: wantTrace,
		spanID:  wantSpan,
	})
	base = ContextWithOpcode(base, 999)

	spy := &spyOpcodeContext{Context: base}
	hdr, err := callHeaderIDs(spy, 0x3, 42, true)
	if err != nil {
		t.Fatalf("callHeaderIDs(pinned=true) failed: %v", err)
	}
	if spy.opcodeLookups != 0 {
		t.Fatalf("pinned handle queried OpcodeContextKey %d times, want 0", spy.opcodeLookups)
	}
	if hdr.Reserved != 42 {
		t.Fatalf("header.Reserved = %d, want 42", hdr.Reserved)
	}
	if hdr.Flags != 0x3 {
		t.Fatalf("header.Flags = %#x, want 0x3", hdr.Flags)
	}
	if hdr.TraceID != wantTrace {
		t.Fatalf("header.TraceID = %x, want %x", hdr.TraceID, wantTrace)
	}
	if hdr.SpanID != wantSpan {
		t.Fatalf("header.SpanID = %x, want %x", hdr.SpanID, wantSpan)
	}

	stampTimeout(spy, &hdr)
	if hdr.TimeoutNS == 0 {
		t.Fatal("stampTimeout did not populate TimeoutNS for pinned handle")
	}
}

func TestCallHeaderIDs_PinnedOpcodeIgnoresValidAndMalformedContextValues(t *testing.T) {
	cases := []struct {
		name      string
		val       any
		unpinWant uint32
		unpinErr  bool
	}{
		{name: "valid_override", val: uint32(77), unpinWant: 77, unpinErr: false},
		{name: "negative_int", val: -1, unpinErr: true},
		{name: "oversized_uint64", val: uint64(1) << 32, unpinErr: true},
		{name: "non_integer_string", val: "not-an-opcode", unpinErr: true},
	}

	const defaultOp = uint32(13)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), OpcodeContextKey, tc.val)

			hdr, err := callHeaderIDs(ctx, 0, defaultOp, true)
			if err != nil {
				t.Fatalf("pinned callHeaderIDs returned error for %v: %v", tc.val, err)
			}
			if hdr.Reserved != defaultOp {
				t.Fatalf("pinned header.Reserved = %d, want %d", hdr.Reserved, defaultOp)
			}

			hdrUnpinned, err := callHeaderIDs(ctx, 0, defaultOp, false)
			if tc.unpinErr {
				if err == nil {
					t.Fatalf("unpinned callHeaderIDs accepted malformed opcode %v", tc.val)
				}
			} else {
				if err != nil {
					t.Fatalf("unpinned callHeaderIDs failed for valid opcode %v: %v", tc.val, err)
				}
				if hdrUnpinned.Reserved != tc.unpinWant {
					t.Fatalf("unpinned header.Reserved = %d, want %d", hdrUnpinned.Reserved, tc.unpinWant)
				}
			}
		})
	}
}

func TestWithPinnedOpcode_OptionComposition(t *testing.T) {
	tests := []struct {
		name       string
		opts       []Option
		wantOpcode uint32
		wantPinned bool
	}{
		{
			name:       "default",
			opts:       nil,
			wantOpcode: 0,
			wantPinned: false,
		},
		{
			name:       "with_opcode_only",
			opts:       []Option{WithOpcode(7)},
			wantOpcode: 7,
			wantPinned: false,
		},
		{
			name:       "with_pinned_opcode_only",
			opts:       []Option{WithPinnedOpcode(7)},
			wantOpcode: 7,
			wantPinned: true,
		},
		{
			name:       "opcode_then_pinned",
			opts:       []Option{WithOpcode(1), WithPinnedOpcode(2)},
			wantOpcode: 2,
			wantPinned: true,
		},
		{
			name:       "pinned_then_opcode",
			opts:       []Option{WithPinnedOpcode(1), WithOpcode(2)},
			wantOpcode: 2,
			wantPinned: false,
		},
		{
			name:       "pinned_then_pinned",
			opts:       []Option{WithPinnedOpcode(1), WithPinnedOpcode(2)},
			wantOpcode: 2,
			wantPinned: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]Option{WithPoolSize(1)}, tc.opts...)
			h, err := Open(opts...)
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}
			defer h.Close()

			if h.state.defaultOpcode != tc.wantOpcode {
				t.Fatalf("defaultOpcode = %d, want %d", h.state.defaultOpcode, tc.wantOpcode)
			}
			if h.state.opcodePinned != tc.wantPinned {
				t.Fatalf("opcodePinned = %v, want %v", h.state.opcodePinned, tc.wantPinned)
			}
		})
	}
}
