// Package traceextract provides shared trace/span ID extraction and
// open-coded panic recovery for both package gusset and internal/isolate.
package traceextract

import (
	"context"
	"fmt"
)

// Carrier matches gusset.TraceCarrier structurally so both package gusset and
// internal/isolate can share extraction and panic recovery without an import
// cycle.
type Carrier interface {
	TraceID() [16]byte
	SpanID() [8]byte
}

// FlagsCarrier matches gusset.TraceFlagsCarrier structurally.
type FlagsCarrier interface {
	Carrier
	TraceFlags() byte
}

// Extractor is a per-handle callback that extracts OpenTelemetry trace and
// span IDs from a context. Returning ok == false falls back to the carrier key.
// It has no way to return trace flags: IDs from an Extractor carry trace-flags
// 0 (unsampled). A FlagsCarrier, or a Carrier with IsSampled() bool, is what
// conveys the sampled bit.
type Extractor = func(context.Context) ([16]byte, [8]byte, bool)

// Extract reads trace ID, span ID, and W3C trace flags from ctx.
//
// If extractor is non-nil, it is invoked first under open-coded panic recovery.
// When extractor returns ok == true, those IDs are returned with trace flags 0
// (unsampled) without inspecting carrierKey, even if it holds a FlagsCarrier
// with the sampled bit set. When extractor is nil or returns false,
// ctx.Value(carrierKey) is checked for a Carrier and read under open-coded
// panic recovery; its flags are those ReadCarrier reports.
func Extract(ctx context.Context, extractor Extractor, carrierKey any) (traceID [16]byte, spanID [8]byte, traceFlags byte, ok bool, err error) {
	if ctx == nil {
		return [16]byte{}, [8]byte{}, 0, false, nil
	}
	if extractor != nil {
		traceID, spanID, ok, err = callExtractor(ctx, extractor)
		if err != nil || ok {
			return traceID, spanID, 0, ok, err
		}
	}
	if sc, has := ctx.Value(carrierKey).(Carrier); has && sc != nil {
		traceID, spanID, traceFlags, err = ReadCarrier(sc)
		if err != nil {
			return [16]byte{}, [8]byte{}, 0, false, err
		}
		return traceID, spanID, traceFlags, true, nil
	}
	return [16]byte{}, [8]byte{}, 0, false, nil
}

// callExtractor invokes fn under open-coded panic recovery so a panicking
// user callback becomes an error without allocating on the non-panicking path.
func callExtractor(ctx context.Context, fn Extractor) (tid [16]byte, sid [8]byte, ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			tid, sid, ok = [16]byte{}, [8]byte{}, false
			err = fmt.Errorf("gusset: trace extractor panicked: %v", r)
		}
	}()
	tid, sid, ok = fn(ctx)
	return tid, sid, ok, nil
}

// ReadCarrier copies the carrier's IDs and W3C trace flags, turning a panic in
// its methods (such as a typed-nil pointer receiver) into an error. The defer
// is open-coded so the hot path stays allocation-free.
func ReadCarrier(sc Carrier) (tid [16]byte, sid [8]byte, flags byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			tid, sid, flags = [16]byte{}, [8]byte{}, 0
			err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
		}
	}()
	tid = sc.TraceID()
	sid = sc.SpanID()
	if fc, ok := sc.(FlagsCarrier); ok {
		flags = fc.TraceFlags()
	} else if s, ok := sc.(interface{ IsSampled() bool }); ok && s.IsSampled() {
		flags = 0x01
	}
	return tid, sid, flags, nil
}
