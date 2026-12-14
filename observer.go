package gusset

import (
	"context"
	"time"
)

// CallEvent describes the outcome and per-phase durations of a single Gusset call.
type CallEvent struct {
	// Ticket is the job ticket assigned by Rust, or 0 if the call was rejected
	// before reaching Rust.
	Ticket uint64
	// Opcode is the engine dispatch opcode from CallHeader.reserved.
	Opcode uint32
	// SemWait is the time spent waiting for a pool semaphore permit in Go.
	SemWait time.Duration
	// UncollectedWait is the time spent waiting for the uncollected-result
	// ceiling to clear in Go.
	UncollectedWait time.Duration
	// RustQueueDelay is the time the job waited in the Rust worker queue
	// before a worker dequeued it. Zero on pipe-only handles, ring overflows,
	// or pre-Rust rejections.
	RustQueueDelay time.Duration
	// RustExecDuration is the time the Rust worker spent executing the engine
	// dispatch. Zero on pipe-only handles, ring overflows, or pre-Rust rejections.
	RustExecDuration time.Duration
	// Err is the call's error, or nil on success.
	Err error
}

// Observer receives per-call timing and outcome events from a Handle.
//
// Callbacks are never invoked while holding internal handle locks, so an
// Observer may safely call Handle.Stats() or export metrics. Implementations
// must be safe for concurrent use by multiple goroutines.
type Observer interface {
	// OnCall is called once per completed, abandoned, or rejected call with
	// its timing breakdown and terminal error.
	OnCall(CallEvent)
}

// WithObserver attaches an Observer to the Handle.
//
// When non-nil, Gusset measures Go semaphore and uncollected-ceiling wait
// durations, sets GUSSET_FLAG_TIMING on ring-enabled handles so Rust workers
// publish per-job queue delay and execution duration into the shared-memory
// completion ring, and invokes obs.OnCall for each completed, abandoned, or
// rejected call. Passing nil disables observation.
func WithObserver(obs Observer) Option {
	return func(c *handleConfig) {
		c.observer = obs
	}
}

// callTiming holds per-ticket phase timings in the handle's timing side map
// (allocated only when s.observer != nil so callResult stays unchanged).
type callTiming struct {
	opcode          uint32
	semWait         time.Duration
	uncollectedWait time.Duration
	rustQueueDelay  time.Duration
	rustExecDur     time.Duration
}

func (s *handleState) rejectOpcode(ctx context.Context) uint32 {
	if ctx != nil {
		if op, ok := ctx.Value(OpcodeContextKey).(uint32); ok {
			return op
		}
	}
	return s.defaultOpcode
}

func (s *handleState) popTimingLocked(ticket uint64) callTiming {
	if s.timings == nil {
		return callTiming{}
	}
	t := s.timings[ticket]
	delete(s.timings, ticket)
	return t
}

func (s *handleState) observeCall(ticket uint64, t callTiming, err error) {
	if s.observer == nil {
		return
	}
	s.observer.OnCall(CallEvent{
		Ticket:           ticket,
		Opcode:           t.opcode,
		SemWait:          t.semWait,
		UncollectedWait:  t.uncollectedWait,
		RustQueueDelay:   t.rustQueueDelay,
		RustExecDuration: t.rustExecDur,
		Err:              err,
	})
}
