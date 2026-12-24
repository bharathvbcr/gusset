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
		res, takeID, fromWait, err := s.submitAndWait(ctx, in, nil, 0)
		if !fromWait {
			return nil, err
		}
		return s.finishWait(ctx, res, takeID, err)
	}
	return s.callSpill(ctx, in)
}

// callSpill handles synchronous Call inputs above inlineResultBytes (4 KiB) up
// to MaxBufferBytes by allocating a temporary Rust buffer via ffi.BufAlloc,
// copying in on the Go goroutine under a cgoMu stripe read lock (R16),
// submitting by buffer ID, waiting for the result, and freeing the temporary
// buffer without creating a *Buffer wrapper or runtime.AddCleanup registration.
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
	stripe, ok := s.enterCgo()
	if !ok {
		s.releaseBudget(charge)
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.leaveCgo(stripe)
		s.releaseBudget(charge)
		return nil, errHandlePoisoned
	}
	bufID, slice, err := ffi.BufAlloc(s.ptr, n)
	if err != nil {
		s.leaveCgo(stripe)
		s.releaseBudget(charge)
		if errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return nil, err
	}
	copy(slice, in)
	s.leaveCgo(stripe)

	res, takeID, fromWait, err := s.submitAndWait(ctx, nil, nil, bufID)
	if !fromWait {
		_ = s.bufFree(bufID)
		s.releaseBudget(charge)
		return nil, err
	}
	out, err := s.finishWait(ctx, res, takeID, err)
	_ = s.bufFree(bufID)
	s.releaseBudget(charge)
	return out, err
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
	res, takeID, fromWait, err := h.state.submitAndWait(ctx, nil, in, 0)
	if !fromWait {
		runtime.KeepAlive(h)
		return nil, err
	}
	out, err := h.state.finishWaitBuffer(ctx, res, takeID, err)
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

// waitUncollected blocks until uncollected completed results drop below
// maxUncollected, ctx ends, or the handle closes. Only entered on the slow path
// when uncollectedCount >= maxUncollected.
func (s *handleState) waitUncollected(ctx context.Context) error {
	s.mu.Lock()
	for len(s.completed) >= s.maxUncollected && !s.closed.Load() && !s.drainExited.Load() {
		s.uncollectedWaiters.Add(1)
		s.mu.Unlock()
		select {
		case <-s.uncollectedCh:
			s.mu.Lock()
			s.uncollectedWaiters.Add(-1)
		case <-ctx.Done():
			s.uncollectedWaiters.Add(-1)
			return fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
		case <-s.drainDone:
			s.uncollectedWaiters.Add(-1)
			return s.closedErr()
		}
	}
	if s.closed.Load() || s.drainExited.Load() {
		s.mu.Unlock()
		return s.closedErr()
	}
	if len(s.completed)+1 < s.maxUncollected {
		s.notifyUncollectedLocked()
	}
	s.mu.Unlock()
	return nil
}

// submitRaw performs validation, semaphore acquisition, uncollected ceiling
// enforcement, and ffi.Submit for either inline bytes (buf == nil && spillBufID == 0),
// a caller *Buffer (buf != nil), or an internal auto-spilled Rust buffer ID
// (spillBufID != 0). On nil error it returns with a semaphore permit, the cgoMu
// stripe read lock, and (when buf != nil && bufferID != 0) buf.inFlight
// incremented; the caller must call leaveCgo, decrement buf.inFlight, and
// register or release the permit.
func (s *handleState) submitRaw(ctx context.Context, raw []byte, buf *Buffer, spillBufID uint64) (uint64, uint64, int, error) {
	// Closed before poisoned: a poisoned handle that was then closed used to
	// answer ErrPoisoned, sending a caller whose policy is "on poison, close
	// and reopen" back to close a handle it had already closed.
	if s.closed.Load() || s.drainExited.Load() {
		return 0, 0, 0, s.closedErr()
	}
	if s.poisoned.Load() {
		return 0, 0, 0, errHandlePoisoned
	}

	var rawInput []byte
	var bufferID uint64

	if spillBufID != 0 {
		bufferID = spillBufID
	} else if buf == nil {
		if len(raw) > inlineResultBytes {
			return 0, 0, 0, ErrInputTooLarge
		}
		rawInput = raw
	} else {
		v := buf
		if v.state == nil {
			return 0, 0, 0, errors.New("gusset: buffer is not initialized")
		}
		if v.freed.Load() || v.state.closed.Load() {
			// This handle closed since the check above: that is ErrClosed. A
			// freed buffer, or one from another closed handle, is not: the
			// handle being called is still open.
			if v.state == s && s.closed.Load() {
				return 0, 0, 0, errBufferClosed
			}
			return 0, 0, 0, errors.New("gusset: buffer is freed or closed")
		}
		if v.state != s {
			return 0, 0, 0, errors.New("gusset: buffer belongs to a different handle")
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
			if len(data) > inlineResultBytes {
				return 0, 0, 0, errBufferInputTooLarge
			}
			rawInput = data
		}
	}

	// Trace carrier and opcode before the permit: the carrier is caller code,
	// and a Goexit inside it cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		return 0, 0, 0, err
	}

	// Acquire semaphore slot. drainDone closes when the reader stops for good;
	// after that no completion can be delivered, and a submitter parked here
	// on a full pool used to stay parked until Close — forever, with a
	// context that has no deadline.
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, 0, 0, ctx.Err()
	case <-s.drainDone:
		return 0, 0, 0, s.closedErr()
	}

	// In Go, select chooses pseudo-randomly when multiple channels are ready.
	// If the context is already cancelled or expired, fail fast and release permit.
	if err := ctx.Err(); err != nil {
		<-s.sem
		return 0, 0, 0, err
	}

	// drainExited again: a permit returned by a waiter told "handle closed"
	// wakes a parked submitter after the reader is gone, and admitting it ran
	// a job whose completion nobody would ever read.
	if s.closed.Load() || s.drainExited.Load() {
		<-s.sem
		return 0, 0, 0, s.closedErr()
	}
	if s.poisoned.Load() {
		<-s.sem
		return 0, 0, 0, errHandlePoisoned
	}

	if s.maxUncollected > 0 && s.uncollectedCount.Load() >= int64(s.maxUncollected) {
		if err := s.waitUncollected(ctx); err != nil {
			<-s.sem
			return 0, 0, 0, err
		}
	}

	stampTimeout(ctx, &header)
	stripe, ok := s.enterCgo()
	if !ok {
		<-s.sem
		return 0, 0, 0, ErrClosed
	}
	if s.poisoned.Load() {
		s.leaveCgo(stripe)
		<-s.sem
		return 0, 0, 0, errHandlePoisoned
	}
	if buf != nil && bufferID != 0 {
		buf.inFlight.Add(1)
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	if err != nil {
		if buf != nil && bufferID != 0 {
			buf.inFlight.Add(-1)
		}
		s.leaveCgo(stripe)
		<-s.sem
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return 0, 0, 0, err
	}
	return ticket, bufferID, stripe, nil
}

// submitInput submits either inline bytes (buf == nil && spillBufID == 0), a
// caller *Buffer (buf != nil), or an internal auto-spilled Rust buffer ID
// (spillBufID != 0) asynchronously.
func (s *handleState) submitInput(ctx context.Context, raw []byte, buf *Buffer, spillBufID uint64) (uint64, error) {
	ticket, bufferID, stripe, err := s.submitRaw(ctx, raw, buf, spillBufID)
	if err != nil {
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
	s.leaveCgo(stripe)
	if releaseNow {
		<-s.sem
	}

	return ticket, nil
}

// submitAndWait submits and registers as the synchronous waiter under a single
// handleState.mu acquisition, coalescing submitInput's semTickets insert with
// waitInternal's completed check and pending registration.
func (s *handleState) submitAndWait(ctx context.Context, raw []byte, buf *Buffer, spillBufID uint64) (callResult, uint64, bool, error) {
	ticket, bufferID, stripe, err := s.submitRaw(ctx, raw, buf, spillBufID)
	if err != nil {
		return callResult{}, 0, false, err
	}

	s.mu.Lock()
	if res, done := s.completed[ticket]; done {
		// The worker finished and deliver stored the result before we took mu.
		// Our permit was never added to semTickets, so we release it directly.
		delete(s.completed, ticket)
		s.uncollectedCount.Store(int64(len(s.completed)))
		s.notifyUncollectedLocked()
		takeID := s.popTakeIDLocked(ticket)
		if buf != nil && bufferID != 0 {
			buf.inFlight.Add(-1)
		}
		s.mu.Unlock()
		s.leaveCgo(stripe)
		<-s.sem
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, true, res.err
		}
		return res, takeID, true, nil
	}
	if buf != nil && bufferID != 0 {
		if s.inFlightIDs == nil {
			s.inFlightIDs = make(map[uint64]uint64)
			s.inFlightIDCounts = make(map[uint64]int32)
		}
		s.inFlightIDs[ticket] = bufferID
		s.inFlightIDCounts[bufferID]++
		s.hasInFlightIDs.Store(true)
		buf.inFlight.Add(-1)
	}
	if s.closed.Load() || s.drainExited.Load() {
		s.semTickets[ticket] = struct{}{}
		s.mu.Unlock()
		s.leaveCgo(stripe)
		return callResult{}, 0, true, s.closedErr()
	}
	s.semTickets[ticket] = struct{}{}
	ticketCh := s.waitChanLocked()
	s.pending[ticket] = ticketCh
	s.mu.Unlock()
	s.leaveCgo(stripe)

	res, takeID, waitErr := s.awaitTicket(ctx, ticket, ticketCh)
	return res, takeID, true, waitErr
}
