package traceextract

import (
	"context"
	"strings"
	"testing"
)

type testKey struct{}

type stubCarrier struct {
	tid [16]byte
	sid [8]byte
}

func (c stubCarrier) TraceID() [16]byte { return c.tid }
func (c stubCarrier) SpanID() [8]byte   { return c.sid }

type typedNilCarrier struct {
	tid [16]byte
}

func (c *typedNilCarrier) TraceID() [16]byte { return c.tid }
func (c *typedNilCarrier) SpanID() [8]byte   { return [8]byte{} }

func TestExtract_ExtractorPrecedenceAndFallback(t *testing.T) {
	carrierTID := [16]byte{1, 2, 3}
	carrierSID := [8]byte{4, 5}
	extTID := [16]byte{9, 8, 7}
	extSID := [8]byte{6, 5}

	ctx := context.WithValue(context.Background(), testKey{}, stubCarrier{tid: carrierTID, sid: carrierSID})

	// Extractor returns true: takes precedence over carrier.
	tid, sid, flags, ok, err := Extract(ctx, func(context.Context) ([16]byte, [8]byte, bool) {
		return extTID, extSID, true
	}, testKey{})
	if err != nil || !ok || tid != extTID || sid != extSID || flags != 0 {
		t.Fatalf("extractor hit: got (%x, %x, %#02x, %v, %v)", tid, sid, flags, ok, err)
	}

	// Extractor returns false: falls back to carrier.
	tid, sid, flags, ok, err = Extract(ctx, func(context.Context) ([16]byte, [8]byte, bool) {
		return [16]byte{}, [8]byte{}, false
	}, testKey{})
	if err != nil || !ok || tid != carrierTID || sid != carrierSID || flags != 0 {
		t.Fatalf("extractor fallback: got (%x, %x, %#02x, %v, %v)", tid, sid, flags, ok, err)
	}

	// Nil extractor: uses carrier.
	tid, sid, flags, ok, err = Extract(ctx, nil, testKey{})
	if err != nil || !ok || tid != carrierTID || sid != carrierSID || flags != 0 {
		t.Fatalf("nil extractor: got (%x, %x, %#02x, %v, %v)", tid, sid, flags, ok, err)
	}

	// Empty context: returns ok == false, err == nil.
	tid, sid, flags, ok, err = Extract(context.Background(), nil, testKey{})
	if err != nil || ok || tid != ([16]byte{}) || sid != ([8]byte{}) || flags != 0 {
		t.Fatalf("empty ctx: got (%x, %x, %#02x, %v, %v)", tid, sid, flags, ok, err)
	}

	// Nil context: returns ok == false, err == nil.
	//lint:ignore SA1012 intentionally testing nil context safety
	tid, sid, flags, ok, err = Extract(nil, func(context.Context) ([16]byte, [8]byte, bool) {
		t.Fatal("extractor should not be called for nil ctx")
		return [16]byte{}, [8]byte{}, false
	}, testKey{})
	if err != nil || ok || flags != 0 {
		t.Fatalf("nil ctx: got (%x, %x, %#02x, %v, %v)", tid, sid, flags, ok, err)
	}
}

func TestExtract_PanicsRecovered(t *testing.T) {
	_, _, _, ok, err := Extract(context.Background(), func(context.Context) ([16]byte, [8]byte, bool) {
		panic("boom extractor")
	}, testKey{})
	if ok || err == nil || !strings.Contains(err.Error(), "trace extractor panicked: boom extractor") {
		t.Fatalf("expected extractor panic error, got ok=%v err=%v", ok, err)
	}

	var nilCarrier *typedNilCarrier
	ctx := context.WithValue(context.Background(), testKey{}, nilCarrier)
	_, _, _, ok, err = Extract(ctx, nil, testKey{})
	if ok || err == nil || !strings.Contains(err.Error(), "trace carrier") {
		t.Fatalf("expected carrier panic error, got ok=%v err=%v", ok, err)
	}
}
