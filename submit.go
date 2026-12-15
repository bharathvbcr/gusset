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
	res, takeID, slotIdx, err := s.callSync(ctx, in, nil)
	if err != nil {
		return nil, shutdownCause(ctx, err)
	}
	return s.materializeWaitResult(res, takeID, slotIdx)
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
	res, takeID, slotIdx, err := h.state.callSync(ctx, nil, in)
	if err != nil {
		runtime.KeepAlive(h)
		return nil, shutdownCause(ctx, err)
	}
	out, err := h.state.materializeWaitBuffer(res, takeID, slotIdx)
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
		return s.submitInput(ctx, v, nil)
	case *Buffer:
		if v == nil {
			return 0, ErrNilBuffer
		}
		return s.submitInput(ctx, nil, v)
	case nil:
		return s.submitInput(ctx, nil, nil)
	default:
		return 0, errors.New("gusset: input must be []byte or *Buffer")
	}
}

func (s *handleState) prepareInput(raw []byte, buf *Buffer) ([]byte, uint64, error) {
	if buf == nil {
		if len(raw) > inlineResultBytes {
			return nil, 0, ErrInputTooLarge
		}
		return raw, 0, nil
	}
	v := buf
	if v.state == nil {
		return nil, 0, errors.New("gusset: buffer is not initialized")
	}
	if v.freed.Load() || v.state.closed.Load() {
		// This handle closed since the check above: that is ErrClosed. A
		// freed buffer, or one from another closed handle, is not: the
		// handle being called is still open.
		if v.state == s && s.closed.Load() {
			return nil, 0, errBufferClosed
		}
		return nil, 0, errors.New("gusset: buffer is freed or closed")
	}
	if v.state != s {
		return nil, 0, errors.New("gusset: buffer belongs to a different handle")
	}
	bufferID := v.id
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
			return nil, 0, errBufferInputTooLarge
		}
		return data, 0, nil
	}
	return nil, bufferID, nil
}

func (s *handleState) waitUncollected(ctx context.Context) error {
	if s.maxUncollected <= 0 || s.uncollectedCount.Load() < int64(s.maxUncollected) {
		return nil
	}
	s.mu.Lock()
	for len(s.completed) >= s.maxUncollected && !s.closed.Load() && !s.drainExited.Load() {
		s.mu.Unlock()
		select {
		case <-s.uncollectedCh:
			s.mu.Lock()
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
		case <-s.drainDone:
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

// callSync executes a synchronous Call or CallBuffer using a pre-allocated
// per-permit callSlot without acquiring handleState.mu on the fast path.
func (s *handleState) callSync(ctx context.Context, raw []byte, buf *Buffer) (callResult, uint64, int, error) {
	if s.closed.Load() || s.drainExited.Load() {
		return callResult{}, 0, -1, s.closedErr()
	}
	if s.poisoned.Load() {
		return callResult{}, 0, -1, errHandlePoisoned
	}

	rawInput, bufferID, err := s.prepareInput(raw, buf)
	if err != nil {
		return callResult{}, 0, -1, err
	}

	// Trace carrier and opcode before the permit: the carrier is caller code,
	// and a Goexit inside it cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode)
	if err != nil {
		return callResult{}, 0, -1, err
	}

	// Acquire a permit and its associated callSlot index.
	var slotIdx int
	select {
	case slotIdx = <-s.slotPool:
	case <-ctx.Done():
		return callResult{}, 0, -1, ctx.Err()
	case <-s.drainDone:
		return callResult{}, 0, -1, s.closedErr()
	}

	if err := ctx.Err(); err != nil {
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, err
	}
	if s.closed.Load() || s.drainExited.Load() {
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, s.closedErr()
	}
	if s.poisoned.Load() {
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, errHandlePoisoned
	}

	if err := s.waitUncollected(ctx); err != nil {
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, err
	}

	stampTimeout(ctx, &header)
	stripe, ok := s.enterCgo(slotIdx)
	if !ok {
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, ErrClosed
	}
	if s.poisoned.Load() {
		s.exitCgo(stripe)
		s.slotPool <- slotIdx
		return callResult{}, 0, -1, errHandlePoisoned
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	s.exitCgo(stripe)
	if err != nil {
		s.slotPool <- slotIdx
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return callResult{}, 0, -1, err
	}

	slot := &s.slots[slotIdx]
	slot.takeID.Store(0)
	slot.state.Store(slotWaiting)
	slot.ticket.Store(ticket)
	s.registerSlotHint(ticket, slotIdx)

	// Re-check drainExited after publishing the slot: drainPipe sets
	// drainExited before scanning s.slots on exit.
	if s.drainExited.Load() {
		if slot.state.CompareAndSwap(slotWaiting, slotIdle) {
			s.unregisterSlotHint(ticket, slotIdx)
			slot.ticket.Store(0)
			s.slotPool <- slotIdx
			return callResult{}, 0, -1, s.closedErr()
		}
		res := <-slot.ch
		takeID := slot.takeID.Load()
		s.finishSlot(ticket, slotIdx)
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, -1, res.err
		}
		return res, takeID, slotIdx, nil
	}

	// Dekker check: if the worker completed and deliver ran before our slot
	// was visible, deliver incremented uncollectedCount before re-checking
	// findSlot and stored the result in s.completed. On the uncontended path
	// uncollectedCount is 0 and this never takes s.mu.
	if s.uncollectedCount.Load() > 0 {
		s.mu.Lock()
		if res, ok := s.completed[ticket]; ok {
			delete(s.completed, ticket)
			s.uncollectedCount.Add(-1)
			takeID := s.takeIDs[ticket]
			if takeID != 0 {
				delete(s.takeIDs, ticket)
			}
			s.notifyUncollectedLocked()
			s.mu.Unlock()
			if !slot.state.CompareAndSwap(slotWaiting, slotIdle) {
				// drainPipe exited concurrently and sent errDrainClosed.
				<-slot.ch
			}
			s.finishSlot(ticket, slotIdx)
			if res.err != nil {
				s.discardTake(takeID)
				return callResult{}, 0, -1, res.err
			}
			return res, takeID, slotIdx, nil
		}
		s.mu.Unlock()
	}

	res, received := s.pollResult(ctx, slot.ch)
	if !received {
		counted := s.inFlightPermits() <= 1
		if counted {
			s.parkedWaiters.Add(1)
		}
		select {
		case res = <-slot.ch:
			received = true
		case <-ctx.Done():
		}
		if counted {
			s.parkedWaiters.Add(-1)
		}
	}
	if received {
		takeID := slot.takeID.Load()
		s.finishSlot(ticket, slotIdx)
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, -1, res.err
		}
		return res, takeID, slotIdx, nil
	}

	// ctx ended first. Ask Rust to stop and abandon the slot so deliver
	// reclaims the permit when the worker actually stops (I4).
	if stripe, ok := s.enterCgo(slotIdx); ok {
		_ = ffi.Cancel(s.ptr, ticket)
		s.exitCgo(stripe)
	}
	if slot.state.CompareAndSwap(slotWaiting, slotAbandoned) {
		return callResult{}, 0, -1, ctx.Err()
	}

	// Raced with deliverToSlot or drainPipe exit: drain the channel and reclaim.
	res = <-slot.ch
	takeID := slot.takeID.Load()
	s.finishSlot(ticket, slotIdx)
	s.discardTake(takeID)
	if res.err != nil && errors.Is(res.err, ErrPanic) {
		return callResult{}, 0, -1, res.err
	}
	return callResult{}, 0, -1, ctx.Err()
}

// submitInput submits either inline bytes (buf == nil) or a Buffer asynchronously.
func (s *handleState) submitInput(ctx context.Context, raw []byte, buf *Buffer) (uint64, error) {
	// Closed before poisoned: a poisoned handle that was then closed used to
	// answer ErrPoisoned, sending a caller whose policy is "on poison, close
	// and reopen" back to close a handle it had already closed.
	if s.closed.Load() || s.drainExited.Load() {
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		return 0, errHandlePoisoned
	}

	rawInput, bufferID, err := s.prepareInput(raw, buf)
	if err != nil {
		return 0, err
	}

	// Trace carrier and opcode before the permit: the carrier is caller code,
	// and a Goexit inside it cannot be recovered (see callHeaderIDs).
	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode)
	if err != nil {
		return 0, err
	}

	// Acquire semaphore slot. drainDone closes when the reader stops for good;
	// after that no completion can be delivered, and a submitter parked here
	// on a full pool used to stay parked until Close — forever, with a
	// context that has no deadline.
	var slotIdx int
	select {
	case slotIdx = <-s.slotPool:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-s.drainDone:
		return 0, s.closedErr()
	}

	// In Go, select chooses pseudo-randomly when multiple channels are ready.
	// If the context is already cancelled or expired, fail fast and release permit.
	if err := ctx.Err(); err != nil {
		s.slotPool <- slotIdx
		return 0, err
	}

	// drainExited again: a permit returned by a waiter told "handle closed"
	// wakes a parked submitter after the reader is gone, and admitting it ran
	// a job whose completion nobody would ever read.
	if s.closed.Load() || s.drainExited.Load() {
		s.slotPool <- slotIdx
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		s.slotPool <- slotIdx
		return 0, errHandlePoisoned
	}

	if err := s.waitUncollected(ctx); err != nil {
		s.slotPool <- slotIdx
		return 0, err
	}

	stampTimeout(ctx, &header)
	stripe, ok := s.enterCgo(slotIdx)
	if !ok {
		s.slotPool <- slotIdx
		return 0, ErrClosed
	}
	if s.poisoned.Load() {
		s.exitCgo(stripe)
		s.slotPool <- slotIdx
		return 0, errHandlePoisoned
	}
	ticket, err := ffi.Submit(s.ptr, header, rawInput, bufferID)
	if err != nil {
		s.exitCgo(stripe)
		s.slotPool <- slotIdx
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return 0, err
	}

	s.mu.Lock()
	s.semTickets[ticket] = slotIdx
	// The reader can deliver this ticket before we get here: the worker ran
	// between gusset_submit returning and this insert. deliver stored the
	// result and left the permit, because the ticket was not in semTickets
	// yet. Give the permit back now so a fire-and-forget Submit does not hold
	// it for the life of the handle.
	releaseNow := false
	if _, done := s.completed[ticket]; done {
		delete(s.semTickets, ticket)
		releaseNow = true
	}
	s.mu.Unlock()
	s.exitCgo(stripe)
	if releaseNow {
		s.slotPool <- slotIdx
	}

	return ticket, nil
}
