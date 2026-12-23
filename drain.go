package gusset

import (
	"errors"
	"log/slog"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// drainPipe reads completion records from the pipe and routes each result.
func drainPipe(s *handleState) {
	defer close(s.drainDone)
	tr := newTicketReader(s.pipe)
	if s.ring.Owner != nil {
		tr.attachRing(s.ring)
		// Runs before drainDone closes: close waits on drainDone, so by the
		// time it returns nothing reads the ring any more.
		defer ffi.RingRelease(s.ring.Owner)
	}
	// Proc-aware adaptive spin gating: keep polling the completion ring
	// whenever work is in flight, and spin without yielding when enough Ps
	// remain beside the in-flight waiters and this reader (inFlight <= procs - 2).
	tr.inFlight = func() bool { return s.inFlightCount() > 0 }
	tr.yieldEachPoll = func() bool { return !s.canQuietSpin() }
	// handOff delivers a completion and, when that readied a goroutine the
	// reader's polls will not yield to, yields to it now.
	handOff := func(ticket uint64, res callResult, takeID uint64) {
		if s.deliver(ticket, res, takeID) && !tr.yieldsEachPoll() {
			runtime.Gosched()
		}
	}
	var procsAt time.Time

	for {
		ticket, inlineData, inline, err := tr.next()
		if err == nil && tr.lastTicket.Sub(procsAt) >= gomaxprocsRefresh {
			procsAt = tr.lastTicket
			s.cachedProcs.Store(int32(runtime.GOMAXPROCS(0)))
		}
		if err != nil {
			// Close sets closed before it stops the reader, so an error with
			// the handle still open is the reader failing, not being stopped.
			waiterErr := errDrainClosed
			var exit *drainExitError
			if !s.closed.Load() {
				exit = &drainExitError{prefix: ErrClosed.Error(), cause: err}
				s.drainErr.Store(exit)
				waiterErr = &drainExitError{prefix: errDrainClosed.Error(), cause: err}
			}
			s.mu.Lock()
			// Store drainExited BEFORE scanning slots (Dekker pair with
			// waitInternal's CAS(slotSubmitted -> slotWaiting) + drainExited.Load).
			s.drainExited.Store(true)
			for i := range s.slots {
				slot := &s.slots[i]
				for {
					sg := slot.stateGen.Load()
					if stateOf(sg) != slotWaiting {
						break
					}
					if slot.stateGen.CompareAndSwap(sg, makeStateGen(genOf(sg), slotDelivered)) {
						slot.takeID = 0
						slot.ch <- callResult{err: waiterErr}
						break
					}
				}
			}
			var toFree []uint64
			if !s.closed.Load() {
				toFree = s.takeUnclaimedLocked()
			}
			s.mu.Unlock()

			if exit != nil {
				slog.Warn("gusset: completion reader stopped while the handle was open; "+
					"its waiters and every later call fail with ErrClosed", "err", exit.cause)
			}
			for _, id := range toFree {
				_ = s.bufFree(id)
			}
			return
		}

		// A small success arrived whole in its record: no gusset_take, no
		// registry buffer, no gusset_buf_free, and no cgoMu. The bytes alias
		// the reader's buffer, so they are copied out before the next read.
		if inline {
			var out []byte
			if len(inlineData) > 0 {
				out = make([]byte, len(inlineData))
				copy(out, inlineData)
			}
			handOff(ticket, callResult{data: out}, 0)
			continue
		}

		// Synchronize with handle close to eliminate UAF on s.ptr, without
		// ever blocking. This goroutine used to wait on cgoMu.RLock behind
		// Close's exclusive lock, so for the whole worker join nobody read the
		// pipe. On a small pipe (macOS falls back to 512 bytes, 64 tickets,
		// under memory pressure) workers then sat in the 10 s write backoff and
		// Close took that long. During a close every result is discarded
		// anyway, so keep reading and hand each waiter "closed".
		if !s.enterCgo() {
			handOff(ticket, callResult{err: errDrainClosed}, 0)
			continue
		}

		// Retrieve result from Rust
		bufID, outBytes, takeErr := ffi.Take(s.ptr, ticket)
		var res callResult
		var takeID uint64
		switch {
		case takeErr != nil:
			if errors.Is(takeErr, ErrPanic) {
				s.poisoned.Store(true)
			}
			res = callResult{err: takeErr}
		case (bufID&ffi.TakeOwnedFlag) != 0 || (bufID > 0 && len(outBytes) > inlineResultBytes):
			// Keep take()'s Rust buffer until a waiter consumes it. WaitBuffer
			// wraps with no Go copy; Wait copies out and frees. Wrapping here
			// forced every Wait of a large result to allocate a *Buffer it
			// immediately destroyed. The id lives in takeIDs, not callResult,
			// so a one-byte Call does not pay a larger completion object.
			res = callResult{data: outBytes}
			takeID = bufID &^ ffi.TakeOwnedFlag
		default:
			var out []byte
			if len(outBytes) > 0 {
				out = make([]byte, len(outBytes))
				copy(out, outBytes)
			}
			if bufID > 0 {
				_ = ffi.BufFree(s.ptr, bufID)
			}
			res = callResult{data: out}
		}
		s.cgoMu.RUnlock()

		handOff(ticket, res, takeID)
	}
}

// gomaxprocsRefresh is how often drainPipe re-reads GOMAXPROCS into
// quietProcs. The runtime can change it while the process runs (container CPU
// limits), and reading it takes the scheduler's global lock, so once per
// completion is too often.
const gomaxprocsRefresh = 10 * time.Millisecond

// quietMinProcs is the fewest Ps a lone call's handoff runs quietly on: the
// waiter polling its result (handleState.pollResult) and the reader polling
// without yielding (ticketReader.pollPause).
//
// Neither loop passes through the scheduler, so together they hold two Ps,
// and the quiet handoff is only cheap while a third is left for everything
// else. With two Ps they held both: a goroutine sleeping 200 us between
// serial Calls woke 0.3-3.5 ms late at the median on an M5 Pro, against
// 2-8 us yielding, and under a Linux 2-CPU quota serial Calls themselves
// slowed (2.6-5.6 us against 2.0-2.7 us), the two pollers and the Rust worker
// contending for two CPUs. With three, that goroutine woke about as late as
// in a process making no Calls (38-43 us against 32 us on darwin, at most
// 0.91 ms against 0.97 ms on Linux, whose idle Ps sleep in millisecond epoll
// waits), and serial Calls kept the quiet handoff's gain: 29-42% faster than
// with it reverted at GOMAXPROCS 3, 4 and 8, and no different at 2.
// The record is bench/results/handoff-gomaxprocs/.
const quietMinProcs = 3

// quietAt reports whether a lone call's handoff runs quietly at procs Ps.
func quietAt(procs int) bool { return procs >= quietMinProcs }

// deliver routes one completion: directly into its waiting callSlot without
// locking handleState.mu, to the bin if abandoned, or into the cold-path
// completed map when no waiter is registered yet.
func (s *handleState) deliver(ticket uint64, res callResult, takeID uint64) (readied bool) {
	idx, gen, _, found := s.findSlot(ticket)
	if !found {
		// Cold path: worker finished before submitInput published ticket into
		// its callSlot (or ticket is synthetic in a unit test). Store in
		// completed and increment uncollected BEFORE re-scanning slots (Dekker
		// pair with submitInput's slot.stateGen.Store + s.uncollected.Load).
		s.mu.Lock()
		s.completed[ticket] = res
		if takeID != 0 {
			s.takeIDs[ticket] = takeID
		}
		s.uncollected.Add(1)
		idx, gen, _, found = s.findSlot(ticket)
		if !found {
			s.mu.Unlock()
			return false
		}
		// submitInput published concurrently; roll back cold-path store and
		// deliver directly through the slot.
		delete(s.completed, ticket)
		if takeID != 0 {
			delete(s.takeIDs, ticket)
		}
		s.uncollected.Add(-1)
		s.mu.Unlock()
	}

	slot := &s.slots[idx]
	for {
		sg := slot.stateGen.Load()
		if genOf(sg) != gen {
			// Slot was already reclaimed and reused; drop duplicate delivery.
			s.discardTake(takeID)
			return false
		}
		switch stateOf(sg) {
		case slotWaiting:
			if slot.stateGen.CompareAndSwap(sg, makeStateGen(gen, slotDelivered)) {
				slot.bufID.Store(0)
				slot.takeID = takeID
				slot.ch <- res
				return s.parkedWaiters.Load() > 0
			}
		case slotAbandoned:
			if slot.stateGen.CompareAndSwap(sg, makeStateGen(gen, slotFree)) {
				slot.bufID.Store(0)
				slot.ticket.Store(0)
				s.discardTake(takeID)
				s.freeSlots <- idx
				return true
			}
		case slotSubmitted:
			// No waiter registered yet: move result to cold-path completed map
			// before freeing the slot so a concurrent Wait that misses the slot
			// always finds the result in completed.
			s.mu.Lock()
			s.completed[ticket] = res
			if takeID != 0 {
				s.takeIDs[ticket] = takeID
			}
			s.uncollected.Add(1)
			if slot.stateGen.CompareAndSwap(sg, makeStateGen(gen, slotFree)) {
				slot.bufID.Store(0)
				slot.ticket.Store(0)
				s.mu.Unlock()
				s.freeSlots <- idx
				return true
			}
			// A waiter or Discard transitioned the slot first; roll back and retry.
			delete(s.completed, ticket)
			if takeID != 0 {
				delete(s.takeIDs, ticket)
			}
			s.uncollected.Add(-1)
			s.mu.Unlock()
		default:
			s.discardTake(takeID)
			return false
		}
	}
}
