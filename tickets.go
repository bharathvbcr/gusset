package gusset

// waitChan returns an empty result channel, reused lock-free when one is free.
func (s *handleState) waitChan() chan callResult {
	if s.waitChanPool != nil {
		select {
		case ch := <-s.waitChanPool:
			return ch
		default:
		}
	}
	return make(chan callResult, 1)
}

// recycleWaitChan returns a channel for lock-free reuse without holding mu.
// The caller guarantees the channel is no longer reachable by any send; a
// channel that still holds a value is dropped rather than reused, so a stale
// result can never reach the next waiter.
func (s *handleState) recycleWaitChan(ch chan callResult) {
	if len(ch) == 0 && s.waitChanPool != nil {
		select {
		case s.waitChanPool <- ch:
		default:
		}
	}
}

func (s *handleState) popTakeIDLocked(ticket uint64) uint64 {
	id := s.takeIDs[ticket]
	if id != 0 {
		delete(s.takeIDs, ticket)
		s.pendingTakes.Store(int32(len(s.takeIDs)))
	}
	return id
}

// takeUnclaimedLocked drops every result no waiter has claimed (the completed
// map) and returns the take buffer ids among them for the caller to free.
//
// A result already handed to a waiter keeps its id. That waiter holds a view of
// the buffer and pops the id itself; resetting takeIDs wholesale, as close and
// drainPipe's exit both did, made it pop 0 and return the view as if it were Go
// memory — read after Close freed it, or after this very path had freed it
// through bufFree. The id is how wait knows to copy under cgoMu, and how it
// learns the handle closed in between.
func (s *handleState) takeUnclaimedLocked() []uint64 {
	var ids []uint64
	for ticket := range s.completed {
		if id := s.popTakeIDLocked(ticket); id != 0 {
			ids = append(ids, id)
		}
	}
	s.completed = make(map[uint64]callResult)
	s.completedCount.Store(0)
	s.notifyUncollectedLocked()
	return ids
}

func (s *handleState) notifyUncollectedLocked() {
	if s.uncollectedCh != nil {
		select {
		case s.uncollectedCh <- struct{}{}:
		default:
		}
	}
}

// collectLocked ends a waiter's claim on a ticket whose outcome it holds: it
// removes the waiter's pending entry, pops the take buffer id and returns the
// permit, all in one critical section.
//
// These were separate steps under separate lock holds. Between them the
// ticket was still live in semTickets with no pending entry and no completed
// result, and a second Wait read that as "nobody is waiting": it registered and
// parked, to its deadline or forever, on a completion already handed out.
func (s *handleState) collectLocked(ticket uint64) uint64 {
	delete(s.pending, ticket)
	delete(s.syncPending, ticket)
	takeID := s.popTakeIDLocked(ticket)
	s.releaseSemLocked(ticket)
	return takeID
}

// discardTake releases a take() buffer nobody is going to consume.
func (s *handleState) discardTake(takeID uint64) {
	if takeID != 0 {
		_ = s.bufFree(takeID)
	}
}

// closedErr is the refusal for a handle that is closed or whose completion
// reader has stopped: ErrClosed, carrying the reader's failure when it stopped
// on its own while the handle was open (see drainExitError).
func (s *handleState) closedErr() error {
	if e := s.drainErr.Load(); e != nil {
		return e
	}
	return ErrClosed
}

func (s *handleState) releaseSemLocked(ticket uint64) {
	if _, ok := s.semTickets[ticket]; ok {
		delete(s.semTickets, ticket)
		<-s.sem // never blocks: this ticket's permit is held by definition
	}
}
