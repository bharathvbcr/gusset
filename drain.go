package gusset

import (
	"errors"
	"log/slog"
	"runtime"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Pre-allocated sentinel errors for inline cancel tags: zero allocations and
// zero cgo calls on cancelled completions. Messages match Rust's CancelReason
// Display and gusset_take shutdown classification so ffi.Error.Is matches
// context.Canceled, context.DeadlineExceeded, and ErrShutdown.
var (
	errCancelledExplicit = ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_CANCELED, "cancelled: Explicit", "", 0)
	errCancelledDeadline = ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_DEADLINE_EXCEEDED, "cancelled: DeadlineExceeded", "", 0)
	errCancelledShutdown = ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN, "cancelled: Shutdown", "", 0)
)

func inlineCancelError(tag uint64) error {
	switch tag {
	case ffi.InlineCancelExplicit:
		return errCancelledExplicit
	case ffi.InlineCancelDeadline:
		return errCancelledDeadline
	case ffi.InlineCancelShutdown:
		return errCancelledShutdown
	default:
		return nil
	}
}

// drainPipe reads completion records from the pipe and routes each result.
func drainPipe(s *handleState) {
	defer func() {
		s.signalStop()
		close(s.drainDone)
	}()
	tr := newTicketReader(s.pipe)
	tr.readTelemetry = s.observer != nil
	if s.ring.Attached() {
		// Runs before drainDone closes: close waits on drainDone, so by the
		// time it returns nothing reads the ring any more.
		defer s.ring.Release()
		if err := tr.attachRing(s.ring); err != nil {
			s.exitDrain(err)
			return
		}
	}
	switch s.spinPolicy {
	case SpinLowCPU:
		// Disable completion-reader spinning completely and always yield/park.
		tr.noSpin = true
		tr.inFlight = func() bool { return false }
		tr.yieldEachPoll = func() bool { return true }
	case SpinLowLatency:
		// Extend quiet reader polling up to 2 concurrent callers when GOMAXPROCS >= 4.
		tr.inFlight = func() bool {
			n := len(s.sem)
			return n == 1 || (n == 2 && s.lastProcs.Load() >= 4)
		}
		tr.yieldEachPoll = func() bool {
			n := len(s.sem)
			if n <= 1 {
				return !s.quietProcs.Load()
			}
			if n == 2 {
				return s.lastProcs.Load() < 4
			}
			return true
		}
	default:
		// Only a lone in-flight job earns the longer poll: under parallel load a
		// completion is always pending, and polling between them took a core the
		// workers needed (1 ms parallel jobs +18% on 4 vCPUs).
		tr.inFlight = func() bool { return len(s.sem) == 1 }
		// At most one call in flight with a P to spare is the case the poll is
		// quiet for (see ticketReader.pollPause and quietAt): a serial caller's
		// next call comes while the reader still polls after the last. Otherwise
		// the reader yields on every poll.
		tr.yieldEachPoll = func() bool { return !s.quietProcs.Load() || len(s.sem) > 1 }
	}
	// handOff delivers a completion and, when that readied a goroutine the
	// reader's polls will not yield to, yields to it now.
	handOff := func(ticket uint64, res callResult, takeID uint64, copyData bool) {
		var tel slotTelemetry
		if s.observer != nil {
			tel = tr.lastTelemetry
		}
		if s.deliver(ticket, res, takeID, tel, copyData) && !tr.yieldsEachPoll() {
			runtime.Gosched()
		}
	}
	var procsAt time.Time
	var takeBuf [MaxInlineBytes]byte
	var takePinner runtime.Pinner
	takePinner.Pin(&takeBuf[0])
	defer takePinner.Unpin()

	for {
		rec, err := tr.next()
		if err == nil && tr.lastTicket.Sub(procsAt) >= gomaxprocsRefresh {
			procsAt = tr.lastTicket
			procs := runtime.GOMAXPROCS(0)
			s.quietProcs.Store(quietAt(procs))
			s.lastProcs.Store(int32(procs))
		}
		if err != nil {
			s.exitDrain(err)
			return
		}

		ticket := rec.Ticket

		// An inline completion (small success, small engine error, or cancel
		// tag) arrived whole in its record: no gusset_take, no registry buffer
		// or status to free, and no cgoMu. For inline data, deliver copies out
		// of the reader's buffer only when the ticket is not abandoned.
		if rec.Inline {
			if s.observer == nil && s.abandonedCount.Load() > 0 {
				if abandoned, readied := s.consumeAbandoned(ticket); abandoned {
					if readied && !tr.yieldsEachPoll() {
						runtime.Gosched()
					}
					continue
				}
			}
			switch {
			case s.closed.Load():
				handOff(ticket, callResult{err: errDrainClosed}, 0, false)
			case rec.CancelTag != 0:
				handOff(ticket, callResult{err: inlineCancelError(rec.CancelTag)}, 0, false)
			case rec.IsErr:
				// What gusset_take reports for a JobError. The kind stays zero,
				// FFI_KIND_ENGINE, so it can match no runtime sentinel.
				handOff(ticket, callResult{err: &ffi.Error{Code: ffi.FFI_ERR, DomainCode: rec.DomainCode, Msg: string(rec.Data)}}, 0, false)
			default:
				handOff(ticket, callResult{data: rec.Data}, 0, true)
			}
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
			handOff(ticket, callResult{err: errDrainClosed}, 0, false)
			continue
		}

		// Retrieve result from Rust
		bufID, outBytes, takeErr := ffi.TakeCopy(s.ptr, ticket, takeBuf[:])
		var res callResult
		var takeID uint64
		switch {
		case takeErr != nil:
			if errors.Is(takeErr, ErrPanic) {
				s.latchPoisoned()
			}
			res = callResult{err: takeErr}
		case (bufID&ffi.TakeOwnedFlag) != 0 || (bufID > 0 && len(outBytes) > MaxInlineBytes):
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

		handOff(ticket, res, takeID, false)
	}
}

// exitDrain records a drain-reader failure, wakes any pending waiters, and
// releases unclaimed buffers before drainPipe returns.
func (s *handleState) exitDrain(err error) {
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
	for t, ch := range s.pending {
		if ch != nil { // nil: already delivered, its waiter is collecting
			s.pending[t] = nil
			ch <- callResult{err: waiterErr}
		}
	}
	var toFree []uint64
	if !s.closed.Load() {
		toFree = s.takeUnclaimedLocked()
	}
	s.drainExited.Store(true)
	// Permits held by abandoned tickets are returned by close, which
	// drains every entry in semTickets. Clearing the set here only stops
	// a late completion from being treated as abandoned after the drain
	// reader has already given up on the pipe.
	s.clearAbandonedLocked()
	clear(s.callTimings)
	clear(s.pendingObserve)
	s.mu.Unlock()

	if exit != nil {
		slog.Warn("gusset: completion reader stopped while the handle was open; "+
			"its waiters and every later call fail with ErrClosed", "err", exit.cause)
	}
	for _, id := range toFree {
		_ = s.bufFree(id)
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

// deliver routes one completion: to its waiter, to the completed map for a
// waiter yet to arrive, or straight to the bin when the owner has abandoned the
// ticket.
//
// The pool permit tracks a busy worker, not an uncollected result. It comes
// back when the work stops and nobody is still waiting: an abandoned ticket,
// or a result parked in completed because Submit had no Wait yet. A live
// waiter returns the permit itself in collectLocked. Releasing it only in
// those two places is what lets pool_size fire-and-forget Submits finish
// without wedging the next Submit, and what keeps a still-running abandoned
// job from sharing its worker (I4).
//
// readied reports that the delivery may have made a goroutine runnable: a
// waiter that parked on its channel with at most one call in flight, or two
// under SpinLowLatency (see waitInternal), or a submitter parked on the permit
// returned here.
func (s *handleState) deliver(ticket uint64, res callResult, takeID uint64, tel slotTelemetry, copyData bool) (readied bool) {
	s.mu.Lock()
	s.releaseInFlightIDLocked(ticket)
	if _, gone := s.abandoned[ticket]; gone {
		delete(s.abandoned, ticket)
		s.abandonedCount.Add(-1)
		heldPermit := false
		if _, held := s.semTickets[ticket]; held {
			delete(s.semTickets, ticket)
			heldPermit = true
		}
		var stats CallStats
		var shouldObserve bool
		if s.observer != nil {
			stats, shouldObserve = s.prepareObservationLocked(ticket, res.err, tel, heldPermit)
		}
		s.mu.Unlock()

		// Poison is not latched here. drainPipe latches it off the take error
		// before it calls deliver, so it is already set for an abandoned panic
		// as much as for a collected one (I2). A second store here read as a
		// safety net but was unkillable by any mutation, which is how a line
		// that guards nothing comes to look like a line that guards something.
		s.discardTake(takeID)
		if heldPermit {
			// Never blocks: the permit for this ticket is held by definition.
			<-s.sem
		}
		if shouldObserve {
			s.invokeObserver(stats)
		}
		return heldPermit
	}

	if copyData {
		if len(res.data) > 0 {
			out := make([]byte, len(res.data))
			copy(out, res.data)
			res.data = out
		} else {
			res.data = nil
		}
	}

	if takeID != 0 {
		s.takeIDs[ticket] = takeID
	}
	if ch := s.pending[ticket]; ch != nil {
		// The entry stays, nil, until the waiter has collected: popped its take
		// id and returned its permit (collectLocked). Deleting it here left the
		// ticket live with no waiter in between, and a second Wait registered
		// and parked on a completion that had already been handed out.
		s.pending[ticket] = nil
		ch <- res
		var stats CallStats
		var shouldObserve bool
		if s.observer != nil {
			stats, shouldObserve = s.prepareObservationLocked(ticket, res.err, tel, false)
		}
		s.mu.Unlock()
		if shouldObserve {
			s.invokeObserver(stats)
		}
		// Read after the send: a waiter that registers as parked later finds
		// the result already buffered and never parks (waitInternal).
		return s.parkedWaiters.Load() > 0
	}
	s.completed[ticket] = res
	// The worker is done and no waiter is registered. The result stays until
	// Wait or Close. The permit does not: leaving it in semTickets wedged the
	// handle after pool_size Submits that nobody waited on.
	//
	// Submit may still be inserting semTickets (the job can finish before that
	// assignment). If the ticket is not here yet, Submit releases when it sees
	// the completed entry.
	heldPermit := false
	if _, held := s.semTickets[ticket]; held {
		delete(s.semTickets, ticket)
		heldPermit = true
	}
	var stats CallStats
	var shouldObserve bool
	if s.observer != nil {
		stats, shouldObserve = s.prepareObservationLocked(ticket, res.err, tel, heldPermit)
	}
	s.mu.Unlock()
	if heldPermit {
		<-s.sem
	}
	if shouldObserve {
		s.invokeObserver(stats)
	}
	return heldPermit
}

// prepareObservationLocked builds CallStats with live handle gauges while mu
// is held. If submitInput has not yet registered this ticket in callTimings,
// it stashes the observation in pendingObserve for submitInput to invoke.
func (s *handleState) prepareObservationLocked(ticket uint64, callErr error, tel slotTelemetry, releasingPermit bool) (CallStats, bool) {
	now := time.Now()
	inFlight := len(s.sem)
	if releasingPermit && inFlight > 0 {
		inFlight--
	}
	stats := CallStats{
		Ticket:             ticket,
		Err:                callErr,
		TelemetryAvailable: tel.available,
		InFlight:           inFlight,
		Uncollected:        len(s.completed),
		Abandoned:          len(s.abandoned),
		BufBytes:           s.bufBytes.Load(),
		Poisoned:           s.poisoned.Load(),
	}
	if tel.available {
		stats.QueueDelay = nsToDuration(tel.QueueDelayNS)
		stats.ExecDuration = nsToDuration(tel.ExecNS)
		stats.WorkerID = tel.WorkerID
		stats.OutcomeFlags = tel.OutcomeFlags
	}
	if timing, ok := s.callTimings[ticket]; ok {
		delete(s.callTimings, ticket)
		stats.SemWait = timing.semWait
		if d := now.Sub(timing.start); d > 0 {
			stats.TotalDuration = d
		}
		return stats, true
	}
	// Fast-worker race: worker completed before submitInput acquired mu.
	s.pendingObserve[ticket] = pendingObservation{
		stats:       stats,
		completedAt: now,
	}
	return CallStats{}, false
}

// invokeObserver calls the configured WithCallObserver callback with internal
// locks released, recovering any panic so an observer bug cannot kill drainPipe.
func (s *handleState) invokeObserver(stats CallStats) {
	fn := s.observer
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("gusset: call observer panicked", "ticket", stats.Ticket, "panic", r)
		}
	}()
	fn(stats)
}
