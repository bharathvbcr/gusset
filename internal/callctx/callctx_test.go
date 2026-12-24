package callctx

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

type stubCarrier struct {
	trace      [16]byte
	span       [8]byte
	panicTrace bool
	panicSpan  bool
}

func (s *stubCarrier) TraceID() [16]byte {
	if s.panicTrace {
		panic("trace boom")
	}
	return s.trace
}

func (s *stubCarrier) SpanID() [8]byte {
	if s.panicSpan {
		panic("span boom")
	}
	return s.span
}

type flagsCarrier struct {
	stubCarrier
	flags      byte
	panicFlags bool
}

func (f *flagsCarrier) TraceFlags() byte {
	if f.panicFlags {
		panic("flags boom")
	}
	return f.flags
}

type sampledCarrier struct {
	stubCarrier
	sampled      bool
	panicSampled bool
}

func (s *sampledCarrier) IsSampled() bool {
	if s.panicSampled {
		panic("sampled boom")
	}
	return s.sampled
}

type bothFlagsAndSampledCarrier struct {
	flagsCarrier
	sampled bool
}

func (b *bothFlagsAndSampledCarrier) IsSampled() bool {
	return b.sampled
}

func TestReadTraceCarrier(t *testing.T) {
	wantTrace := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	wantSpan := [8]byte{0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, 0xA8}

	tid, sid, flags, err := ReadTraceCarrier(&stubCarrier{trace: wantTrace, span: wantSpan})
	if err != nil {
		t.Fatalf("valid carrier: unexpected error %v", err)
	}
	if tid != wantTrace || sid != wantSpan || flags != 0 {
		t.Fatalf("got (%x, %x, 0x%02x), want (%x, %x, 0x00)", tid, sid, flags, wantTrace, wantSpan)
	}

	tid, sid, flags, err = ReadTraceCarrier(&flagsCarrier{
		stubCarrier: stubCarrier{trace: wantTrace, span: wantSpan},
		flags:       0x03,
	})
	if err != nil || tid != wantTrace || sid != wantSpan || flags != 0x03 {
		t.Fatalf("flags carrier: got (%x, %x, 0x%02x, %v), want flags 0x03", tid, sid, flags, err)
	}

	_, _, flags, err = ReadTraceCarrier(&sampledCarrier{
		stubCarrier: stubCarrier{trace: wantTrace, span: wantSpan},
		sampled:     true,
	})
	if err != nil || flags != 0x01 {
		t.Fatalf("sampled=true carrier: got (0x%02x, %v), want (0x01, nil)", flags, err)
	}

	_, _, flags, err = ReadTraceCarrier(&sampledCarrier{
		stubCarrier: stubCarrier{trace: wantTrace, span: wantSpan},
		sampled:     false,
	})
	if err != nil || flags != 0x00 {
		t.Fatalf("sampled=false carrier: got (0x%02x, %v), want (0x00, nil)", flags, err)
	}

	// TraceFlagsCarrier takes precedence over IsSampled.
	_, _, flags, err = ReadTraceCarrier(&bothFlagsAndSampledCarrier{
		flagsCarrier: flagsCarrier{
			stubCarrier: stubCarrier{trace: wantTrace, span: wantSpan},
			flags:       0x00,
		},
		sampled: true,
	})
	if err != nil || flags != 0x00 {
		t.Fatalf("both carrier: got (0x%02x, %v), want (0x00, nil)", flags, err)
	}

	if _, _, _, err := ReadTraceCarrier(&stubCarrier{panicTrace: true}); err == nil ||
		err.Error() != "gusset: trace carrier *callctx.stubCarrier panicked: trace boom" {
		t.Fatalf("panicking TraceID: got %v", err)
	}

	if _, _, _, err := ReadTraceCarrier(&stubCarrier{panicSpan: true}); err == nil ||
		err.Error() != "gusset: trace carrier *callctx.stubCarrier panicked: span boom" {
		t.Fatalf("panicking SpanID: got %v", err)
	}

	if _, _, _, err := ReadTraceCarrier(&flagsCarrier{panicFlags: true}); err == nil ||
		err.Error() != "gusset: trace carrier *callctx.flagsCarrier panicked: flags boom" {
		t.Fatalf("panicking TraceFlags: got %v", err)
	}

	if _, _, _, err := ReadTraceCarrier(&sampledCarrier{panicSampled: true}); err == nil ||
		err.Error() != "gusset: trace carrier *callctx.sampledCarrier panicked: sampled boom" {
		t.Fatalf("panicking IsSampled: got %v", err)
	}

	var typedNil *stubCarrier
	if _, _, _, err := ReadTraceCarrier(typedNil); err == nil ||
		!strings.HasPrefix(err.Error(), "gusset: trace carrier *callctx.stubCarrier panicked: ") {
		t.Fatalf("typed-nil carrier: got %v", err)
	}
}

func TestParseOpcode(t *testing.T) {
	type namedInt int
	type namedUint16 uint16

	valid := []struct {
		in   any
		want uint32
	}{
		{uint32(0), 0},
		{uint32(7), 7},
		{uint32(math.MaxUint32), math.MaxUint32},
		{int(0), 0},
		{int(42), 42},
		{int8(7), 7},
		{int16(7), 7},
		{int32(7), 7},
		{int64(math.MaxUint32), math.MaxUint32},
		{uint(7), 7},
		{uint8(7), 7},
		{uint16(7), 7},
		{uint64(math.MaxUint32), math.MaxUint32},
		{uintptr(7), 7},
		{namedInt(9), 9},
		{namedUint16(9), 9},
	}
	for _, tc := range valid {
		got, err := ParseOpcode(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseOpcode(%T(%v)) = %d, %v; want %d, nil", tc.in, tc.in, got, err, tc.want)
		}
	}

	overflow := []any{
		int(-1),
		int8(-1),
		int16(-1),
		int32(-1),
		int64(-1),
		int64(math.MaxUint32) + 1,
		uint64(1 << 32),
		uint64(math.MaxUint64),
		namedInt(-1),
	}
	for _, in := range overflow {
		got, err := ParseOpcode(in)
		if err == nil || err.Error() != "gusset: opcode does not fit in uint32" || got != 0 {
			t.Errorf("ParseOpcode(%T(%v)) = %d, %v; want 0, overflow error", in, in, got, err)
		}
	}

	nonInt := []any{nil, "7", 7.0, true, struct{}{}}
	for _, in := range nonInt {
		got, err := ParseOpcode(in)
		if err == nil || !strings.HasPrefix(err.Error(), "gusset: opcode context value must be an integer, got ") || got != 0 {
			t.Errorf("ParseOpcode(%T(%v)) = %d, %v; want 0, non-integer error", in, in, got, err)
		}
	}
}

func TestRelativeTimeoutNS(t *testing.T) {
	//lint:ignore SA1012 nil context is explicitly under test
	if got := RelativeTimeoutNS(nil); got != 0 {
		t.Fatalf("nil context = %d; want 0", got)
	}
	if got := RelativeTimeoutNS(context.Background()); got != 0 {
		t.Fatalf("Background = %d; want 0", got)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := RelativeTimeoutNS(cancelled); got != 1 {
		t.Fatalf("cancelled = %d; want 1", got)
	}

	expired, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if got := RelativeTimeoutNS(expired); got != 1 {
		t.Fatalf("expired = %d; want 1", got)
	}

	future, cancelFut := context.WithTimeout(context.Background(), time.Hour)
	defer cancelFut()
	got := RelativeTimeoutNS(future)
	if got == 0 || got > uint64(time.Hour) {
		t.Fatalf("future = %d; want in (0, %d]", got, uint64(time.Hour))
	}
}
