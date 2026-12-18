package ringmodel

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// CallerAction selects the lifecycle script executed by a Caller actor in
// HandleModel.
type CallerAction uint8

const (
	// ActionSubmitAndWait submits a job and waits for completion (submit.go + wait.go).
	ActionSubmitAndWait CallerAction = iota
	// ActionSubmitAndCancel submits a job, starts Wait, then cancels via ctx.Done()
	// and abandons the ticket (wait.go:L329-L371).
	ActionSubmitAndCancel
	// ActionSubmitAndDiscard submits a job and immediately calls Discard (wait.go:L250-L268).
	ActionSubmitAndDiscard
	// ActionSubmitOnly submits a fire-and-forget job without waiting (submit.go:L276-L292).
	ActionSubmitOnly
)

// HandleConfig configures a small-step exploration of concurrent Handle
// lifecycle transitions (handle.go, submit.go, wait.go, tickets.go, drain.go).
type HandleConfig struct {
	// PoolSize is the handle's semaphore capacity (I4). Defaults to 1 if <= 0.
	PoolSize int
	// Callers defines the concurrent caller actors to run alongside Worker,
	// DrainPipe, and Close.
	Callers []CallerAction
	// NeedsTake causes worker completions to require ffi.Take + takeID buffer
	// management rather than inline delivery (drain.go:L105-L141).
	NeedsTake bool
	// RunClose enables the concurrent Close actor (handle.go:L276-L338).
	RunClose bool

	// Fault-injection mutations (all false for the contracted production protocol):

	// PrematureCloseBeforeCgoMu skips acquiring exclusive cgoMu.Lock() before
	// HandleClose frees s.ptr (violates handle.go:L300-L311).
	PrematureCloseBeforeCgoMu bool
	// CloseSkipDrainWake omits SetReadDeadline before waiting on <-drainDone
	// (violates handle.go:L320-L321).
	CloseSkipDrainWake bool
	// SubmitUnlockCgoBeforeSemTickets releases cgoMu.RUnlock() before inserting
	// the ticket into semTickets (violates submit.go:L276-L289; AGENTS.md pitfall).
	SubmitUnlockCgoBeforeSemTickets bool
	// AbandonReleasePermitEarly releases the semaphore permit when Wait cancels,
	// before the worker finishes (violates I4 / wait.go:L342-L346).
	AbandonReleasePermitEarly bool
	// DrainExitSkipPendingWake exits drainPipe without sending waiterErr to
	// pending waiters (violates drain.go:L56-L62).
	DrainExitSkipPendingWake bool
}

type callerPC uint8

const (
	cCheckClosed callerPC = iota
	cAcquireSem
	cEnterCgoSubmit
	cFFISubmit
	cRecordSemTicket
	cWaitClaim
	cWaitBlock
	cCancelFFI
	cCancelDetach
	cWaitConsumeTake
	cDiscard
	cDone
)

type callerState struct {
	action     CallerAction
	pc         callerPC
	ticket     uint64
	takeID     uint64
	holdingCgo bool
}

type workerPC uint8

const (
	wIdle workerPC = iota
	wRunning
)

type drainPC uint8

const (
	dRead drainPC = iota
	dEnterCgoTake
	dFFITake
	dDeliver
	dExit
	dDone
)

type closePC uint8

const (
	clSetClosed closePC = iota
	clLockCgo
	clHandleClose
	clWakeDrain
	clWaitDrain
	clDrainPermits
	clDone
)

type pendingEntry struct {
	delivered bool
	errClosed bool
}

type pipeCompletion struct {
	ticket    uint64
	needsTake bool
}

// HandleModel implements Model for concurrent Gusset Handle lifecycle transitions.
type HandleModel struct {
	cfg HandleConfig

	// Shared handleState fields (handle.go:L33-L99)
	semCount        int
	closed          bool
	drainExited     bool
	drainDone       bool
	ptrValid        bool
	cgoReaders      int
	cgoWriterLocked bool
	pipeDeadlineSet bool

	nextTicket uint64
	nextTakeID uint64

	pending    map[uint64]pendingEntry
	completed  map[uint64]bool
	semTickets map[uint64]bool
	abandoned  map[uint64]bool
	takeIDs    map[uint64]uint64
	liveTakes  map[uint64]bool

	rustQueue      []uint64
	completionPipe []pipeCompletion

	// Actor states
	callers []callerState

	workerPC     workerPC
	workerTicket uint64
	activeJobs   int

	drainPC      drainPC
	drainCur     pipeCompletion
	drainTakeID  uint64
	drainResErr  bool
	drainHoldCgo bool

	closePC closePC
}

// NewHandleModel constructs an initial HandleModel for exploration.
func NewHandleModel(cfg HandleConfig) *HandleModel {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = 1
	}
	callers := make([]callerState, len(cfg.Callers))
	for i, act := range cfg.Callers {
		callers[i] = callerState{action: act, pc: cCheckClosed}
	}
	clPC := clDone
	if cfg.RunClose {
		clPC = clSetClosed
	}
	return &HandleModel{
		cfg:        cfg,
		ptrValid:   true,
		nextTicket: 1,
		nextTakeID: 1,
		pending:    make(map[uint64]pendingEntry),
		completed:  make(map[uint64]bool),
		semTickets: make(map[uint64]bool),
		abandoned:  make(map[uint64]bool),
		takeIDs:    make(map[uint64]uint64),
		liveTakes:  make(map[uint64]bool),
		callers:    callers,
		workerPC:   wIdle,
		drainPC:    dRead,
		closePC:    clPC,
	}
}

func (m *HandleModel) workerID() int { return len(m.callers) }
func (m *HandleModel) drainID() int  { return len(m.callers) + 1 }
func (m *HandleModel) closeID() int  { return len(m.callers) + 2 }

func (m *HandleModel) NumActors() int {
	return len(m.callers) + 3 // callers + Worker + DrainPipe + Close
}

func (m *HandleModel) ActorName(id int) string {
	switch {
	case id < len(m.callers):
		return fmt.Sprintf("Caller%d", id)
	case id == m.workerID():
		return "Worker"
	case id == m.drainID():
		return "DrainPipe"
	default:
		return "Close"
	}
}

func (m *HandleModel) Clone() Model {
	cp := *m
	cp.callers = make([]callerState, len(m.callers))
	copy(cp.callers, m.callers)
	cp.rustQueue = make([]uint64, len(m.rustQueue))
	copy(cp.rustQueue, m.rustQueue)
	cp.completionPipe = make([]pipeCompletion, len(m.completionPipe))
	copy(cp.completionPipe, m.completionPipe)

	cp.pending = make(map[uint64]pendingEntry, len(m.pending))
	for k, v := range m.pending {
		cp.pending[k] = v
	}
	cp.completed = make(map[uint64]bool, len(m.completed))
	for k, v := range m.completed {
		cp.completed[k] = v
	}
	cp.semTickets = make(map[uint64]bool, len(m.semTickets))
	for k, v := range m.semTickets {
		cp.semTickets[k] = v
	}
	cp.abandoned = make(map[uint64]bool, len(m.abandoned))
	for k, v := range m.abandoned {
		cp.abandoned[k] = v
	}
	cp.takeIDs = make(map[uint64]uint64, len(m.takeIDs))
	for k, v := range m.takeIDs {
		cp.takeIDs[k] = v
	}
	cp.liveTakes = make(map[uint64]bool, len(m.liveTakes))
	for k, v := range m.liveTakes {
		cp.liveTakes[k] = v
	}
	return &cp
}

func writeSortedUint64Keys(b *strings.Builder, m map[uint64]bool) {
	if len(m) == 0 {
		return
	}
	keys := make([]uint64, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString(strconv.FormatUint(k, 10))
		b.WriteByte(',')
	}
}

func (m *HandleModel) CanonicalKey() string {
	var b strings.Builder
	b.Grow(192)
	fmt.Fprintf(&b, "s%d|c%v%v%v%v|cg%d%v|pd%v|nt%d,%d|w%d,%d,%d|d%d,%d,%d,%v,%v|cl%d",
		m.semCount, m.closed, m.drainExited, m.drainDone, m.ptrValid,
		m.cgoReaders, m.cgoWriterLocked, m.pipeDeadlineSet,
		m.nextTicket, m.nextTakeID,
		m.workerPC, m.workerTicket, m.activeJobs,
		m.drainPC, m.drainCur.ticket, m.drainTakeID, m.drainResErr, m.drainHoldCgo,
		m.closePC)

	b.WriteString("|rq:")
	for _, t := range m.rustQueue {
		b.WriteString(strconv.FormatUint(t, 10))
		b.WriteByte(',')
	}
	b.WriteString("|cp:")
	for _, pc := range m.completionPipe {
		b.WriteString(strconv.FormatUint(pc.ticket, 10))
		b.WriteByte(',')
	}
	b.WriteString("|p:")
	if len(m.pending) > 0 {
		keys := make([]uint64, 0, len(m.pending))
		for k := range m.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			pe := m.pending[k]
			fmt.Fprintf(&b, "%d:%v%v,", k, pe.delivered, pe.errClosed)
		}
	}
	b.WriteString("|cm:")
	writeSortedUint64Keys(&b, m.completed)
	b.WriteString("|st:")
	writeSortedUint64Keys(&b, m.semTickets)
	b.WriteString("|ab:")
	writeSortedUint64Keys(&b, m.abandoned)
	b.WriteString("|tk:")
	if len(m.takeIDs) > 0 {
		keys := make([]uint64, 0, len(m.takeIDs))
		for k := range m.takeIDs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%d=%d,", k, m.takeIDs[k])
		}
	}
	b.WriteString("|lt:")
	writeSortedUint64Keys(&b, m.liveTakes)
	for _, c := range m.callers {
		fmt.Fprintf(&b, "|C%d,%d,%d,%v", c.pc, c.ticket, c.takeID, c.holdingCgo)
	}
	return b.String()
}

func (m *HandleModel) Snapshot() string {
	return fmt.Sprintf("sem=%d/%d closed=%v ptr=%v cgoR=%d cgoW=%v q=%d pipe=%d pend=%d comp=%d semT=%d ab=%d liveTake=%d drainDone=%v",
		m.semCount, m.cfg.PoolSize, m.closed, m.ptrValid, m.cgoReaders, m.cgoWriterLocked,
		len(m.rustQueue), len(m.completionPipe), len(m.pending), len(m.completed),
		len(m.semTickets), len(m.abandoned), len(m.liveTakes), m.drainDone)
}

func (m *HandleModel) allCallersDone() bool {
	for _, c := range m.callers {
		if c.pc != cDone {
			return false
		}
	}
	return true
}

func (m *HandleModel) Done(id int) bool {
	switch {
	case id < len(m.callers):
		return m.callers[id].pc == cDone
	case id == m.workerID():
		return m.workerPC == wIdle && len(m.rustQueue) == 0 && (m.allCallersDone() || !m.ptrValid)
	case id == m.drainID():
		if m.cfg.RunClose {
			return m.drainPC == dDone
		}
		// Without Close, drainPipe is done once all callers & worker are done
		// and no completions remain in the pipe.
		return m.allCallersDone() && m.workerPC == wIdle && len(m.rustQueue) == 0 &&
			len(m.completionPipe) == 0 && m.drainPC == dRead
	default:
		return m.closePC == clDone
	}
}

func (m *HandleModel) Enabled(id int) bool {
	if m.Done(id) {
		return false
	}
	switch {
	case id < len(m.callers):
		c := &m.callers[id]
		switch c.pc {
		case cAcquireSem:
			return m.semCount < m.cfg.PoolSize || m.drainDone
		case cWaitBlock:
			pe, ok := m.pending[c.ticket]
			return ok && pe.delivered
		default:
			return true
		}
	case id == m.workerID():
		if m.workerPC == wRunning {
			return true
		}
		return len(m.rustQueue) > 0 && m.ptrValid
	case id == m.drainID():
		if m.drainPC == dRead {
			return len(m.completionPipe) > 0 || m.pipeDeadlineSet
		}
		return true
	default:
		switch m.closePC {
		case clLockCgo:
			if m.cfg.PrematureCloseBeforeCgoMu {
				return true
			}
			return m.cgoReaders == 0
		case clHandleClose:
			// Rust Handle::close joins running workers before freeing the pool.
			return m.workerPC == wIdle && len(m.rustQueue) == 0
		case clWaitDrain:
			return m.drainDone
		default:
			return true
		}
	}
}

// enterCgo mirrors handleState.enterCgo (handle.go:L361-L370).
func (m *HandleModel) enterCgo() bool {
	if m.closed || m.cgoWriterLocked || !m.ptrValid {
		return false
	}
	m.cgoReaders++
	return true
}

// collectLocked mirrors handleState.collectLocked (tickets.go:L68-L73).
func (m *HandleModel) collectLocked(ticket uint64) (uint64, []Fault) {
	delete(m.pending, ticket)
	takeID := m.takeIDs[ticket]
	delete(m.takeIDs, ticket)
	var faults []Fault
	if m.semTickets[ticket] {
		delete(m.semTickets, ticket)
		m.semCount--
		if m.semCount < 0 {
			faults = append(faults, Fault{
				Kind:   FaultPermitLeak,
				Detail: fmt.Sprintf("collectLocked(t=%d) drove semCount negative (%d)", ticket, m.semCount),
			})
		}
	}
	return takeID, faults
}

// discardTake mirrors handleState.discardTake (tickets.go:L76-L80).
func (m *HandleModel) discardTake(takeID uint64) {
	if takeID == 0 {
		return
	}
	if m.enterCgo() {
		delete(m.liveTakes, takeID)
		m.cgoReaders--
	}
}

// takeUnclaimedLocked mirrors handleState.takeUnclaimedLocked (tickets.go:L39-L49).
func (m *HandleModel) takeUnclaimedLocked() []uint64 {
	var ids []uint64
	for ticket := range m.completed {
		if id := m.takeIDs[ticket]; id != 0 {
			delete(m.takeIDs, ticket)
			ids = append(ids, id)
		}
	}
	clear(m.completed)
	return ids
}

func (m *HandleModel) Step(id int, _ bool) (string, []Fault) {
	switch {
	case id < len(m.callers):
		return m.stepCaller(id)
	case id == m.workerID():
		return m.stepWorker()
	case id == m.drainID():
		return m.stepDrain()
	default:
		return m.stepClose()
	}
}

func (m *HandleModel) stepCaller(id int) (string, []Fault) {
	c := &m.callers[id]
	switch c.pc {
	case cCheckClosed:
		// submit.go:L140-L142
		if m.closed || m.drainExited {
			c.pc = cDone
			return "Submit: closed/drainExited -> ErrClosed", nil
		}
		c.pc = cAcquireSem
		return "Submit: open check ok", nil

	case cAcquireSem:
		// submit.go:L203-L224
		if m.drainDone {
			c.pc = cDone
			return "Submit: <-drainDone -> ErrClosed", nil
		}
		m.semCount++
		var faults []Fault
		if m.semCount > m.cfg.PoolSize {
			faults = append(faults, Fault{
				Kind:   FaultPermitLeak,
				Detail: fmt.Sprintf("semCount=%d exceeded poolSize=%d", m.semCount, m.cfg.PoolSize),
			})
		}
		if m.closed || m.drainExited {
			m.semCount--
			c.pc = cDone
			return "Submit: acquired sem then saw closed -> release", faults
		}
		c.pc = cEnterCgoSubmit
		return fmt.Sprintf("Submit: acquired sem (%d/%d)", m.semCount, m.cfg.PoolSize), faults

	case cEnterCgoSubmit:
		// submit.go:L257-L260
		if !m.enterCgo() {
			m.semCount--
			c.pc = cDone
			return "Submit: enterCgo false -> release sem, ErrClosed", nil
		}
		c.holdingCgo = true
		c.pc = cFFISubmit
		return "Submit: enterCgo ok", nil

	case cFFISubmit:
		// submit.go:L266
		var faults []Fault
		if !m.ptrValid {
			faults = append(faults, Fault{
				Kind:   FaultUseAfterClose,
				Detail: "ffi.Submit executed after HandleClose cleared s.ptr",
			})
		}
		t := m.nextTicket
		m.nextTicket++
		c.ticket = t
		m.rustQueue = append(m.rustQueue, t)
		if m.cfg.SubmitUnlockCgoBeforeSemTickets {
			// Mutated: release cgoMu BEFORE inserting into semTickets!
			m.cgoReaders--
			c.holdingCgo = false
		}
		c.pc = cRecordSemTicket
		if m.cfg.SubmitUnlockCgoBeforeSemTickets {
			return fmt.Sprintf("Submit: ffi.Submit t=%d [EARLY cgoRUnlock]", t), faults
		}
		return fmt.Sprintf("Submit: ffi.Submit t=%d", t), faults

	case cRecordSemTicket:
		// submit.go:L276-L292
		t := c.ticket
		m.semTickets[t] = true
		if m.completed[t] {
			delete(m.semTickets, t)
			m.semCount--
		}
		if c.holdingCgo {
			m.cgoReaders--
			c.holdingCgo = false
		}
		switch c.action {
		case ActionSubmitOnly:
			c.pc = cDone
		case ActionSubmitAndDiscard:
			c.pc = cDiscard
		default:
			c.pc = cWaitClaim
		}
		return fmt.Sprintf("Submit: record semTickets[%d]", t), nil

	case cWaitClaim:
		// wait.go:L183-L226, L271-L286
		t := c.ticket
		if m.completed[t] {
			delete(m.completed, t)
			takeID, faults := m.collectLocked(t)
			c.takeID = takeID
			if takeID != 0 {
				c.pc = cWaitConsumeTake
			} else {
				c.pc = cDone
			}
			return fmt.Sprintf("Wait(t=%d): claimed completed (takeID=%d)", t, takeID), faults
		}
		if m.abandoned[t] || m.closed || m.drainExited || !m.semTickets[t] {
			c.pc = cDone
			return fmt.Sprintf("Wait(t=%d): refused (closed/unknown)", t), nil
		}
		if _, busy := m.pending[t]; busy {
			c.pc = cDone
			return fmt.Sprintf("Wait(t=%d): ErrTicketBusy", t), nil
		}
		m.pending[t] = pendingEntry{}
		if c.action == ActionSubmitAndCancel {
			c.pc = cCancelFFI
			return fmt.Sprintf("Wait(t=%d): registered pending -> ctx cancel", t), nil
		}
		c.pc = cWaitBlock
		return fmt.Sprintf("Wait(t=%d): registered pending", t), nil

	case cWaitBlock:
		// wait.go:L301-L320
		t := c.ticket
		pe := m.pending[t]
		takeID, faults := m.collectLocked(t)
		if pe.errClosed {
			m.discardTake(takeID)
			c.pc = cDone
			return fmt.Sprintf("Wait(t=%d): woke with errDrainClosed", t), faults
		}
		c.takeID = takeID
		if takeID != 0 {
			c.pc = cWaitConsumeTake
		} else {
			c.pc = cDone
		}
		return fmt.Sprintf("Wait(t=%d): received result (takeID=%d)", t, takeID), faults

	case cCancelFFI:
		// wait.go:L329-L332
		var faults []Fault
		if m.enterCgo() {
			if !m.ptrValid {
				faults = append(faults, Fault{
					Kind:   FaultUseAfterClose,
					Detail: "ffi.Cancel executed after HandleClose cleared s.ptr",
				})
			}
			m.cgoReaders--
		}
		c.pc = cCancelDetach
		return fmt.Sprintf("Wait(t=%d): ctx.Done -> ffi.Cancel", c.ticket), faults

	case cCancelDetach:
		// wait.go:L347-L371
		t := c.ticket
		if pe, ok := m.pending[t]; ok && pe.delivered {
			takeID, faults := m.collectLocked(t)
			m.discardTake(takeID)
			c.pc = cDone
			return fmt.Sprintf("Wait(t=%d): cancel raced delivery -> collected", t), faults
		}
		delete(m.pending, t)
		m.abandoned[t] = true
		var faults []Fault
		if m.cfg.AbandonReleasePermitEarly {
			// Mutated: release semaphore permit before worker finishes!
			if m.semTickets[t] {
				delete(m.semTickets, t)
				m.semCount--
			}
			if m.workerPC == wRunning && m.workerTicket == t {
				faults = append(faults, Fault{
					Kind:   FaultPermitLeak,
					Detail: fmt.Sprintf("Wait(t=%d) released permit early while worker is still running job %d (violates I4)", t, t),
				})
			}
		}
		c.pc = cDone
		return fmt.Sprintf("Wait(t=%d): abandoned ticket", t), faults

	case cWaitConsumeTake:
		// wait.go:L69-L85
		takeID := c.takeID
		c.takeID = 0
		var faults []Fault
		if !m.enterCgo() {
			c.pc = cDone
			return fmt.Sprintf("Wait(t=%d): take copy refused (closed)", c.ticket), nil
		}
		if !m.ptrValid {
			faults = append(faults, Fault{
				Kind:   FaultUseAfterClose,
				Detail: fmt.Sprintf("Wait copied take buffer %d after HandleClose cleared s.ptr", takeID),
			})
		}
		m.cgoReaders--
		m.discardTake(takeID)
		c.pc = cDone
		return fmt.Sprintf("Wait(t=%d): copied & freed takeID=%d", c.ticket, takeID), faults

	case cDiscard:
		// wait.go:L250-L268
		t := c.ticket
		if m.closed {
			c.pc = cDone
			return fmt.Sprintf("Discard(t=%d): ErrClosed", t), nil
		}
		if m.completed[t] {
			delete(m.completed, t)
			takeID, faults := m.collectLocked(t)
			m.discardTake(takeID)
			c.pc = cDone
			return fmt.Sprintf("Discard(t=%d): freed completed (takeID=%d)", t, takeID), faults
		}
		if !m.abandoned[t] && !m.drainExited && m.semTickets[t] {
			if _, busy := m.pending[t]; !busy {
				m.abandoned[t] = true
			}
		}
		c.pc = cDone
		return fmt.Sprintf("Discard(t=%d): marked abandoned", t), nil
	}

	return "caller noop", nil
}

func (m *HandleModel) stepWorker() (string, []Fault) {
	if m.workerPC == wIdle {
		t := m.rustQueue[0]
		m.rustQueue = m.rustQueue[1:]
		m.workerPC = wRunning
		m.workerTicket = t
		m.activeJobs++
		var faults []Fault
		if m.activeJobs > m.cfg.PoolSize {
			faults = append(faults, Fault{
				Kind:   FaultPermitLeak,
				Detail: fmt.Sprintf("activeJobs=%d exceeded poolSize=%d (I4 violated)", m.activeJobs, m.cfg.PoolSize),
			})
		}
		return fmt.Sprintf("worker start t=%d (active=%d)", t, m.activeJobs), faults
	}

	t := m.workerTicket
	m.workerTicket = 0
	m.workerPC = wIdle
	m.activeJobs--
	m.completionPipe = append(m.completionPipe, pipeCompletion{
		ticket:    t,
		needsTake: m.cfg.NeedsTake,
	})
	return fmt.Sprintf("worker complete t=%d -> pipe", t), nil
}

func (m *HandleModel) stepDrain() (string, []Fault) {
	switch m.drainPC {
	case dRead:
		// drain.go:L41-L46 & handle.go:L320: SetReadDeadline(now) ends the
		// reader even if unread completions remain in the pipe.
		if m.pipeDeadlineSet {
			m.drainPC = dExit
			return "drain read deadline -> exit", nil
		}
		if len(m.completionPipe) > 0 {
			rec := m.completionPipe[0]
			m.completionPipe = m.completionPipe[1:]
			m.drainCur = rec
			m.drainTakeID = 0
			m.drainResErr = false
			if rec.needsTake {
				m.drainPC = dEnterCgoTake
			} else {
				m.drainPC = dDeliver
			}
			return fmt.Sprintf("drain read t=%d (needsTake=%v)", rec.ticket, rec.needsTake), nil
		}
		m.drainPC = dExit
		return "drain read deadline -> exit", nil

	case dEnterCgoTake:
		// drain.go:L105-L108
		if !m.enterCgo() {
			m.drainResErr = true
			m.drainTakeID = 0
			m.drainPC = dDeliver
			return fmt.Sprintf("drain enterCgo false (t=%d) -> errDrainClosed", m.drainCur.ticket), nil
		}
		m.drainHoldCgo = true
		m.drainPC = dFFITake
		return fmt.Sprintf("drain enterCgo ok (t=%d)", m.drainCur.ticket), nil

	case dFFITake:
		// drain.go:L111-L139
		var faults []Fault
		if !m.ptrValid {
			faults = append(faults, Fault{
				Kind:   FaultUseAfterClose,
				Detail: fmt.Sprintf("drainPipe ffi.Take(t=%d) executed after HandleClose cleared s.ptr", m.drainCur.ticket),
			})
		}
		id := m.nextTakeID
		m.nextTakeID++
		m.drainTakeID = id
		m.liveTakes[id] = true
		m.cgoReaders--
		m.drainHoldCgo = false
		m.drainPC = dDeliver
		return fmt.Sprintf("drain ffi.Take(t=%d) -> takeID=%d", m.drainCur.ticket, id), faults

	case dDeliver:
		// drain.go:L187-L244
		t := m.drainCur.ticket
		takeID := m.drainTakeID
		errClosed := m.drainResErr
		m.drainCur = pipeCompletion{}
		m.drainTakeID = 0
		m.drainResErr = false
		m.drainPC = dRead

		var faults []Fault
		if m.abandoned[t] {
			delete(m.abandoned, t)
			if m.semTickets[t] {
				delete(m.semTickets, t)
				m.semCount--
				if m.semCount < 0 {
					faults = append(faults, Fault{
						Kind:   FaultPermitLeak,
						Detail: fmt.Sprintf("deliver abandoned t=%d drove semCount negative (%d)", t, m.semCount),
					})
				}
			}
			m.discardTake(takeID)
			return fmt.Sprintf("deliver(t=%d): abandoned -> discarded", t), faults
		}
		if takeID != 0 {
			m.takeIDs[t] = takeID
		}
		if pe, ok := m.pending[t]; ok && !pe.delivered {
			m.pending[t] = pendingEntry{delivered: true, errClosed: errClosed}
			return fmt.Sprintf("deliver(t=%d): sent to pending waiter", t), faults
		}
		m.completed[t] = true
		if m.semTickets[t] {
			delete(m.semTickets, t)
			m.semCount--
			if m.semCount < 0 {
				faults = append(faults, Fault{
					Kind:   FaultPermitLeak,
					Detail: fmt.Sprintf("deliver completed t=%d drove semCount negative (%d)", t, m.semCount),
				})
			}
		}
		return fmt.Sprintf("deliver(t=%d): stored in completed", t), faults

	case dExit:
		// drain.go:L46-L83
		if !m.cfg.DrainExitSkipPendingWake {
			for t, pe := range m.pending {
				if !pe.delivered {
					m.pending[t] = pendingEntry{delivered: true, errClosed: true}
				}
			}
		}
		if !m.closed {
			toFree := m.takeUnclaimedLocked()
			for _, id := range toFree {
				m.discardTake(id)
			}
		}
		m.drainExited = true
		clear(m.abandoned)
		m.drainDone = true
		m.drainPC = dDone
		if m.cfg.DrainExitSkipPendingWake {
			return "drain exit [SKIP PENDING WAKE]", nil
		}
		return "drain exit -> woke pending, closed drainDone", nil
	}
	return "drain noop", nil
}

func (m *HandleModel) stepClose() (string, []Fault) {
	switch m.closePC {
	case clSetClosed:
		// handle.go:L277
		m.closed = true
		m.closePC = clLockCgo
		return "Close: closed.Swap(true)", nil

	case clLockCgo:
		// handle.go:L300
		if !m.cfg.PrematureCloseBeforeCgoMu {
			m.cgoWriterLocked = true
		}
		m.closePC = clHandleClose
		if m.cfg.PrematureCloseBeforeCgoMu {
			return "Close: [SKIP cgoMu.Lock]", nil
		}
		return "Close: cgoMu.Lock acquired", nil

	case clHandleClose:
		// handle.go:L301-L311
		var faults []Fault
		if m.cgoReaders > 0 {
			faults = append(faults, Fault{
				Kind:   FaultUseAfterClose,
				Detail: fmt.Sprintf("HandleClose ran while %d cgo reader(s) were active", m.cgoReaders),
			})
		}
		toFree := m.takeUnclaimedLocked()
		for _, id := range toFree {
			delete(m.liveTakes, id)
		}
		// Rust Handle::close frees the pool and all remaining Rust-owned buffers.
		clear(m.liveTakes)
		m.ptrValid = false
		m.cgoWriterLocked = false
		m.closePC = clWakeDrain
		return "Close: ffi.HandleClose (ptr=nil)", faults

	case clWakeDrain:
		// handle.go:L320
		if !m.cfg.CloseSkipDrainWake {
			m.pipeDeadlineSet = true
		}
		m.closePC = clWaitDrain
		if m.cfg.CloseSkipDrainWake {
			return "Close: [SKIP SetReadDeadline]", nil
		}
		return "Close: pipe.SetReadDeadline(now)", nil

	case clWaitDrain:
		// handle.go:L321
		m.closePC = clDrainPermits
		return "Close: <-drainDone", nil

	case clDrainPermits:
		// handle.go:L328-L335
		_ = m.takeUnclaimedLocked()
		clear(m.abandoned)
		var faults []Fault
		for t := range m.semTickets {
			delete(m.semTickets, t)
			m.semCount--
			if m.semCount < 0 {
				faults = append(faults, Fault{
					Kind:   FaultPermitLeak,
					Detail: fmt.Sprintf("Close permit drain for t=%d drove semCount negative (%d)", t, m.semCount),
				})
			}
		}
		m.closePC = clDone
		return "Close: drained semTickets -> done", faults
	}
	return "close noop", nil
}

func (m *HandleModel) CheckTerminal(allDone bool) []Fault {
	if !allDone {
		// Check for orphaned waiters blocked on pending after drainPipe exited.
		for i, c := range m.callers {
			if c.pc == cWaitBlock {
				return []Fault{{
					Kind:   FaultOrphanedWaiter,
					Detail: fmt.Sprintf("Caller%d orphaned in Wait(t=%d) after drainPipe exited (drainDone=%v)", i, c.ticket, m.drainDone),
				}}
			}
		}
		return []Fault{{
			Kind:   FaultDeadlock,
			Detail: fmt.Sprintf("handle lifecycle deadlocked (%s)", m.Snapshot()),
		}}
	}

	var faults []Fault
	if m.semCount != 0 || len(m.semTickets) != 0 {
		faults = append(faults, Fault{
			Kind:   FaultPermitLeak,
			Detail: fmt.Sprintf("terminated with leaked semaphore state: semCount=%d semTickets=%d", m.semCount, len(m.semTickets)),
		})
	}
	if len(m.pending) != 0 {
		faults = append(faults, Fault{
			Kind:   FaultOrphanedWaiter,
			Detail: fmt.Sprintf("terminated with %d pending waiter(s) still registered", len(m.pending)),
		})
	}
	if len(m.liveTakes) != 0 {
		faults = append(faults, Fault{
			Kind:   FaultTakeBufferLeak,
			Detail: fmt.Sprintf("terminated with %d unfreed take buffer(s)", len(m.liveTakes)),
		})
	}
	return faults
}
