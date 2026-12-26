package gusset

import (
	"context"
	"fmt"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Option configures Handle settings.
//
// Option is a func type, so nil compiles. A nil Option passed to Open is an
// error matching ErrBadArg, returned before anything is allocated; Open does not
// panic and does not skip it, because an Option the caller meant to apply and
// forgot to build (a failed constructor's zero value) would otherwise be dropped
// without a word.
type Option func(*handleConfig)

type handleConfig struct {
	poolSize uint32
	// poolSizeErr is why the last WithPoolSize value was refused, nil when it
	// was valid. Open returns it.
	poolSizeErr error
	callFlags   uint32
	// pipeOnly skips the shared-memory completion ring, so every completion
	// crosses the pipe. Unexported: it exists for tests and A/B benchmarks.
	pipeOnly          bool
	defaultOpcode     uint32
	allowedOpcodes    []uint32
	allowedOpcodesSet bool
	bufferBudget      int64
	maxUncollected    int
	maxUncollectedSet bool
	maxUncollectedErr error
	traceExtractor    func(context.Context) ([16]byte, [8]byte, bool)
	spinPolicy        SpinPolicy
	spinPolicyErr     error
	observer          func(CallStats)
}

// SpinPolicy selects how aggressively Gusset's Go handoff and Rust worker pool
// spin-poll before parking.
type SpinPolicy uint8

const (
	// SpinBalanced is the default policy. It polls briefly for serial calls
	// when CPU headroom is available and parks idle workers and readers.
	SpinBalanced SpinPolicy = iota
	// SpinLowCPU disables Go waiter polling, Go completion-reader polling, and
	// Rust worker spin-before-park so callers and workers park immediately
	// instead of burning CPU cycles. Recommended under tight container CPU
	// quotas.
	SpinLowCPU
	// SpinLowLatency extends quiet reader polling up to 2 concurrent callers
	// when GOMAXPROCS >= 4, trading extra CPU cycles for lower wakeup latency
	// on dedicated cores.
	SpinLowLatency
)

// WithSpinPolicy configures the spin-wait policy for both the Go completion
// handoff and the Rust worker pool on this handle.
//
// An unknown SpinPolicy value is refused by Open with an error matching
// [ErrBadArg]. The default when omitted is [SpinBalanced].
func WithSpinPolicy(p SpinPolicy) Option {
	return func(c *handleConfig) {
		switch p {
		case SpinBalanced, SpinLowCPU, SpinLowLatency:
			c.spinPolicyErr = nil
			c.spinPolicy = p
		default:
			c.spinPolicyErr = &Error{
				Code: ErrBadArg.Code,
				Msg:  fmt.Sprintf("invalid spin policy %d", p),
			}
		}
	}
}

// MaxPoolSize mirrors gusset::pool::MAX_POOL_SIZE.
//
// Each worker is an OS thread with an 8 MiB stack, so the pool size is a bounded
// resource request, not a free dial. Rust refuses anything larger; this constant
// lets callers check before they ask.
const MaxPoolSize = 1024

// WithPoolSize sets the worker thread pool size for this handle.
//
// Values above MaxPoolSize are not silently clamped: Open returns an error, because
// a caller who asked for 10,000 workers and quietly received 1024 would keep the
// wrong capacity model. Values below 1 are refused too, with an error that says
// so: 0 is not "use the default". Both refusals match [ErrBadArg].
func WithPoolSize(n int) Option {
	return func(c *handleConfig) {
		switch {
		case n < 1:
			c.poolSizeErr = &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("pool_size must be at least 1 (got %d)", n)}
		case n > MaxPoolSize:
			c.poolSizeErr = &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("pool_size %d exceeds maximum %d (each worker is an OS thread with an 8 MiB stack)", n, MaxPoolSize)}
		default:
			c.poolSizeErr = nil
			c.poolSize = uint32(n)
		}
	}
}

// withPipeOnly keeps every completion on the pipe (no completion ring).
func withPipeOnly() Option {
	return func(c *handleConfig) { c.pipeOnly = true }
}

// WithDiagnosticEngine routes this handle's calls to Gusset's built-in diagnostic
// engine when no adopter engine is registered in Rust.
//
// The diagnostic engine selects its behaviour from the first input byte, including
// several deliberate panics, so it must never see untrusted data. Gusset's own panic
// zoo and pitfall suite use it; production callers must not. Without this option a
// handle with no registered engine refuses every submission instead of falling back
// to an implicit echo-or-panic engine.
func WithDiagnosticEngine() Option {
	return func(c *handleConfig) {
		c.callFlags |= ffi.FlagDiagnosticEngine
	}
}

// WithBufferBudget caps the bytes of live buffers allocated with NewBuffer on
// this handle; NewBuffer beyond it returns ErrBufferBudget. 0 (the default)
// means unlimited. A negative budget is refused by Open, with an error matching
// [ErrBadArg], rather than read as unlimited: a caller who asked for a cap and
// got the sign wrong would otherwise get no cap at all, silently.
//
// Rust memory is invisible to Go's GC pacer and each *Buffer is a tiny Go
// object, so a caller that loops on NewBuffer without Free can reach an OOM
// long before any GC runs the AddCleanup backstop. The budget turns that into
// an error at the allocation that crossed it. Result buffers (WaitBuffer,
// CallBuffer) are not charged: refusing them would lose finished work.
func WithBufferBudget(bytes int64) Option {
	return func(c *handleConfig) {
		c.bufferBudget = bytes
	}
}

// WithOpcode sets the default engine dispatch opcode for this handle (R9).
// Dispatches to an engine registered with that opcode in Rust without payload byte mangling.
//
// The opcode picks the engine, by this rule:
//
//   - Opcode 0, the default, runs the one global engine that Rust installed
//     with set_engine_handler. Without one, the call is refused rather than
//     run against a built-in engine (see WithDiagnosticEngine).
//   - A nonzero opcode runs only the engine registered for exactly that opcode
//     with register_engine. The global engine never serves it, and neither does
//     the diagnostic engine. With no registration the call fails with
//     "no engine handler registered for opcode N"; the handle is not poisoned.
//
// So every opcode a handle (or a ContextWithOpcode call) uses needs its own
// registration in Rust. The registry is process-global, shared by every handle,
// and set_engine_handler replaces the global engine instead of refusing a
// second install, so with several engines in one process give each a nonzero
// opcode. docs/adoption.md covers re-registering engines after a poisoned handle.
func WithOpcode(opcode uint32) Option {
	return func(c *handleConfig) {
		c.defaultOpcode = opcode
	}
}

// WithAllowedOpcodes restricts the opcodes this handle will accept from
// [ContextWithOpcode] or [OpcodeContextKey] (R9).
//
// When set, every submission whose context carries an opcode outside this
// allowlist is rejected with an error matching [ErrOpcodeNotAllowed] before
// acquiring a pool permit or crossing FFI. Calling Open with an empty allowlist
// or with a default opcode (from [WithOpcode], or 0 by default) that is not in
// the allowlist fails with an error matching [ErrBadArg].
//
// Handles opened without WithAllowedOpcodes preserve unrestricted
// ContextWithOpcode dispatch.
func WithAllowedOpcodes(opcodes ...uint32) Option {
	cp := append([]uint32(nil), opcodes...)
	return func(c *handleConfig) {
		c.allowedOpcodesSet = true
		c.allowedOpcodes = cp
	}
}

// DefaultMaxUncollected is the default ceiling on completed results that may sit
// uncollected in memory before backpressure or ErrTooManyUncollected throttles Submit.
const DefaultMaxUncollected = 1024

// WithMaxUncollected sets the maximum number of completed results that may sit
// uncollected in memory before backpressure or [ErrTooManyUncollected] throttles Submit.
// 0 means unlimited. A negative value is refused with an error matching [ErrBadArg].
func WithMaxUncollected(n int) Option {
	return func(c *handleConfig) {
		if n < 0 {
			c.maxUncollectedErr = &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("max uncollected must not be negative (got %d); 0 means unlimited", n)}
			return
		}
		c.maxUncollectedErr = nil
		c.maxUncollected = n
		c.maxUncollectedSet = true
	}
}

// WithTraceExtractor configures a per-handle callback that extracts trace and
// span IDs from each call's context without requiring per-call [SpanContextKey]
// wrapping (R9).
//
// When set, fn is invoked on every Call, CallBuffer, and Submit before any pool
// permit is acquired. If fn returns ok == true, the returned trace and span IDs
// populate CallHeader.TraceID and CallHeader.SpanID. If fn returns false (or is
// nil), Gusset falls back to reading a [TraceCarrier] from [SpanContextKey].
//
// fn returns no trace flags, so IDs it supplies travel with trace-flags 0x00
// (unsampled), whatever the span's sampling decision and whatever carrier ctx
// holds. To send the sampled bit, have fn return false (or set no extractor)
// and put a [TraceFlagsCarrier], or a [TraceCarrier] with an IsSampled() bool
// method, under [SpanContextKey].
//
// A panic inside fn is recovered and returned as an error without leaking a
// pool permit.
func WithTraceExtractor(fn func(context.Context) ([16]byte, [8]byte, bool)) Option {
	return func(c *handleConfig) {
		c.traceExtractor = fn
	}
}

// WithCallObserver registers a callback that receives one [CallStats] for each
// completion the handle reads: how long the job queued and ran in Rust, how
// long the caller waited to be admitted, and the handle's gauges at that
// moment. A nil fn removes an observer set earlier. A handle without an
// observer asks its workers for no timings.
//
// fn usually runs on the goroutine that reads every completion of the handle,
// and sometimes on the one that submitted the job, so it can run concurrently
// with itself. Keep it short: until it returns no other completion is
// delivered. It must not call back into the handle, because a call that waits
// for a completion from there never returns. A panic in fn is recovered and
// logged. Calls still running when the handle closes may not be reported.
func WithCallObserver(fn func(CallStats)) Option {
	return func(c *handleConfig) {
		c.observer = fn
	}
}
