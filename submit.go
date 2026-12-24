package gusset

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Call executes a unit of work synchronously within the caller's context deadline.
//
// Inputs up to 4 KiB travel inline; larger inputs (up to [MaxBufferBytes])
// automatically spill through a temporary Rust-owned buffer copied on the Go
// goroutine (R16), respecting [WithBufferBudget] and [ErrPoisoned], and freed
// before Call returns.
//
// Invariant: callers park on the Go semaphore, never blocking on an OS thread (I4).
func (h *Handle) Call(ctx context.Context, in []byte) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	res, err := h.state.call(ctx, in)
	runtime.KeepAlive(h)
	return res, err
}

func (s *handleState) call(ctx context.Context, in []byte) ([]byte, error) {
	if len(in) <= MaxInlineBytes {
		ticket, err := s.submitInput(ctx, in, nil, 0)
		if err != nil {
			return nil, err
		}
		return s.wait(ctx, ticket)
	}
	return s.callSpill(ctx, in)
}

// callSpill handles synchronous Call inputs above MaxInlineBytes (4 KiB) up
// to MaxBufferBytes by allocating a temporary Rust buffer via ffi.BufAlloc,
// copying in on the Go goroutine under cgoMu.RLock (R16), submitting by buffer
// ID, waiting for the result, and freeing the temporary buffer without creating
// a *Buffer wrapper or runtime.AddCleanup registration.
func (s *handleState) callSpill(ctx context.Context, in []byte) ([]byte, error) {
	n := len(in)
	if n > MaxBufferBytes {
		err := &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", MaxBufferBytes)}
		if s.observer != nil {
			s.emitSubmitError(0, err)
		}
		return nil, err
	}
	if s.closed.Load() || s.drainExited.Load() {
		err := s.closedErr()
		if s.observer != nil {
			s.emitSubmitError(0, err)
		}
		return nil, err
	}
	if s.poisoned.Load() {
		if s.observer != nil {
			s.emitSubmitError(0, errHandlePoisoned)
		}
		return nil, errHandlePoisoned
	}
	if err := ctx.Err(); err != nil {
		if s.observer != nil {
			s.emitSubmitError(0, err)
		}
		return nil, err
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudget(int64(n)) {
			if s.observer != nil {
				s.emitSubmitError(0, ErrBufferBudget)
			}
			return nil, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		if s.observer != nil {
			s.emitSubmitError(0, ErrClosed)
		}
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		if s.observer != nil {
			s.emitSubmitError(0, errHandlePoisoned)
		}
		return nil, errHandlePoisoned
	}
	bufID, slice, err := bufAllocFn(s.ptr, n)
	if err != nil {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.latchPoisoned()
		}
		if s.observer != nil {
			s.emitSubmitError(0, err)
		}
		return nil, err
	}
	copy(slice, in)
	s.cgoMu.RUnlock()

	ticket, err := s.submitInput(ctx, nil, nil, bufID)
	if err != nil {
		_ = s.bufFree(bufID)
		s.releaseBudget(charge)
		return nil, err
	}
	res, err := s.wait(ctx, ticket)
	_ = s.bufFree(bufID)
	s.releaseBudget(charge)
	return res, err
}

// CallBuffer is Call for a Rust-owned input buffer, returning an output buffer:
// the whole zero-copy round trip in one call. The output is Rust-owned when it
// is over 4 KiB or is the engine's own buffer, and 64-byte aligned Go memory
// otherwise, as for WaitBuffer.
//
// Call cannot express this. Its input is a []byte, and a []byte over 4 KiB is
// refused precisely because copying it would run on the cgo thread — so the
// payload sizes zero-copy exists for are exactly the ones Call rejects. Without
// this, every adopter following the zero-copy path hand-rolls Submit plus
// WaitBuffer, including the KeepAlive that stops the input Buffer's AddCleanup
// backstop from freeing Rust memory while Rust is still resolving its id.
//
// The caller owns both buffers. Free the input when the call returns, and the
// output when done with it; AddCleanup is a backstop on each, not a plan.
func (h *Handle) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if in == nil {
		return nil, ErrNilBuffer
	}
	if in.state == nil {
		return nil, errors.New("gusset: buffer is not initialized")
	}
	defer runtime.KeepAlive(in)
	ticket, err := h.state.submitInput(ctx, nil, in, 0)
	if err != nil {
		runtime.KeepAlive(h)
		return nil, err
	}
	out, err := h.state.waitBuffer(ctx, ticket)
	if out != nil {
		out.owner = h
	}
	runtime.KeepAlive(h)
	return out, err
}

// Submit submits a job asynchronously (accepts either []byte or *Buffer) and returns a ticket.
//
// Collect every ticket with Wait or WaitBuffer, or give it up with Discard. A
// finished job returns its pool permit before anyone Waits (DECISIONS
// 2026-09-30), so results accumulate on the handle until Wait, Discard or
// Close, up to a ceiling: [DefaultMaxUncollected] completed results, or
// whatever [WithMaxUncollected] set (0 removes the ceiling). At the ceiling
// Submit releases its pool permit and blocks until a Wait, WaitBuffer or
// Discard frees a slot (or the handle closes or is poisoned), so a single
// goroutine that Submits past the ceiling without collecting parks itself for
// good. The ceiling is soft by up to poolSize-1:
// the check is not atomic with the result being stored, so submitters already
// past it can still land their results. A ctx deadline (or cancel) is what ends
// the block, and the error then matches both [ErrTooManyUncollected] and
// ctx.Err(). Submit never returns [ErrTooManyUncollected] on its own.
//
// ctx only bounds Submit itself and stamps its deadline into the job. Cancelling
// ctx after Submit has returned does not cancel the job; only a [Handle.Wait]
// whose context ends asks the engine to stop it.
//
// A result over 4 KiB is held as Rust memory, which Go's GC pacer and
// GOMEMLIMIT do not see, so a fire-and-forget loop with the ceiling removed can
// exhaust memory long before the Go heap looks large.
func (h *Handle) Submit(ctx context.Context, in any) (uint64, error) {
	if h == nil || h.state == nil {
		return 0, ErrNilHandle
	}
	if ctx == nil {
		return 0, ErrNilContext
	}
	ticket, err := h.state.submit(ctx, in)
	runtime.KeepAlive(h)
	// A *Buffer argument is consumed for its id alone, so after that read nothing
	// references it and its AddCleanup backstop becomes eligible to run — freeing
	// the Rust buffer while, or before, Rust resolves the id. Keeping it alive until
	// submit has returned closes that window.
	runtime.KeepAlive(in)
	return ticket, err
}

// submit is the Submit(any) entry: it sorts the input by type and hands a
// typed pair to submitInput. Call and CallBuffer go to submitInput directly:
// passing a []byte through `any` boxed its slice header, one heap allocation
// on every Call (CallNoop 2 -> 3 allocs/op).
func (s *handleState) submit(ctx context.Context, in any) (uint64, error) {
	switch v := in.(type) {
	case []byte:
		return s.submitInput(ctx, v, nil, 0)
	case *Buffer:
		if v == nil {
			return 0, ErrNilBuffer
		}
		return s.submitInput(ctx, nil, v, 0)
	case nil:
		return s.submitInput(ctx, nil, nil, 0)
	default:
		return 0, errors.New("gusset: input must be []byte or *Buffer")
	}
}

// submitInput submits either inline bytes (buf == nil && spillBufID == 0), a
// caller *Buffer (buf != nil), or an internal auto-spilled Rust buffer ID
// (spillBufID != 0).
func (s *handleState) submitInput(ctx context.Context, raw []byte, buf *Buffer, spillBufID uint64) (uint64, error) {
	obs := s.observer != nil
	// Closed before poisoned: a poisoned handle that was then closed used to
	// answer ErrPoisoned, sending a caller whose policy is "on poison, close
	// and reopen" back to close a handle it had already closed.
	if s.closed.Load() || s.drainExited.Load() {
		err := s.closedErr()
		if obs {
			s.emitSubmitError(0, err)
		}
		return 0, err
	}
	if s.poisoned.Load() {
		if obs {
			s.emitSubmitError(0, errHandlePoisoned)
		}
		return 0, errHandlePoisoned
	}

	var rawInput []byte
	var bufferID uint64

	if spillBufID != 0 {
		bufferID = spillBufID
	} else if buf == nil {
		if len(raw) > MaxInlineBytes {
			if obs {
				s.emitSubmitError(0, ErrInputTooLarge)
			}
			return 0, ErrInputTooLarge
		}
		rawInput = raw
	} else {
		v := buf
		if v.state == nil {
			err := errors.New("gusset: buffer is not initialized")
			if obs {
				s.emitSubmitError(0, err)
			}
			return 0, err
		}
		if v.freed.Load() || v.state.closed.Load() {
			// This handle closed since the check above: that is ErrClosed. A
			// freed buffer, or one from another closed handle, is not: the
			// handle being called is still open.
			if v.state == s && s.closed.Load() {
				if obs {
					s.emitSubmitError(0, errBufferClosed)
				}
				return 0, errBufferClosed
			}
			err := errors.New("gusset: buffer is freed or closed")
			if obs {
				s.emitSubmitError(0, err)
			}
			return 0, err
		}
		if v.state != s {
			err := errors.New("gusset: buffer belongs to a different handle")
			if obs {
				s.emitSubmitError(0, err)
			}
			return 0, err
		}
		bufferID = v.id
		if bufferID == 0 {
			// A Go-heap result buffer (see waitBuffer): no Rust id to pass, so
			// its bytes travel inline. Id 0 used to mean "no input", which
			// silently ran the engine on nothing. Data and liveness are read
			// in a way a concurrent Free cannot tear: freed was checked above,
			// and an id-0 buffer's data is never written after construction
			// (Free leaves it; the memory is Go's). A Free racing this Submit
			// therefore sends the real bytes, never the nil that used to
			// arrive as empty input. No lock: any mutex on this path made
			// *Buffer escape, which boxed every Submit input on the heap
			// (SubmitWait 2 -> 3 allocs/op).
			data := v.data
			if len(data) > MaxInlineBytes {
				if obs {
					s.emitSubmitError(0, errBufferInputTooLarge)
				}
				return 0, errBufferInputTooLarge
			}
			rawInput = data
		}
	}

	// Trace carrier and opcode before the permit: the carrier is caller code,
	// and a Goexit inside it cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		if obs {
			s.emitSubmitError(0, err)
		}
		return 0, err
	}

	// Fail fast when the caller's context is already cancelled or expired,
	// avoiding semaphore channel traffic and select setup on the hot path.
	if err := ctx.Err(); err != nil {
		if obs {
			s.emitSubmitError(0, err)
		}
		return 0, err
	}

	// Acquire semaphore slot and enforce maxUncollected backpressure without
	// holding a pool permit across an unbounded uncollected wait. stopCh closes
	// on handle close, poison, or completion-reader exit.
	//
	// woken is set once this submitter has taken the one uncollectedCh signal.
	// If its context then ends before it is admitted, it passes the signal on:
	// the slot is still free, and no later claim may come to wake the next one.
	var semStart time.Time
	var semWait time.Duration
	if obs {
		semStart = time.Now()
	}
	woken := false
	for {
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			if woken {
				s.passOnUncollected()
			}
			err := ctx.Err()
			if obs {
				s.emitSubmitError(time.Since(semStart), err)
			}
			return 0, err
		case <-s.stopCh:
			var err error = errHandlePoisoned
			if s.closed.Load() || s.drainExited.Load() {
				err = s.closedErr()
			}
			if obs {
				s.emitSubmitError(time.Since(semStart), err)
			}
			return 0, err
		}

		// In Go, select chooses pseudo-randomly when multiple channels are ready.
		// If the context is already cancelled or expired, fail fast and release permit.
		if err := ctx.Err(); err != nil {
			<-s.sem
			if woken {
				s.passOnUncollected()
			}
			if obs {
				s.emitSubmitError(time.Since(semStart), err)
			}
			return 0, err
		}

		// drainExited again: a permit returned by a waiter told "handle closed"
		// wakes a parked submitter after the reader is gone, and admitting it ran
		// a job whose completion nobody would ever read.
		if s.closed.Load() || s.drainExited.Load() {
			<-s.sem
			err := s.closedErr()
			if obs {
				s.emitSubmitError(time.Since(semStart), err)
			}
			return 0, err
		}
		if s.poisoned.Load() {
			<-s.sem
			if obs {
				s.emitSubmitError(time.Since(semStart), errHandlePoisoned)
			}
			return 0, errHandlePoisoned
		}

		if s.maxUncollected <= 0 {
			break
		}

		s.mu.Lock()
		if len(s.completed) < s.maxUncollected {
			if len(s.completed)+1 < s.maxUncollected {
				s.notifyUncollectedLocked()
			}
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		// Release the permit before blocking on uncollected completions so
		// parked submitters cannot starve active workers or other callers.
		<-s.sem

		for {
			if s.closed.Load() || s.drainExited.Load() {
				err := s.closedErr()
				if obs {
					s.emitSubmitError(time.Since(semStart), err)
				}
				return 0, err
			}
			if s.poisoned.Load() {
				if obs {
					s.emitSubmitError(time.Since(semStart), errHandlePoisoned)
				}
				return 0, errHandlePoisoned
			}
			s.mu.Lock()
			below := len(s.completed) < s.maxUncollected
			s.mu.Unlock()
			if below {
				break
			}
			select {
			case <-s.uncollectedCh:
				woken = true
			case <-ctx.Done():
				// woken here means an earlier signal was spent on a slot that
				// another submitter took first, so there may be none to pass on;
				// a spare signal only makes one parked submitter look again.
				if woken {
					s.passOnUncollected()
				}
				err := fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
				if obs {
					s.emitSubmitError(time.Since(semStart), err)
				}
				return 0, err
			case <-s.stopCh:
				var err error = errHandlePoisoned
				if s.closed.Load() || s.drainExited.Load() {
					err = s.closedErr()
				}
				if obs {
					s.emitSubmitError(time.Since(semStart), err)
				}
				return 0, err
			}
		}
	}
	if obs {
		semWait = time.Since(semStart)
	}

	stampTimeout(ctx, &header)
	if !s.enterCgo() {
		<-s.sem
		if obs {
			s.emitSubmitError(semWait, ErrClosed)
		}
		return 0, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		<-s.sem
		if obs {
			s.emitSubmitError(semWait, errHandlePoisoned)
		}
		return 0, errHandlePoisoned
	}
	if buf != nil && bufferID != 0 {
		buf.inFlight.Add(1)
	}
	var submittedAt time.Time
	if obs {
		submittedAt = time.Now()
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	if err != nil {
		if buf != nil && bufferID != 0 {
			buf.inFlight.Add(-1)
		}
		s.cgoMu.RUnlock()
		<-s.sem
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.latchPoisoned()
		}
		if obs {
			s.emitSubmitError(semWait, err)
		}
		return 0, err
	}

	s.mu.Lock()
	s.semTickets[ticket] = struct{}{}
	if obs {
		t := s.callTimings[ticket]
		t.semWait = semWait
		t.submittedAt = submittedAt
		s.callTimings[ticket] = t
	}
	// The reader can deliver this ticket before we get here: the worker ran
	// between gusset_submit returning and this insert. deliver stored the
	// result and left the permit, because the ticket was not in semTickets
	// yet. Give the permit back now so a fire-and-forget Submit does not hold
	// it for the life of the handle, and skip registering an in-flight pin.
	releaseNow := false
	if _, done := s.completed[ticket]; done {
		delete(s.semTickets, ticket)
		releaseNow = true
	} else if buf != nil && bufferID != 0 {
		if s.inFlightIDs == nil {
			s.inFlightIDs = make(map[uint64]uint64)
			s.inFlightIDCounts = make(map[uint64]int32)
		}
		s.inFlightIDs[ticket] = bufferID
		s.inFlightIDCounts[bufferID]++
		s.hasInFlightIDs.Store(true)
	}
	if buf != nil && bufferID != 0 {
		buf.inFlight.Add(-1)
	}
	s.mu.Unlock()
	s.cgoMu.RUnlock()
	if releaseNow {
		<-s.sem
	}

	return ticket, nil
}
