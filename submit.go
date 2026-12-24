package gusset

import (
	"context"
	"errors"
	"fmt"
	"runtime"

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
	if len(in) <= inlineResultBytes {
		ticket, err := s.submitInput(ctx, in, nil, 0)
		if err != nil {
			return nil, err
		}
		return s.wait(ctx, ticket)
	}
	return s.callSpill(ctx, in)
}

// callSpill handles synchronous Call inputs above inlineResultBytes (4 KiB) up
// to MaxBufferBytes by allocating a temporary Rust buffer via ffi.BufAlloc,
// copying in on the Go goroutine under cgoMu.RLock (R16), submitting by buffer
// ID, waiting for the result, and freeing the temporary buffer without creating
// a *Buffer wrapper or runtime.AddCleanup registration.
func (s *handleState) callSpill(ctx context.Context, in []byte) ([]byte, error) {
	n := len(in)
	if n > MaxBufferBytes {
		return nil, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", MaxBufferBytes)}
	}
	if s.closed.Load() || s.drainExited.Load() {
		return nil, s.closedErr()
	}
	if s.poisoned.Load() {
		return nil, errHandlePoisoned
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudget(int64(n)) {
			return nil, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		return nil, errHandlePoisoned
	}
	bufID, slice, err := ffi.BufAlloc(s.ptr, n)
	if err != nil {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		if errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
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

// CallBuffer is Call for a sealed input buffer, returning a sealed output
// buffer: the whole zero-copy round trip in one call. The output is Rust-owned
// when it is over 4 KiB or is the engine's own buffer, and 64-byte aligned Go
// memory otherwise, as for WaitBuffer.
//
// Call cannot express this. Its input is a []byte, and a []byte over 4 KiB is
// refused precisely because copying it would run on the cgo thread — so the
// payload sizes zero-copy exists for are exactly the ones Call rejects.
//
// Callers must seal a [*StagingBuffer] via [StagingBuffer.Seal] before passing
// it to CallBuffer. The caller owns both buffers: call [SealedBuffer.Free]
// (or [SealedBuffer.Unseal] to reuse the input once the job completes) when
// done; AddCleanup is a backstop on each, not a plan.
func (h *Handle) CallBuffer(ctx context.Context, in *SealedBuffer) (*SealedBuffer, error) {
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

// Submit submits a job asynchronously (accepts either []byte or *SealedBuffer)
// and returns a ticket. A [*StagingBuffer] must be sealed via
// [StagingBuffer.Seal] before submission.
//
// Collect every ticket with Wait or WaitBuffer, or give it up with Discard. A
// finished job returns its pool permit before anyone Waits (DECISIONS
// 2026-09-30), so results accumulate on the handle until Wait, Discard or
// Close, up to a ceiling: [DefaultMaxUncollected] completed results, or
// whatever [WithMaxUncollected] set (0 removes the ceiling). At the ceiling
// Submit blocks, holding a pool permit, until a Wait, WaitBuffer or Discard
// frees a slot, so a single goroutine that Submits past the ceiling without
// collecting parks itself for good. The ceiling is soft by up to poolSize-1:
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
	case *SealedBuffer:
		if v == nil {
			return 0, ErrNilBuffer
		}
		return s.submitInput(ctx, nil, v, 0)
	case nil:
		return s.submitInput(ctx, nil, nil, 0)
	default:
		return 0, errors.New("gusset: input must be []byte or *SealedBuffer")
	}
}

// submitInput submits either inline bytes (buf == nil && spillBufID == 0), a
// caller *SealedBuffer (buf != nil), or an internal auto-spilled Rust buffer ID
// (spillBufID != 0).
func (s *handleState) submitInput(ctx context.Context, raw []byte, buf *SealedBuffer, spillBufID uint64) (uint64, error) {
	// Closed before poisoned: a poisoned handle that was then closed used to
	// answer ErrPoisoned, sending a caller whose policy is "on poison, close
	// and reopen" back to close a handle it had already closed.
	if s.closed.Load() || s.drainExited.Load() {
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		return 0, errHandlePoisoned
	}

	var rawInput []byte
	var bufferID uint64
	inFlightID := uint64(0)
	releaseInFlight := func() {
		if inFlightID != 0 {
			id := inFlightID
			inFlightID = 0
			s.mu.Lock()
			freeID, freeCharge := s.releaseInFlightLocked(id)
			s.mu.Unlock()
			s.finishDeferredFree(freeID, freeCharge)
		}
	}

	if spillBufID != 0 {
		bufferID = spillBufID
	} else if buf == nil {
		if len(raw) > inlineResultBytes {
			return 0, ErrInputTooLarge
		}
		rawInput = raw
	} else {
		if buf.state == nil {
			return 0, errors.New("gusset: buffer is not initialized")
		}
		if buf.state != s {
			if buf.unsealed.Load() {
				return 0, ErrBufferUnsealed
			}
			if buf.freed.Load() || buf.state.closed.Load() {
				return 0, ErrBufferFreed
			}
			return 0, errors.New("gusset: buffer belongs to a different handle")
		}
		s.mu.Lock()
		if buf.unsealed.Load() {
			s.mu.Unlock()
			return 0, ErrBufferUnsealed
		}
		if buf.freed.Load() || s.closed.Load() {
			s.mu.Unlock()
			// This handle closed since the check above: that is ErrClosed. A
			// freed buffer is not: the handle being called is still open.
			if s.closed.Load() {
				return 0, errBufferClosed
			}
			return 0, ErrBufferFreed
		}
		bufferID = buf.id
		if bufferID == 0 {
			data := buf.data
			if len(data) > inlineResultBytes {
				s.mu.Unlock()
				return 0, errBufferInputTooLarge
			}
			rawInput = data
		} else {
			s.bufInFlight[bufferID]++
			inFlightID = bufferID
		}
		s.mu.Unlock()
	}

	// Trace carrier and opcode before the permit: the carrier is caller code,
	// and a Goexit inside it cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		releaseInFlight()
		return 0, err
	}

	// Acquire semaphore slot. drainDone closes when the reader stops for good;
	// after that no completion can be delivered, and a submitter parked here
	// on a full pool used to stay parked until Close — forever, with a
	// context that has no deadline.
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		releaseInFlight()
		return 0, ctx.Err()
	case <-s.drainDone:
		releaseInFlight()
		return 0, s.closedErr()
	}

	// In Go, select chooses pseudo-randomly when multiple channels are ready.
	// If the context is already cancelled or expired, fail fast and release permit.
	if err := ctx.Err(); err != nil {
		<-s.sem
		releaseInFlight()
		return 0, err
	}

	// drainExited again: a permit returned by a waiter told "handle closed"
	// wakes a parked submitter after the reader is gone, and admitting it ran
	// a job whose completion nobody would ever read.
	if s.closed.Load() || s.drainExited.Load() {
		<-s.sem
		releaseInFlight()
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		<-s.sem
		releaseInFlight()
		return 0, errHandlePoisoned
	}

	if s.maxUncollected > 0 {
		s.mu.Lock()
		for len(s.completed) >= s.maxUncollected && !s.closed.Load() && !s.drainExited.Load() {
			s.mu.Unlock()
			select {
			case <-s.uncollectedCh:
				s.mu.Lock()
			case <-ctx.Done():
				<-s.sem
				releaseInFlight()
				return 0, fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
			case <-s.drainDone:
				<-s.sem
				releaseInFlight()
				return 0, s.closedErr()
			}
		}
		if s.closed.Load() || s.drainExited.Load() {
			s.mu.Unlock()
			<-s.sem
			releaseInFlight()
			return 0, s.closedErr()
		}
		if len(s.completed)+1 < s.maxUncollected {
			s.notifyUncollectedLocked()
		}
		s.mu.Unlock()
	}

	stampTimeout(ctx, &header)
	if !s.enterCgo() {
		<-s.sem
		releaseInFlight()
		return 0, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		<-s.sem
		releaseInFlight()
		return 0, errHandlePoisoned
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	if err != nil {
		s.cgoMu.RUnlock()
		<-s.sem
		releaseInFlight()
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return 0, err
	}

	s.mu.Lock()
	s.semTickets[ticket] = struct{}{}
	// The reader can deliver this ticket before we get here: the worker ran
	// between gusset_submit returning and this insert. deliver stored the
	// result and left the permit, because the ticket was not in semTickets
	// yet. Give the permit back now so a fire-and-forget Submit does not hold
	// it for the life of the handle, and skip registering an in-flight pin.
	releaseNow := false
	var freeID uint64
	var freeCharge int64
	if _, done := s.completed[ticket]; done {
		delete(s.semTickets, ticket)
		releaseNow = true
		if inFlightID != 0 {
			freeID, freeCharge = s.releaseInFlightLocked(inFlightID)
			inFlightID = 0
		}
	} else if inFlightID != 0 {
		s.inputBufs[ticket] = inFlightID
		inFlightID = 0
	}
	s.mu.Unlock()
	s.cgoMu.RUnlock()
	s.finishDeferredFree(freeID, freeCharge)
	if releaseNow {
		<-s.sem
	}

	return ticket, nil
}
