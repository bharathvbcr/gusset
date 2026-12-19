package gusset

// inFlightCount returns the number of currently occupied callSlots.
func (s *handleState) inFlightCount() int {
	return len(s.slots) - len(s.freeSlots)
}

// canQuietSpin reports whether the drain reader can poll without yielding
// between polls, given the cached GOMAXPROCS and current in-flight count.
// Leaves one P for drainPipe and at least one spare P for Rust workers and
// other goroutines.
func (s *handleState) canQuietSpin() bool {
	procs := int(s.cachedProcs.Load())
	return procs >= quietMinProcs && s.inFlightCount() <= procs-2
}

// canPollResult reports whether a waiter may spin on its slot channel before
// parking, and whether drainPipe should use its busy spin budget.
func (s *handleState) canPollResult() bool {
	procs := int(s.cachedProcs.Load())
	inFlight := s.inFlightCount()
	return procs >= quietMinProcs && inFlight >= 1 && inFlight <= procs-2
}

// findSlot locates the active callSlot holding ticket, returning its index,
// generation, and observed state without acquiring handleState.mu.
func (s *handleState) findSlot(ticket uint64) (idx int, gen uint64, st uint32, ok bool) {
	if ticket == 0 {
		return -1, 0, slotFree, false
	}
	for i := range s.slots {
		slot := &s.slots[i]
		sg := slot.stateGen.Load()
		state := stateOf(sg)
		if state == slotFree {
			continue
		}
		if slot.ticket.Load() != ticket {
			continue
		}
		sg2 := slot.stateGen.Load()
		if genOf(sg2) != genOf(sg) || stateOf(sg2) == slotFree {
			continue
		}
		return i, genOf(sg2), stateOf(sg2), true
	}
	return -1, 0, slotFree, false
}

// lookupSlot checks hintSlot first (O(1) for synchronous Call/CallBuffer)
// before falling back to findSlot.
func (s *handleState) lookupSlot(ticket uint64, hintSlot int) (idx int, gen uint64, st uint32, ok bool) {
	if hintSlot >= 0 && hintSlot < len(s.slots) {
		slot := &s.slots[hintSlot]
		sg := slot.stateGen.Load()
		if state := stateOf(sg); state != slotFree && slot.ticket.Load() == ticket {
			sg2 := slot.stateGen.Load()
			if genOf(sg2) == genOf(sg) && stateOf(sg2) != slotFree {
				return hintSlot, genOf(sg2), stateOf(sg2), true
			}
		}
	}
	return s.findSlot(ticket)
}

// freeSlot returns a completed slot to freeSlots. Caller must have exclusive
// ownership of (slotIdx, gen) (e.g. after receiving from slot.ch in slotDelivered).
func (s *handleState) freeSlot(slotIdx int, gen uint64) {
	slot := &s.slots[slotIdx]
	slot.ticket.Store(0)
	slot.stateGen.Store(makeStateGen(gen, slotFree))
	s.freeSlots <- slotIdx
}

func (s *handleState) popTakeIDLocked(ticket uint64) uint64 {
	id := s.takeIDs[ticket]
	delete(s.takeIDs, ticket)
	return id
}

// takeUnclaimedLocked drops every result no waiter has claimed (the completed
// map) and returns the take buffer ids among them for the caller to free.
func (s *handleState) takeUnclaimedLocked() []uint64 {
	var ids []uint64
	for ticket := range s.completed {
		if id := s.popTakeIDLocked(ticket); id != 0 {
			ids = append(ids, id)
		}
	}
	s.completed = make(map[uint64]callResult)
	s.uncollected.Store(0)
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
