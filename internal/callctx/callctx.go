// Package callctx implements pure-Go context extraction helpers shared by
// package gusset and internal/isolate.
package callctx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"
)

// TraceCarrier is the structural interface satisfied by trace correlation
// carriers (including gusset.TraceCarrier).
type TraceCarrier interface {
	TraceID() [16]byte
	SpanID() [8]byte
}

// TraceFlagsCarrier is the structural interface satisfied by trace carriers
// that also provide W3C trace-flags (including gusset.TraceFlagsCarrier).
type TraceFlagsCarrier interface {
	TraceCarrier
	TraceFlags() byte
}

// ReadTraceCarrier reads the carrier's trace ID, span ID, and W3C trace-flags
// byte, converting any panic in its methods (including typed-nil receivers)
// into an error.
//
// If sc implements TraceFlagsCarrier, its TraceFlags() byte is returned.
// Otherwise, if sc implements interface{ IsSampled() bool } and IsSampled()
// returns true, 0x01 is returned; otherwise 0x00.
//
// Returning values rather than writing through a pointer keeps the caller's
// header on the stack, and the single non-loop defer is open-coded so the hot
// path stays allocation-free.
func ReadTraceCarrier(sc TraceCarrier) (traceID [16]byte, spanID [8]byte, traceFlags byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
		}
	}()
	traceID = sc.TraceID()
	spanID = sc.SpanID()
	if fc, ok := sc.(TraceFlagsCarrier); ok {
		traceFlags = fc.TraceFlags()
	} else if s, ok := sc.(interface{ IsSampled() bool }); ok && s.IsSampled() {
		traceFlags = 0x01
	}
	return traceID, spanID, traceFlags, nil
}

// ParseOpcode converts a context opcode value into a uint32.
//
// It handles uint32 without reflection (ContextWithOpcode's type) and accepts
// all signed and unsigned integer kinds, including named integer types, within
// [0, math.MaxUint32]. Negative, overflowing, and non-integer values are
// rejected rather than truncated.
func ParseOpcode(opVal any) (uint32, error) {
	const reject = "gusset: opcode does not fit in uint32"
	if v, ok := opVal.(uint32); ok { // ContextWithOpcode's type: no reflection
		return v, nil
	}
	// Any integer kind, named types included (`type Op uint16`).
	rv := reflect.ValueOf(opVal)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := rv.Int()
		if n < 0 || n > math.MaxUint32 {
			return 0, errors.New(reject)
		}
		return uint32(n), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		n := rv.Uint()
		if n > math.MaxUint32 {
			return 0, errors.New(reject)
		}
		return uint32(n), nil
	default:
		return 0, fmt.Errorf("gusset: opcode context value must be an integer, got %T", opVal)
	}
}

// RelativeTimeoutNS computes the relative timeout in nanoseconds from ctx's
// deadline.
//
// It returns 0 for a nil context or one with no deadline, 1 for a context that
// is already cancelled or expired (never 0, which means no deadline), and the
// positive remaining duration in nanoseconds otherwise.
func RelativeTimeoutNS(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	if ctx.Err() != nil {
		return 1 // Already expired or cancelled
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	if remaining := time.Until(deadline); remaining > 0 {
		return uint64(remaining.Nanoseconds())
	}
	return 1 // Already expired
}
