package gusset

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Wait waits for completion of an asynchronously submitted job ticket.
//
// A Wait ends a ticket exactly once. If ctx ends first, Wait asks the engine to
// stop the job and returns ctx.Err(), and the ticket is spent: a second Wait on
// it returns [ErrUnknownTicket], not the result. The job's pool permit stays
// with the running work until the engine actually stops it (an engine that
// never checks its context runs on), so the pool does not admit more work than
// its size meanwhile. A second goroutine waiting on a ticket that already has a
// waiter gets [ErrTicketBusy]. A waiter released because Close ended its ticket
// gets an error that matches [ErrClosed].
func (h *Handle) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	res, err := h.state.wait(ctx, ticket)
	runtime.KeepAlive(h)
	return res, err
}

// WaitBuffer waits for completion of an asynchronously submitted job ticket,
// returning a *Buffer that holds the result.
//
// A result of 4 KiB or less that the engine returned as bytes is carried in
// 64-byte aligned Go memory (ID is 0): it owns nothing in Rust, so it is not
// counted in Stats, and passing it to Submit or CallBuffer sends its bytes
// inline. A result over 4 KiB, or one the engine returned in a Rust buffer
// of its own (JobOutput::Buffer or JobOutput::Allocated, whatever its size),
// is a zero-copy *Buffer backed by Rust-owned memory (ID is non-zero).
// Bytes, Free and the closed-handle behaviour are the same for both.
//
// The caller is responsible for calling buf.Free() when done. For a
// Rust-backed result runtime.AddCleanup acts as a safety net if the buffer is
// garbage collected; a Go-memory result is reclaimed by the garbage collector.
func (h *Handle) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	buf, err := h.state.waitBuffer(ctx, ticket)
	if buf != nil {
		buf.owner = h
	}
	runtime.KeepAlive(h)
	return buf, err
}

func (s *handleState) wait(ctx context.Context, ticket uint64) ([]byte, error) {
	return s.waitSlot(ctx, ticket, -1, false)
}

func (s *handleState) waitSlot(ctx context.Context, ticket uint64, hintSlot int, alreadyWaiting bool) ([]byte, error) {
	res, takeID, err := s.waitInternal(ctx, ticket, hintSlot, alreadyWaiting)
	if err != nil {
		return nil, shutdownCause(ctx, err)
	}
	if takeID != 0 {
		// Close takes cgoMu exclusively before HandleClose frees Rust memory.
		// Copying without that lock raced Close: the view was still readable and
		// the destination was filled from freed pages (GOGC=1
		// TestStress_ConcurrentCallAndCloseRace).
		if !s.enterCgo() {
			return nil, ErrClosed
		}
		if hook := testHookBeforeTakeView.Load(); hook != nil {
			(*hook)(s)
		}
		out := make([]byte, len(res.data))
		copy(out, res.data)
		s.cgoMu.RUnlock()
		_ = s.bufFree(takeID)
		return out, nil
	}
	return res.data, nil
}

// testHookBeforeResultFill runs, when set by a test, just before WaitBuffer
// builds the Go-heap Buffer for an inline result: it copies the result, or
// adopts it when it is already 64-byte aligned (adoptHeapBuffer).
//
// It is an atomic.Pointer because it is process-global and a Wait on any other
// handle, including a goroutine a previous test left running, reads it while a
// test stores it. Tests install it with Store(&fn) and clear it with Store(nil);
// a hook must ignore any handleState that is not the one under test.
var testHookBeforeResultFill atomic.Pointer[func(*handleState)]

// testHookBeforeTakeView runs, when set by a test, with cgoMu held for reading,
// just before Wait copies a take buffer out of Rust memory or WaitBuffer wraps
// it. Those are the two places the library still reads a Rust result that
// reached the waiter (a result over 4 KiB, which the worker promoted onto a
// buffer, or an engine's own buffer of any size). Close frees that buffer under cgoMu held exclusively (I1), so a
// Close started here must not be able to finish until the hook returns.
//
// An atomic.Pointer for the same reason as testHookBeforeResultFill.
var testHookBeforeTakeView atomic.Pointer[func(*handleState)]

func (s *handleState) waitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	return s.waitBufferSlot(ctx, ticket, -1, false)
}

func (s *handleState) waitBufferSlot(ctx context.Context, ticket uint64, hintSlot int, alreadyWaiting bool) (*Buffer, error) {
	res, takeID, err := s.waitInternal(ctx, ticket, hintSlot, alreadyWaiting)
	if err != nil {
		return nil, shutdownCause(ctx, err)
	}

	if takeID != 0 {
		// Wrap under cgoMu so Close cannot HandleClose the take buffer between
		// waitInternal returning the view and newBufferFromRaw installing it.
		if !s.enterCgo() {
			s.discardTake(takeID)
			return nil, ErrClosed
		}
		if hook := testHookBeforeTakeView.Load(); hook != nil {
			(*hook)(s)
		}
		buf := newBufferFromRaw(s, takeID, res.data)
		s.cgoMu.RUnlock()
		return buf, nil
	}

	// An inline result is already Go memory: drainPipe copied it out of Rust
	// and freed the Rust side before handing it over. There is nothing for
	// Close to free under it, so no cgoMu is taken and no Rust buffer is
	// allocated. The result carries on the Go heap, 64-byte aligned like a
	// Rust buffer, with id 0 (Submit sends its bytes inline). This is also the
	// only way a finished result can survive a poisoned handle (I2), so the
	// poisoned case no longer needs a path of its own.
	//
	// claimLocked hands out a stored result before it looks at closed, so a
	// Close that has begun is refused here, the same answer the take path gives.
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if len(res.data) == 0 {
		// A job returning an empty output (0 bytes) produces a valid empty Buffer
		return newBufferFromRaw(s, 0, nil), nil
	}
	if hook := testHookBeforeResultFill.Load(); hook != nil {
		(*hook)(s)
	}
	// Adopt the result's own backing array when it is 64-byte aligned, rather
	// than copy it a second time. That is safe only because nothing else holds
	// res.data once waitBuffer has it (takeID == 0 here, so it is Go memory):
	//
	//   - Both producers of an id-0 result make it fresh for this one completion
	//     and keep no reference: drainPipe's inline branch (make + copy of the
	//     record's bytes, which alias the reader's buffer and are reused) and
	//     its default branch (make + copy of take()'s Rust view, whose buffer
	//     it frees). A result still in Rust memory always has takeID != 0: the
	//     owned flag is only set on an id of at least 1 (buffer ids start at 1,
	//     pool/mod.rs ID_CEILING), and a Rust view with no flag over 4 KiB takes
	//     the same take path. So a Rust-owned slice, which is 64-byte aligned by
	//     design, cannot reach this line to be mistaken for Go memory.
	//   - The callResult is moved, not shared: deliver sends it down one
	//     waiter's channel (a receive clears the slot, so a recycled channel
	//     keeps no reference) or stores it in completed, from which claimLocked
	//     deletes it as it returns it. takeUnclaimedLocked drops the map's
	//     entries. A ticket has one claimant (pending refuses a second waiter,
	//     the entry leaves completed or the ticket is abandoned), and Discard
	//     claims through the same function, so a result goes to Wait, WaitBuffer
	//     or Discard, never two of them.
	//   - Wait already returns res.data to its caller with no copy, so this
	//     hands WaitBuffer's caller the same ownership Wait's caller has.
	return adoptHeapBuffer(s, res.data), nil
}

// claimCompletedLocked checks the cold-path completed map for ticket, removing
// and returning it if present. Caller holds s.mu.
func (s *handleState) claimCompletedLocked(ticket uint64) (res callResult, takeID uint64, done bool) {
	if res, ok := s.completed[ticket]; ok {
		delete(s.completed, ticket)
		s.uncollected.Add(-1)
		s.notifyUncollectedLocked()
		return res, s.popTakeIDLocked(ticket), true
	}
	return callResult{}, 0, false
}

// Discard gives up a submitted ticket's result without waiting for it.
//
// A result nobody Waits for is otherwise kept until Close (see Submit). For a
// result already stored, Discard frees it now, Rust take buffer included. For
// a job still running, the result is freed when it lands and the pool permit
// comes back when the work stops, exactly as for a ticket abandoned at its
// deadline (I4). Discard does not cancel the job: the work runs to completion,
// and only its result is dropped. To stop it as well, Wait with a context that
// is already cancelled.
//
// A discarded ticket is spent: Wait and Discard on it return ErrUnknownTicket.
// A ticket another goroutine is Waiting on returns ErrTicketBusy and stays
// that waiter's. Once Close has begun it returns ErrClosed.
func (h *Handle) Discard(ticket uint64) error {
	if h == nil || h.state == nil {
		return ErrNilHandle
	}
	err := h.state.discard(ticket)
	runtime.KeepAlive(h)
	return err
}

func (s *handleState) discard(ticket uint64) error {
	// Closed first, unlike Wait. drainPipe keeps storing completions while
	// Close joins the workers, so a claim here could answer ErrClosed for a
	// ticket and then nil for the same ticket once its completion landed.
	// Close frees every result itself; there is nothing for Discard to do.
	if s.closed.Load() {
		return s.closedErr()
	}

	// Lock-free fast path: transition slotSubmitted -> slotAbandoned.
	if idx, gen, st, ok := s.findSlot(ticket); ok {
		switch st {
		case slotWaiting, slotDelivered:
			return ErrTicketBusy
		case slotAbandoned:
			return ErrUnknownTicket
		case slotSubmitted:
			if !s.drainExited.Load() {
				if s.slots[idx].stateGen.CompareAndSwap(
					makeStateGen(gen, slotSubmitted),
					makeStateGen(gen, slotAbandoned),
				) {
					return nil
				}
			}
		}
	}

	// Cold path: check completed map or resolve a concurrent slot transition.
	s.mu.Lock()
	if _, takeID, done := s.claimCompletedLocked(ticket); done {
		s.mu.Unlock()
		s.discardTake(takeID)
		return nil
	}
	if s.closed.Load() || s.drainExited.Load() {
		s.mu.Unlock()
		return s.closedErr()
	}
	if idx, gen, st, ok := s.findSlot(ticket); ok {
		switch st {
		case slotWaiting, slotDelivered:
			s.mu.Unlock()
			return ErrTicketBusy
		case slotAbandoned:
			s.mu.Unlock()
			return ErrUnknownTicket
		case slotSubmitted:
			if s.slots[idx].stateGen.CompareAndSwap(
				makeStateGen(gen, slotSubmitted),
				makeStateGen(gen, slotAbandoned),
			) {
				s.mu.Unlock()
				return nil
			}
			// Slot transitioned concurrently (e.g. deliver moved to completed
			// or a waiter claimed it). Re-check completed once.
			if _, takeID, done := s.claimCompletedLocked(ticket); done {
				s.mu.Unlock()
				s.discardTake(takeID)
				return nil
			}
			if _, _, st2, ok2 := s.findSlot(ticket); ok2 && (st2 == slotWaiting || st2 == slotDelivered) {
				s.mu.Unlock()
				return ErrTicketBusy
			}
		}
	}
	s.mu.Unlock()
	return ErrUnknownTicket
}

func (s *handleState) waitInternal(ctx context.Context, ticket uint64, hintSlot int, alreadyWaiting bool) (callResult, uint64, error) {
	var slotIdx int
	var gen uint64
	claimed := false

	if alreadyWaiting && hintSlot >= 0 {
		// Synchronous Call/CallBuffer published this slot directly in slotWaiting.
		slotIdx = hintSlot
		gen = genOf(s.slots[hintSlot].stateGen.Load())
		claimed = true
	} else {
		// Lock-free fast path: locate the ticket's callSlot and claim slotWaiting.
		idx, g, st, ok := s.lookupSlot(ticket, hintSlot)
		if ok {
			switch st {
			case slotSubmitted:
				if !s.closed.Load() && !s.drainExited.Load() {
					if s.slots[idx].stateGen.CompareAndSwap(
						makeStateGen(g, slotSubmitted),
						makeStateGen(g, slotWaiting),
					) {
						slotIdx, gen, claimed = idx, g, true
					}
				}
			case slotWaiting, slotDelivered:
				return callResult{}, 0, ErrTicketBusy
			case slotAbandoned:
				return callResult{}, 0, ErrUnknownTicket
			}
		}
	}

	if !claimed {
		// Cold path: result may already be in completed, handle may be closed,
		// or a concurrent transition raced our fast-path CAS.
		s.mu.Lock()
		if res, takeID, done := s.claimCompletedLocked(ticket); done {
			s.mu.Unlock()
			if res.err != nil {
				s.discardTake(takeID)
				return callResult{}, 0, res.err
			}
			return res, takeID, nil
		}
		if s.closed.Load() || s.drainExited.Load() {
			s.mu.Unlock()
			return callResult{}, 0, s.closedErr()
		}
		if idx2, g2, st2, ok2 := s.findSlot(ticket); ok2 {
			switch st2 {
			case slotWaiting, slotDelivered:
				s.mu.Unlock()
				return callResult{}, 0, ErrTicketBusy
			case slotAbandoned:
				s.mu.Unlock()
				return callResult{}, 0, ErrUnknownTicket
			case slotSubmitted:
				if s.slots[idx2].stateGen.CompareAndSwap(
					makeStateGen(g2, slotSubmitted),
					makeStateGen(g2, slotWaiting),
				) {
					slotIdx, gen, claimed = idx2, g2, true
				}
			}
		}
		if !claimed {
			// Re-check completed in case deliver moved it right as CAS failed.
			if res, takeID, done := s.claimCompletedLocked(ticket); done {
				s.mu.Unlock()
				if res.err != nil {
					s.discardTake(takeID)
					return callResult{}, 0, res.err
				}
				return res, takeID, nil
			}
			if _, _, st3, ok3 := s.findSlot(ticket); ok3 && (st3 == slotWaiting || st3 == slotDelivered) {
				s.mu.Unlock()
				return callResult{}, 0, ErrTicketBusy
			}
			s.mu.Unlock()
			return callResult{}, 0, ErrUnknownTicket
		}
		s.mu.Unlock()
	}

	slot := &s.slots[slotIdx]

	// Dekker check pairing with drainPipe exit: drainPipe sets drainExited
	// before scanning slots for slotWaiting. If drainExited is already set,
	// either abandon before parking or collect the error drainPipe sent.
	if s.drainExited.Load() {
		if slot.stateGen.CompareAndSwap(
			makeStateGen(gen, slotWaiting),
			makeStateGen(gen, slotAbandoned),
		) {
			return callResult{}, 0, s.closedErr()
		}
		res := <-slot.ch
		takeID := slot.takeID
		slot.takeID = 0
		s.freeSlot(slotIdx, gen)
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, res.err
		}
		return res, takeID, nil
	}

	res, received := s.pollResult(ctx, slot.ch)
	if !received {
		// Counted before the receive, read by deliver after its send, only
		// while quiet polling is active (so drainPipe knows to yield once).
		counted := s.canQuietSpin()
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
		takeID := slot.takeID
		slot.takeID = 0
		s.freeSlot(slotIdx, gen)
		if res.err != nil {
			s.discardTake(takeID)
			return callResult{}, 0, res.err
		}
		return res, takeID, nil
	}

	// ctx ended first. Ask Rust to stop cooperatively (I3).
	if s.enterCgo() {
		_ = ffi.Cancel(s.ptr, ticket)
		s.cgoMu.RUnlock()
	}

	// Detach rather than wait for completion: transition slotWaiting ->
	// slotAbandoned atomically without handleState.mu. The slot (and permit)
	// stays with the running worker until deliver reclaims it (I4).
	if slot.stateGen.CompareAndSwap(
		makeStateGen(gen, slotWaiting),
		makeStateGen(gen, slotAbandoned),
	) {
		return callResult{}, 0, ctx.Err()
	}

	// CAS failed: deliver (or drainPipe exit) already won slotWaiting ->
	// slotDelivered and sent (or is sending) into slot.ch. Collect and free.
	res = <-slot.ch
	takeID := slot.takeID
	slot.takeID = 0
	s.freeSlot(slotIdx, gen)
	s.discardTake(takeID)
	if res.err != nil && errors.Is(res.err, ErrPanic) {
		return callResult{}, 0, res.err
	}
	return callResult{}, 0, ctx.Err()
}

// waiterSpin is how long a waiter polls for its result before parking.
const waiterSpin = ticketReaderSpin

// pollResult polls a call's result channel for up to waiterSpin when enough
// Ps are available (inFlight <= GOMAXPROCS - 2, leaving one P for drainPipe
// and at least one spare P for Rust workers and other goroutines).
func (s *handleState) pollResult(ctx context.Context, ch chan callResult) (res callResult, ok bool) {
	if !s.canPollResult() {
		return callResult{}, false
	}
	done := ctx.Done()
	start := time.Now()
	for i := 0; ; i++ {
		select {
		case res = <-ch:
			return res, true
		default:
		}
		if i&7 == 7 {
			select {
			case <-done:
				return callResult{}, false
			default:
			}
			if time.Since(start) >= waiterSpin {
				return callResult{}, false
			}
		}
	}
}
