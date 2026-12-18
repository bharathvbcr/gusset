package gusset

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// Pure-Go small-step DFS schedule explorer for ticket_reader.go and drain.go /
// handle.go, following GoSree's ExploreSchedules pattern.
//
// While Rust `loom` exhaustively verifies `crates/gusset/src/pool/ring.rs`
// under C11/C++11 weak-memory semantics, this paired Go-side model explores
// all reachable goroutine interleavings of:
//   - `ticketReader.next` / `waitRing` (`waiting`, `overflowSeen`, `tokensOwed`)
//   - `fillMode` pipe buffer compaction across split reads
//   - `Handle.Close` and `drainPipe` exit synchronization (`cgoMu`, `drainDone`,
//     `pending` waiters, `semTickets` permits)
//
// Bidirectional methodology:
//   1. Contracted proofs verify zero faults across 100% of explored schedules.
//   2. Fault-injection tests mutate one protocol transition at a time and
//      assert that the explorer deterministically convicts the concrete fault
//      with a witness schedule.

type readerFaultKind string

const (
	faultLostWakeup          readerFaultKind = "LostWakeup"
	faultLostCompletion      readerFaultKind = "LostCompletion"
	faultDuplicateCompletion readerFaultKind = "DuplicateCompletion"
	faultCorruptRecord       readerFaultKind = "CorruptRecord"
	faultTokenLeak           readerFaultKind = "TokenLeak"
	faultOverflowMismatch    readerFaultKind = "OverflowMismatch"
	faultCloseDeadlock       readerFaultKind = "CloseDeadlock"
	faultStrandedWaiter      readerFaultKind = "StrandedWaiter"
	faultPermitLeak          readerFaultKind = "PermitLeak"
)

type readerSafetyFault struct {
	Kind     readerFaultKind
	Detail   string
	Schedule []int
}

type readerExplorationSummary struct {
	ExploredStates     int
	UniqueStates       int
	CompletedSchedules int
	Faults             []readerSafetyFault
}

type readerModelConfig struct {
	name           string
	ringCapacity   uint64
	pipeBufCap     int
	readChunkMax   int
	producers      [][]uint64
	enableClose    bool
	pendingWaiters []uint64
	// workerWaitsForDrain models a worker blocked on a full pipe write during
	// HandleClose (drain.go:98-104), so Close holding cgoMu.Lock waits for
	// drainPipe to keep draining.
	workerWaitsForDrain bool

	// Fault-injection toggles (all false in contracted proofs).
	bugSkipWaitRingRecheck         bool
	bugSkipOverflowCheckBeforePark bool
	bugSkipOverflowSeenIncrement   bool
	bugSkipTokensOwedIncrement     bool
	bugSkipTokensOwedDrain         bool
	bugBlockingEnterCgo            bool
	bugCloseWaitsBeforeDeadline    bool
	bugDrainExitSkipsPendingWake   bool
}

type modelSlot struct {
	seq    uint64
	ticket uint64
}

type producerPC int

const (
	prodTryPublish producerPC = iota
	prodTakeWaiter
	prodWriteWakeToken
	prodWriteOverflowPipe
	prodNoteOverflow
	prodDone
)

type producerState struct {
	tickets []uint64
	idx     int
	pc      producerPC
	cur     uint64
}

type readerPC int

const (
	rdrCheckRing readerPC = iota
	rdrParseBuffered
	rdrCheckDrainPipe
	rdrFillNow
	rdrWaitSetWaiting
	rdrWaitRecheck
	rdrWaitPark
	rdrWaitClearWaiting
	rdrDeliver
	rdrExit
	rdrDone
)

type readerState struct {
	pc           readerPC
	head         uint64
	overflowSeen uint64
	tokensOwed   int
	buf          []byte
	start        int
	end          int
	pendingTkt   uint64
	parkErr      bool
	delivered    []uint64
}

type closerPC int

const (
	closeSetClosed closerPC = iota
	closeAcquireCgoMu
	closeHandleClose
	closeSetDeadline
	closeWaitDrainDone
	closeDrainPermits
	closeDone
)

type readerMachineState struct {
	// Shared ring
	capacity uint64
	mask     uint64
	slots    []modelSlot
	tail     uint64
	waiting  uint32
	overflow uint64

	// Completion pipe
	pipeBytes       []byte
	writeClosed     bool
	readDeadlineSet bool
	tokensWritten   int

	// Goroutines
	producers []producerState
	reader    readerState

	// Handle / drainPipe state
	hasCloser   bool
	closer      closerPC
	closed      bool
	cgoMuWriter bool
	cgoMuReader bool
	drainExited bool
	drainDone   bool
	pending     map[uint64]bool // true = waiter still waiting, false = woken
	semTickets  map[uint64]bool // true = permit still held
	deliveredTo map[uint64]int  // ticket -> delivery count
}

func newReaderMachineState(cfg readerModelConfig) readerMachineState {
	slots := make([]modelSlot, cfg.ringCapacity)
	for i := uint64(0); i < cfg.ringCapacity; i++ {
		slots[i] = modelSlot{seq: i}
	}
	prods := make([]producerState, len(cfg.producers))
	for i, tkts := range cfg.producers {
		cp := append([]uint64(nil), tkts...)
		pc := prodTryPublish
		if len(cp) == 0 {
			pc = prodDone
		}
		prods[i] = producerState{tickets: cp, pc: pc}
	}
	pending := make(map[uint64]bool, len(cfg.pendingWaiters))
	semTickets := make(map[uint64]bool, len(cfg.pendingWaiters))
	for _, t := range cfg.pendingWaiters {
		pending[t] = true
		semTickets[t] = true
	}
	for _, tkts := range cfg.producers {
		for _, t := range tkts {
			semTickets[t] = true
		}
	}
	bufCap := cfg.pipeBufCap
	if bufCap <= 0 {
		bufCap = 32
	}
	return readerMachineState{
		capacity:    cfg.ringCapacity,
		mask:        cfg.ringCapacity - 1,
		slots:       slots,
		producers:   prods,
		reader:      readerState{pc: rdrCheckRing, buf: make([]byte, bufCap)},
		hasCloser:   cfg.enableClose,
		closer:      closeSetClosed,
		pending:     pending,
		semTickets:  semTickets,
		deliveredTo: make(map[uint64]int),
	}
}

func (s *readerMachineState) clone() readerMachineState {
	cp := *s
	cp.slots = append([]modelSlot(nil), s.slots...)
	cp.pipeBytes = append([]byte(nil), s.pipeBytes...)
	cp.producers = append([]producerState(nil), s.producers...)
	cp.reader.buf = append([]byte(nil), s.reader.buf...)
	cp.reader.delivered = append([]uint64(nil), s.reader.delivered...)
	cp.pending = make(map[uint64]bool, len(s.pending))
	for k, v := range s.pending {
		cp.pending[k] = v
	}
	cp.semTickets = make(map[uint64]bool, len(s.semTickets))
	for k, v := range s.semTickets {
		cp.semTickets[k] = v
	}
	cp.deliveredTo = make(map[uint64]int, len(s.deliveredTo))
	for k, v := range s.deliveredTo {
		cp.deliveredTo[k] = v
	}
	return cp
}

func (s *readerMachineState) stateKey() string {
	var b strings.Builder
	fmt.Fprintf(&b, "t=%d,w=%d,ov=%d,wc=%v,rd=%v,tw=%d|",
		s.tail, s.waiting, s.overflow, s.writeClosed, s.readDeadlineSet, s.tokensWritten)
	for _, sl := range s.slots {
		fmt.Fprintf(&b, "%d:%d,", sl.seq, sl.ticket)
	}
	fmt.Fprintf(&b, "|p=%x|r=%d,%d,%d,%d,%d,%d,%x,%d,%v|",
		s.pipeBytes, s.reader.pc, s.reader.head, s.reader.overflowSeen,
		s.reader.tokensOwed, s.reader.start, s.reader.end,
		s.reader.buf[s.reader.start:s.reader.end], s.reader.pendingTkt, s.reader.parkErr)
	for _, p := range s.producers {
		fmt.Fprintf(&b, "%d:%d:%d,", p.pc, p.idx, p.cur)
	}
	if s.hasCloser {
		fmt.Fprintf(&b, "|c=%d,%v,%v,%v,%v,%v",
			s.closer, s.closed, s.cgoMuWriter, s.cgoMuReader, s.drainExited, s.drainDone)
	}
	return b.String()
}

func (s *readerMachineState) ringReady() bool {
	return s.slots[s.reader.head&s.mask].seq == s.reader.head+1
}

func (s *readerMachineState) overflowPending() bool {
	return int64(s.overflow-s.reader.overflowSeen) > 0
}

func (s *readerMachineState) allProducersDone() bool {
	for i := range s.producers {
		if s.producers[i].pc != prodDone {
			return false
		}
	}
	return true
}

func (s *readerMachineState) allDone() bool {
	if !s.allProducersDone() || s.reader.pc != rdrDone {
		return false
	}
	if s.hasCloser && s.closer != closeDone {
		return false
	}
	return true
}

func (s *readerMachineState) numGoroutines() int {
	n := len(s.producers) + 1 // producers + reader
	if s.hasCloser {
		n++
	}
	return n
}

func (s *readerMachineState) readerGID() int { return len(s.producers) }
func (s *readerMachineState) closerGID() int { return len(s.producers) + 1 }

func (s *readerMachineState) isEnabled(gid int, cfg readerModelConfig) bool {
	if gid < len(s.producers) {
		return s.producers[gid].pc != prodDone
	}
	if gid == s.readerGID() {
		switch s.reader.pc {
		case rdrDone:
			return false
		case rdrWaitPark:
			return len(s.pipeBytes) > 0 || s.writeClosed || s.readDeadlineSet
		case rdrDeliver:
			if cfg.enableClose && cfg.bugBlockingEnterCgo && s.cgoMuWriter {
				return false
			}
			return true
		default:
			return true
		}
	}
	// Closer goroutine.
	switch s.closer {
	case closeDone:
		return false
	case closeAcquireCgoMu:
		return !s.cgoMuReader
	case closeHandleClose:
		if cfg.workerWaitsForDrain && !s.allProducersDone() {
			return false
		}
		if cfg.workerWaitsForDrain && len(s.reader.delivered) == 0 && len(s.producers) > 0 {
			return false
		}
		return true
	case closeWaitDrainDone:
		return s.drainDone
	default:
		return true
	}
}

func encodeTicketWord(v uint64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return b[:]
}

func (s *readerMachineState) compactAndReadPipe(cfg readerModelConfig, blocking bool) (readBytes int, err bool) {
	r := &s.reader
	// Mirrors ticketReader.fillMode (ticket_reader.go:272-283).
	if r.start > 0 {
		copy(r.buf[:], r.buf[r.start:r.end])
		r.end -= r.start
		r.start = 0
	}
	if s.readDeadlineSet {
		return 0, true
	}
	avail := len(r.buf) - r.end
	if len(s.pipeBytes) == 0 {
		if s.writeClosed {
			return 0, true // io.EOF
		}
		if blocking {
			// Should not happen: rdrWaitPark checks readability before stepping.
			return 0, false
		}
		return 0, false // EAGAIN in readNow
	}
	n := len(s.pipeBytes)
	if cfg.readChunkMax > 0 && n > cfg.readChunkMax {
		n = cfg.readChunkMax
	}
	if n > avail {
		n = avail
	}
	copy(r.buf[r.end:r.end+n], s.pipeBytes[:n])
	s.pipeBytes = s.pipeBytes[n:]
	r.end += n
	return n, false
}

func (s *readerMachineState) stepProducer(gid int, cfg readerModelConfig) []readerSafetyFault {
	p := &s.producers[gid]
	switch p.pc {
	case prodTryPublish:
		t := p.tickets[p.idx]
		p.cur = t
		pos := s.tail
		slot := &s.slots[pos&s.mask]
		if slot.seq == pos {
			s.tail = pos + 1
			slot.ticket = t
			slot.seq = pos + 1
			p.pc = prodTakeWaiter
		} else {
			// Full ring: spill to pipe.
			p.pc = prodWriteOverflowPipe
		}
	case prodTakeWaiter:
		if s.waiting != 0 {
			s.waiting = 0
			p.pc = prodWriteWakeToken
		} else {
			s.advanceProducer(p, cfg)
		}
	case prodWriteWakeToken:
		s.pipeBytes = append(s.pipeBytes, encodeTicketWord(0)...)
		s.tokensWritten++
		s.advanceProducer(p, cfg)
	case prodWriteOverflowPipe:
		s.pipeBytes = append(s.pipeBytes, encodeTicketWord(p.cur)...)
		p.pc = prodNoteOverflow
	case prodNoteOverflow:
		s.overflow++
		s.advanceProducer(p, cfg)
	}
	return nil
}

func (s *readerMachineState) advanceProducer(p *producerState, cfg readerModelConfig) {
	p.idx++
	if p.idx >= len(p.tickets) {
		p.pc = prodDone
		// In non-close scenarios, once all producers finish, close the pipe write end
		// so the reader reaches io.EOF cleanly (mirroring FuzzTicketReaderFakeRing).
		if !cfg.enableClose && s.allProducersDone() {
			s.writeClosed = true
		}
	} else {
		p.pc = prodTryPublish
	}
}

func (s *readerMachineState) stepReader(cfg readerModelConfig, sched []int) []readerSafetyFault {
	r := &s.reader
	var faults []readerSafetyFault
	switch r.pc {
	case rdrCheckRing:
		if s.ringReady() {
			slot := &s.slots[r.head&s.mask]
			t := slot.ticket
			slot.seq = r.head + s.capacity
			r.head++
			if t == 0 {
				faults = append(faults, readerSafetyFault{
					Kind:     faultCorruptRecord,
					Detail:   "popped ticket 0 from ring slot",
					Schedule: sched,
				})
			}
			r.pendingTkt = t
			r.pc = rdrDeliver
		} else {
			r.pc = rdrParseBuffered
		}

	case rdrParseBuffered:
		if r.end-r.start >= 8 {
			w := binary.LittleEndian.Uint64(r.buf[r.start : r.start+8])
			r.start += 8
			if w == 0 {
				if r.tokensOwed > 0 {
					r.tokensOwed--
				}
				r.pc = rdrCheckRing
			} else {
				if !cfg.bugSkipOverflowSeenIncrement {
					r.overflowSeen++
				}
				r.pendingTkt = w
				r.pc = rdrDeliver
			}
		} else {
			r.pc = rdrCheckDrainPipe
		}

	case rdrCheckDrainPipe:
		needDrain := s.overflowPending()
		if !cfg.bugSkipTokensOwedDrain && r.tokensOwed > 0 {
			needDrain = true
		}
		if needDrain {
			r.pc = rdrFillNow
		} else {
			r.pc = rdrWaitSetWaiting
		}

	case rdrFillNow:
		n, err := s.compactAndReadPipe(cfg, false)
		if err {
			r.pc = rdrExit
		} else if n > 0 {
			r.pc = rdrCheckRing
		} else {
			r.pc = rdrWaitSetWaiting
		}

	case rdrWaitSetWaiting:
		s.waiting = 1
		r.pc = rdrWaitRecheck

	case rdrWaitRecheck:
		if !cfg.bugSkipWaitRingRecheck {
			ready := s.ringReady()
			if !cfg.bugSkipOverflowCheckBeforePark && s.overflowPending() {
				ready = true
			}
			if ready {
				r.parkErr = false
				r.pc = rdrWaitClearWaiting
				break
			}
		}
		r.pc = rdrWaitPark

	case rdrWaitPark:
		_, err := s.compactAndReadPipe(cfg, true)
		r.parkErr = err
		r.pc = rdrWaitClearWaiting

	case rdrWaitClearWaiting:
		old := s.waiting
		s.waiting = 0
		if old == 0 && !cfg.bugSkipTokensOwedIncrement {
			r.tokensOwed++
		}
		if r.parkErr {
			r.parkErr = false
			r.pc = rdrExit
		} else {
			r.pc = rdrCheckRing
		}

	case rdrDeliver:
		t := r.pendingTkt
		r.pendingTkt = 0
		if cfg.enableClose && !cfg.bugBlockingEnterCgo {
			// Non-blocking enterCgo (drain.go:105): if closed, discard without cgoMu.
			if !s.closed && !s.cgoMuWriter {
				s.cgoMuReader = true
				s.cgoMuReader = false
			}
		}
		s.deliveredTo[t]++
		if s.deliveredTo[t] > 1 {
			faults = append(faults, readerSafetyFault{
				Kind:     faultDuplicateCompletion,
				Detail:   fmt.Sprintf("ticket %d delivered %d times", t, s.deliveredTo[t]),
				Schedule: sched,
			})
		}
		r.delivered = append(r.delivered, t)
		if waiting, ok := s.pending[t]; ok && waiting {
			s.pending[t] = false
		}
		delete(s.semTickets, t)
		r.pc = rdrCheckRing

	case rdrExit:
		if !cfg.bugDrainExitSkipsPendingWake {
			for t, waiting := range s.pending {
				if waiting {
					s.pending[t] = false
				}
			}
		}
		s.drainExited = true
		s.drainDone = true
		r.pc = rdrDone
	}
	return faults
}

func (s *readerMachineState) stepCloser(cfg readerModelConfig) []readerSafetyFault {
	switch s.closer {
	case closeSetClosed:
		s.closed = true
		s.closer = closeAcquireCgoMu
	case closeAcquireCgoMu:
		s.cgoMuWriter = true
		s.closer = closeHandleClose
	case closeHandleClose:
		// Workers joined and write end closed (handle.go:309).
		s.writeClosed = true
		s.cgoMuWriter = false
		if cfg.bugCloseWaitsBeforeDeadline {
			// Bug: wait on drainDone without setting read deadline, and suppose
			// an inherited/leaked fd kept writeClosed false.
			s.writeClosed = false
			s.closer = closeWaitDrainDone
		} else {
			s.closer = closeSetDeadline
		}
	case closeSetDeadline:
		s.readDeadlineSet = true
		s.closer = closeWaitDrainDone
	case closeWaitDrainDone:
		s.closer = closeDrainPermits
	case closeDrainPermits:
		for t := range s.semTickets {
			delete(s.semTickets, t)
		}
		s.closer = closeDone
	}
	return nil
}

func checkTerminalInvariants(s *readerMachineState, cfg readerModelConfig, sched []int) []readerSafetyFault {
	var faults []readerSafetyFault

	if cfg.enableClose {
		for t, stillWaiting := range s.pending {
			if stillWaiting {
				faults = append(faults, readerSafetyFault{
					Kind:     faultStrandedWaiter,
					Detail:   fmt.Sprintf("pending waiter for ticket %d never woken after Close/drainPipe exit", t),
					Schedule: sched,
				})
			}
		}
		if len(s.semTickets) > 0 {
			faults = append(faults, readerSafetyFault{
				Kind:     faultPermitLeak,
				Detail:   fmt.Sprintf("%d semaphore permits leaked after Close", len(s.semTickets)),
				Schedule: sched,
			})
		}
		return faults
	}

	// Non-close completion scenarios: every produced ticket must be delivered once.
	expected := make(map[uint64]bool)
	for _, tkts := range cfg.producers {
		for _, t := range tkts {
			expected[t] = true
		}
	}
	for t := range expected {
		if s.deliveredTo[t] == 0 {
			faults = append(faults, readerSafetyFault{
				Kind:     faultLostCompletion,
				Detail:   fmt.Sprintf("ticket %d was never delivered (delivered=%v)", t, s.reader.delivered),
				Schedule: sched,
			})
		}
	}
	if s.reader.overflowSeen != s.overflow {
		faults = append(faults, readerSafetyFault{
			Kind:     faultOverflowMismatch,
			Detail:   fmt.Sprintf("overflowSeen=%d disagrees with ring.overflow=%d", s.reader.overflowSeen, s.overflow),
			Schedule: sched,
		})
	}
	// If any wake tokens remain unread in the pipe or unconsumed in buf, or
	// tokensOwed disagrees with unread tokens, flag a token leak.
	if s.reader.tokensOwed < 0 {
		faults = append(faults, readerSafetyFault{
			Kind:     faultTokenLeak,
			Detail:   fmt.Sprintf("tokensOwed went negative (%d)", s.reader.tokensOwed),
			Schedule: sched,
		})
	}
	if len(s.pipeBytes) > 0 || s.reader.end-s.reader.start > 0 {
		faults = append(faults, readerSafetyFault{
			Kind:     faultTokenLeak,
			Detail:   fmt.Sprintf("unread pipe bytes remain after drain: pipe=%d buf=%d tokensOwed=%d", len(s.pipeBytes), s.reader.end-s.reader.start, s.reader.tokensOwed),
			Schedule: sched,
		})
	}
	return faults
}

func exploreReaderSchedules(cfg readerModelConfig, maxStates int) readerExplorationSummary {
	if maxStates <= 0 {
		maxStates = 50000
	}
	init := newReaderMachineState(cfg)
	var summary readerExplorationSummary
	seenFaultKinds := make(map[readerFaultKind]bool)
	visited := make(map[string]bool)

	recordFault := func(f readerSafetyFault) {
		if !seenFaultKinds[f.Kind] {
			seenFaultKinds[f.Kind] = true
			summary.Faults = append(summary.Faults, f)
		}
	}

	var dfs func(st readerMachineState, sched []int)
	dfs = func(st readerMachineState, sched []int) {
		if summary.ExploredStates >= maxStates {
			return
		}
		summary.ExploredStates++

		key := st.stateKey()
		if visited[key] {
			return
		}
		visited[key] = true
		summary.UniqueStates++

		if st.allDone() {
			summary.CompletedSchedules++
			for _, f := range checkTerminalInvariants(&st, cfg, sched) {
				recordFault(f)
			}
			return
		}

		anyEnabled := false
		for gid := 0; gid < st.numGoroutines(); gid++ {
			if !st.isEnabled(gid, cfg) {
				continue
			}
			anyEnabled = true
			next := st.clone()
			nextSched := append(append([]int(nil), sched...), gid)

			var faults []readerSafetyFault
			switch {
			case gid < len(next.producers):
				faults = next.stepProducer(gid, cfg)
			case gid == next.readerGID():
				faults = next.stepReader(cfg, nextSched)
			default:
				faults = next.stepCloser(cfg)
			}
			for _, f := range faults {
				recordFault(f)
			}

			// Step-level wake-token conservation check: if a producer wrote a
			// wake token into the pipe and the reader just cleared waiting
			// without parking, tokensOwed must reflect the owed token (or the
			// token must already be buffered/consumed) so the reader will drain
			// it with readNow instead of letting tokens pile up in the pipe.
			if gid == next.readerGID() && st.reader.pc == rdrWaitClearWaiting &&
				st.waiting == 0 && len(next.pipeBytes) >= 8 &&
				next.reader.tokensOwed == 0 && !next.overflowPending() {
				recordFault(readerSafetyFault{
					Kind:     faultTokenLeak,
					Detail:   "waiting was taken by producer (token in pipe) but tokensOwed remained 0",
					Schedule: nextSched,
				})
			}
			// Step-level check for bugSkipTokensOwedDrain: reader enters
			// rdrWaitSetWaiting while tokensOwed > 0 and wake tokens sit in pipe.
			if gid == next.readerGID() && st.reader.pc == rdrCheckDrainPipe &&
				next.reader.pc == rdrWaitSetWaiting && next.reader.tokensOwed > 0 && len(next.pipeBytes) >= 8 {
				recordFault(readerSafetyFault{
					Kind:     faultTokenLeak,
					Detail:   fmt.Sprintf("reader skipped readNow drain with tokensOwed=%d and %d bytes in pipe", next.reader.tokensOwed, len(next.pipeBytes)),
					Schedule: nextSched,
				})
			}
			// Step-level lost-wakeup check: waitRing (ticket_reader.go:228)
			// must never transition from rdrWaitRecheck to rdrWaitPark when a
			// ring slot is already published or overflow is already pending.
			if gid == next.readerGID() && st.reader.pc == rdrWaitRecheck &&
				next.reader.pc == rdrWaitPark && (next.ringReady() || next.overflowPending()) {
				recordFault(readerSafetyFault{
					Kind:     faultLostWakeup,
					Detail:   fmt.Sprintf("reader entered readPark with ringReady=%v overflowPending=%v", next.ringReady(), next.overflowPending()),
					Schedule: nextSched,
				})
			}

			dfs(next, nextSched)
		}

		if !anyEnabled {
			// Deadlock: no goroutine can step, yet not all are done.
			switch {
			case cfg.enableClose && st.closer != closeDone:
				recordFault(readerSafetyFault{
					Kind:     faultCloseDeadlock,
					Detail:   fmt.Sprintf("deadlock during Handle.Close: closer=%d reader=%d cgoMuWriter=%v drainDone=%v", st.closer, st.reader.pc, st.cgoMuWriter, st.drainDone),
					Schedule: sched,
				})
			case st.reader.pc == rdrWaitPark:
				recordFault(readerSafetyFault{
					Kind:     faultLostWakeup,
					Detail:   fmt.Sprintf("reader deadlocked in readPark (ringReady=%v overflow=%d overflowSeen=%d)", st.ringReady(), st.overflow, st.reader.overflowSeen),
					Schedule: sched,
				})
			default:
				recordFault(readerSafetyFault{
					Kind:     faultCloseDeadlock,
					Detail:   fmt.Sprintf("deadlock: reader=%d producersDone=%v", st.reader.pc, st.allProducersDone()),
					Schedule: sched,
				})
			}
		}
	}

	dfs(init, nil)
	return summary
}

func hasReaderFault(faults []readerSafetyFault, want readerFaultKind) bool {
	for _, f := range faults {
		if f.Kind == want {
			return true
		}
	}
	return false
}

// TestReaderModel_ContractedProtocolZeroFaults proves that the contracted
// ticketReader and Handle.Close / drainPipe protocols exhibit zero safety
// faults across 100% of explored interleavings.
func TestReaderModel_ContractedProtocolZeroFaults(t *testing.T) {
	cases := []readerModelConfig{
		{
			name:         "ring_wake_and_tokens_owed_2_producers",
			ringCapacity: 2,
			pipeBufCap:   32,
			readChunkMax: 8,
			producers:    [][]uint64{{1}, {2}},
		},
		{
			name:         "full_ring_overflow_and_pipe_buffer_compaction",
			ringCapacity: 2,
			pipeBufCap:   12, // smaller than 2 records -> forces fillMode compaction
			readChunkMax: 4,  // split 8-byte record across 2 reads
			producers:    [][]uint64{{1, 2}, {3}},
		},
		{
			name:                "concurrent_handle_close_and_drain_exit",
			ringCapacity:        2,
			pipeBufCap:          16,
			readChunkMax:        8,
			producers:           [][]uint64{{1}},
			enableClose:         true,
			pendingWaiters:      []uint64{1, 2},
			workerWaitsForDrain: true,
		},
	}

	for _, cfg := range cases {
		t.Run(cfg.name, func(t *testing.T) {
			res := exploreReaderSchedules(cfg, 100000)
			if res.CompletedSchedules == 0 {
				t.Fatalf("%s: vacuous exploration (0 completed schedules, explored=%d)", cfg.name, res.ExploredStates)
			}
			if len(res.Faults) != 0 {
				t.Fatalf("%s: contracted protocol exhibited faults: %+v", cfg.name, res.Faults)
			}
			t.Logf("%s: verified %d unique states, %d completed schedules, 0 faults",
				cfg.name, res.UniqueStates, res.CompletedSchedules)
		})
	}
}

// TestReaderModel_ConvictsBrokenTransitions is the negative half of the
// bidirectional proof: each test injects one broken transition into waiting,
// overflow, tokensOwed, or Close/drainPipe and asserts that the DFS explorer
// deterministically convicts the corresponding safety fault.
func TestReaderModel_ConvictsBrokenTransitions(t *testing.T) {
	cases := []struct {
		cfg       readerModelConfig
		wantFault readerFaultKind
	}{
		{
			cfg: readerModelConfig{
				name:                   "skip_waitRing_recheck_loses_wakeup",
				ringCapacity:           2,
				pipeBufCap:             16,
				readChunkMax:           8,
				producers:              [][]uint64{{1}},
				bugSkipWaitRingRecheck: true,
				// Keep pipe write end open after producer finishes by modeling
				// a live handle with no Close, or check step-level lost wakeup
				// when producer published before waiting=1 and reader parks anyway.
			},
			wantFault: faultLostWakeup,
		},
		{
			cfg: readerModelConfig{
				name:                           "skip_overflow_check_before_park_loses_wakeup",
				ringCapacity:                   2,
				pipeBufCap:                     16,
				readChunkMax:                   8,
				producers:                      [][]uint64{{1, 2}, {3}},
				bugSkipOverflowCheckBeforePark: true,
			},
			wantFault: faultLostWakeup,
		},
		{
			cfg: readerModelConfig{
				name:                         "skip_overflowSeen_increment_mismatches_overflow",
				ringCapacity:                 2,
				pipeBufCap:                   16,
				readChunkMax:                 8,
				producers:                    [][]uint64{{1, 2, 3}},
				bugSkipOverflowSeenIncrement: true,
			},
			wantFault: faultOverflowMismatch,
		},
		{
			cfg: readerModelConfig{
				name:                       "skip_tokensOwed_increment_leaks_wake_token",
				ringCapacity:               2,
				pipeBufCap:                 16,
				readChunkMax:               8,
				producers:                  [][]uint64{{1}},
				bugSkipTokensOwedIncrement: true,
			},
			wantFault: faultTokenLeak,
		},
		{
			cfg: readerModelConfig{
				name:                   "skip_tokensOwed_drain_leaks_wake_token",
				ringCapacity:           2,
				pipeBufCap:             16,
				readChunkMax:           8,
				producers:              [][]uint64{{1}},
				bugSkipTokensOwedDrain: true,
			},
			wantFault: faultTokenLeak,
		},
		{
			cfg: readerModelConfig{
				name:                "blocking_cgoMu_in_drainPipe_deadlocks_close",
				ringCapacity:        2,
				pipeBufCap:          16,
				readChunkMax:        8,
				producers:           [][]uint64{{1}},
				enableClose:         true,
				pendingWaiters:      []uint64{1},
				workerWaitsForDrain: true,
				bugBlockingEnterCgo: true,
			},
			wantFault: faultCloseDeadlock,
		},
		{
			cfg: readerModelConfig{
				name:                        "close_waits_for_drainDone_before_deadline_deadlocks",
				ringCapacity:                2,
				pipeBufCap:                  16,
				readChunkMax:                8,
				producers:                   [][]uint64{{1}},
				enableClose:                 true,
				pendingWaiters:              []uint64{1},
				bugCloseWaitsBeforeDeadline: true,
			},
			wantFault: faultCloseDeadlock,
		},
		{
			cfg: readerModelConfig{
				name:                         "drainPipe_exit_without_waking_pending_strands_waiter",
				ringCapacity:                 2,
				pipeBufCap:                   16,
				readChunkMax:                 8,
				producers:                    [][]uint64{},
				enableClose:                  true,
				pendingWaiters:               []uint64{42},
				bugDrainExitSkipsPendingWake: true,
			},
			wantFault: faultStrandedWaiter,
		},
	}

	// Deterministic ordering of witness output for debugging.
	for _, tc := range cases {
		t.Run(tc.cfg.name, func(t *testing.T) {
			res := exploreReaderSchedules(tc.cfg, 100000)
			if !hasReaderFault(res.Faults, tc.wantFault) {
				kinds := make([]string, 0, len(res.Faults))
				for _, f := range res.Faults {
					kinds = append(kinds, string(f.Kind))
				}
				sort.Strings(kinds)
				t.Fatalf("%s: expected fault %s, got %v (explored=%d, completed=%d)",
					tc.cfg.name, tc.wantFault, kinds, res.ExploredStates, res.CompletedSchedules)
			}
			for _, f := range res.Faults {
				if f.Kind == tc.wantFault {
					t.Logf("%s: convicted %s (%s) via schedule len=%d",
						tc.cfg.name, f.Kind, f.Detail, len(f.Schedule))
				}
			}
		})
	}
}
