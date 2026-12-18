package isolate

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset"
)

type fixedCarrier struct {
	tid [16]byte
	sid [8]byte
}

func (f fixedCarrier) TraceID() [16]byte { return f.tid }
func (f fixedCarrier) SpanID() [8]byte   { return f.sid }

func TestReadContext_WithTraceExtractor(t *testing.T) {
	wantTID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	wantSID := [8]byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}

	var req request
	err := readContext(context.Background(), &req, func(context.Context) ([16]byte, [8]byte, bool) {
		return wantTID, wantSID, true
	})
	if err != nil {
		t.Fatalf("readContext: %v", err)
	}
	if req.Trace == nil {
		t.Fatalf("expected req.Trace to be populated")
	}
	var gotTID [16]byte
	var gotSID [8]byte
	copy(gotTID[:], req.Trace[:16])
	copy(gotSID[:], req.Trace[16:])
	if gotTID != wantTID || gotSID != wantSID {
		t.Fatalf("got trace=%x span=%x, want %x %x", gotTID, gotSID, wantTID, wantSID)
	}
}

func TestReadContext_SpanContextKeyPrecedenceOverExtractor(t *testing.T) {
	explicitTID := [16]byte{0xaa}
	explicitSID := [8]byte{0xbb}
	ctx := context.WithValue(context.Background(), gusset.SpanContextKey, fixedCarrier{tid: explicitTID, sid: explicitSID})

	called := false
	var req request
	err := readContext(ctx, &req, func(context.Context) ([16]byte, [8]byte, bool) {
		called = true
		return [16]byte{0x11}, [8]byte{0x22}, true
	})
	if err != nil {
		t.Fatalf("readContext: %v", err)
	}
	if called {
		t.Fatalf("extractor should not be called when SpanContextKey is set")
	}
	if req.Trace == nil || req.Trace[0] != 0xaa || req.Trace[16] != 0xbb {
		t.Fatalf("unexpected trace: %v", req.Trace)
	}
}

func TestReadContext_TraceExtractorPanicRecovered(t *testing.T) {
	var req request
	err := readContext(context.Background(), &req, func(context.Context) ([16]byte, [8]byte, bool) {
		panic("isolate extractor boom")
	})
	if err == nil || !strings.Contains(err.Error(), "trace extractor panicked") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}
	if req.Trace != nil {
		t.Fatalf("expected nil Trace on panic, got %v", req.Trace)
	}
}
