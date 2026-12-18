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

// Extractor is a per-handle callback that extracts OpenTelemetry trace and
// span IDs from a context. Returning ok == false falls back to the carrier key.
type Extractor = func(context.Context) ([16]byte, [8]byte, bool)

// Extract reads trace and span IDs from ctx.
//
// If extractor is non-nil, it is invoked first under open-coded panic recovery.
// When extractor returns ok == true, those IDs are returned without inspecting
// carrierKey. When extractor is nil or returns false, ctx.Value(carrierKey) is
// checked for a Carrier and read under open-coded panic recovery.
func Extract(ctx context.Context, extractor Extractor, carrierKey any) (traceID [16]byte, spanID [8]byte, ok bool, err error) {
	if ctx == nil {
		return [16]byte{}, [8]byte{}, false, nil
	}
	if extractor != nil {
		traceID, spanID, ok, err = callExtractor(ctx, extractor)
		if err != nil || ok {
			return traceID, spanID, ok, err
		}
	}
	if sc, has := ctx.Value(carrierKey).(Carrier); has && sc != nil {
		traceID, spanID, err = ReadCarrier(sc)
		if err != nil {
			return [16]byte{}, [8]byte{}, false, err
		}
		return traceID, spanID, true, nil
	}
	return [16]byte{}, [8]byte{}, false, nil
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

// ReadCarrier copies the carrier's IDs, turning a panic in its methods (such
// as a typed-nil pointer receiver) into an error. The defer is open-coded so
// the hot path stays allocation-free.
func ReadCarrier(sc Carrier) (tid [16]byte, sid [8]byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			tid, sid = [16]byte{}, [8]byte{}
			err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
		}
	}()
	return sc.TraceID(), sc.SpanID(), nil
}
