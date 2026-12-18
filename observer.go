package gusset

import (
	"context"
	"errors"
	"time"
)

// CallEvent describes Go-side lifecycle timings and the final outcome of a call.
//
// Timings are measured with Go's monotonic clock and cover the Go-side stages
// only: semaphore acquisition, submission-to-handoff round trip, and
// handoff-to-collection wait. Rust worker queue delay and worker execution time
// are not split.
type CallEvent struct {
	// Ticket is the job ticket id, or 0 if the call failed before submission.
	Ticket uint64
	// SemWait is the time spent waiting to acquire a pool semaphore permit.
	SemWait time.Duration
	// RoundTrip is the time from job submission to completion handoff in drainPipe,
	// or from submission to abandonment when the caller cancels before completion.
	RoundTrip time.Duration
	// CollectWait is the time from completion handoff in drainPipe to waiter collection.
	// Zero when the call failed before completion or was abandoned before completion landed.
	CollectWait time.Duration
	// Err is the final error returned for the call, or nil on success.
	Err error
	// ErrClass classifies Err into a stable low-cardinality label ("ok", "canceled",
	// "deadline_exceeded", "panic", "poisoned", "closed", "shutdown",
	// "too_many_uncollected", "bad_arg", or "error").
	ErrClass string
}

// CallObserver receives a [CallEvent] for each call lifecycle completed on a [Handle].
// Register one with [WithCallObserver].
type CallObserver func(CallEvent)

// callTiming holds per-ticket Go monotonic timestamps in handleState.callTimings.
// Stored in a nil-gated side map rather than on callResult so unobserved calls
// pay zero B/op and zero allocs/op.
type callTiming struct {
	semWait     time.Duration
	submittedAt time.Time
	deliveredAt time.Time
	valid       bool
}

// classifyCallError maps a call error to a stable, low-cardinality label
// without allocating.
func classifyCallError(err error) string {
	if err == nil {
		return "ok"
	}
	switch {
	case errors.Is(err, ErrTooManyUncollected):
		return "too_many_uncollected"
	case errors.Is(err, ErrShutdown):
		return "shutdown"
	case errors.Is(err, ErrPanic):
		return "panic"
	case errors.Is(err, ErrPoisoned):
		return "poisoned"
	case errors.Is(err, ErrClosed):
		return "closed"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrBadArg),
		errors.Is(err, ErrNilContext),
		errors.Is(err, ErrNilBuffer),
		errors.Is(err, ErrInputTooLarge),
		errors.Is(err, ErrUnknownTicket),
		errors.Is(err, ErrTicketBusy):
		return "bad_arg"
	default:
		return "error"
	}
}

// emitSubmitError invokes the observer for a submission that failed before a
// ticket was issued. Must be called with no handleState locks held.
func (s *handleState) emitSubmitError(semWait time.Duration, err error) {
	if s.observer == nil {
		return
	}
	if semWait < 0 {
		semWait = 0
	}
	s.observer(CallEvent{
		SemWait:  semWait,
		Err:      err,
		ErrClass: classifyCallError(err),
	})
}

// emitCallEvent computes lifecycle durations from timing and invokes the
// observer. Must be called with no handleState locks held.
func (s *handleState) emitCallEvent(ticket uint64, timing callTiming, err error) {
	if s.observer == nil || !timing.valid {
		return
	}
	now := time.Now()
	var roundTrip, collectWait time.Duration
	if !timing.submittedAt.IsZero() {
		if !timing.deliveredAt.IsZero() {
			roundTrip = timing.deliveredAt.Sub(timing.submittedAt)
			collectWait = now.Sub(timing.deliveredAt)
		} else {
			roundTrip = now.Sub(timing.submittedAt)
		}
	}
	if roundTrip < 0 {
		roundTrip = 0
	}
	if collectWait < 0 {
		collectWait = 0
	}
	semWait := timing.semWait
	if semWait < 0 {
		semWait = 0
	}
	s.observer(CallEvent{
		Ticket:      ticket,
		SemWait:     semWait,
		RoundTrip:   roundTrip,
		CollectWait: collectWait,
		Err:         err,
		ErrClass:    classifyCallError(err),
	})
}
