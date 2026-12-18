// Package formal implements a zero-dependency pure-Go reference state machine
// and differential oracle for Gusset's in-process (specs/001) and
// out-of-process (specs/002) runtime contracts.
//
// It encodes handle lifecycle transitions, bounded pool permits (I4), panic
// poisoning (I2), Rust buffer ownership accounting (I1), ticket retirement,
// and worker generation retirement without cgo or external toolchains.
package formal

import (
	"fmt"
	"slices"
)

// Contract constants shared with specs/001 and specs/002.
const (
	MaxPoolSize    = 1024
	MaxInlineInput = 4096
	MaxBufferBytes = 1 << 30 // 1 GiB
)

// ErrorClass is the normalized contract error class compared between the pure-Go
// reference model and live backends (*gusset.Handle and *isolate.Proc).
type ErrorClass int

const (
	ErrOK ErrorClass = iota
	ErrGeneric
	ErrPanic
	ErrPoisoned
	ErrBadArg
	ErrInputTooLarge
	ErrUnknownTicket
	ErrTicketBusy
	ErrClosed
	ErrCanceled
	ErrUnsupported
)

func (c ErrorClass) String() string {
	switch c {
	case ErrOK:
		return "OK"
	case ErrGeneric:
		return "ErrGeneric"
	case ErrPanic:
		return "ErrPanic"
	case ErrPoisoned:
		return "ErrPoisoned"
	case ErrBadArg:
		return "ErrBadArg"
	case ErrInputTooLarge:
		return "ErrInputTooLarge"
	case ErrUnknownTicket:
		return "ErrUnknownTicket"
	case ErrTicketBusy:
		return "ErrTicketBusy"
	case ErrClosed:
		return "ErrClosed"
	case ErrCanceled:
		return "ErrCanceled"
	case ErrUnsupported:
		return "ErrUnsupported"
	default:
		return fmt.Sprintf("ErrorClass(%d)", int(c))
	}
}

// Outcome is the predicted result of a submitted job.
type Outcome struct {
	Class ErrorClass
	Data  []byte
}

// TicketStatus tracks whether a live ticket is still executing or has stored a result.
type TicketStatus int

const (
	TicketRunning TicketStatus = iota
	TicketCompleted
)

// TicketEntry holds the model state of one uncollected ticket.
type TicketEntry struct {
	ID      uint64
	Status  TicketStatus
	Outcome Outcome
}

// Model is the pure-Go operational semantics of a Gusset Handle / isolate.Proc.
type Model struct {
	PoolSize   int
	Closed     bool
	Poisoned   bool
	WorkerDead bool
	Generation uint64

	HeldPermits      int
	LiveTickets      map[uint64]*TicketEntry
	AbandonedRunning map[uint64]struct{}
	SpentTickets     map[uint64]struct{}

	LiveBuffers map[uint64]int64
	LiveBytes   int64

	nextTicket uint64
	nextBuffer uint64
}

// NewModel creates a fresh open handle model with the given pool size.
func NewModel(poolSize int) (*Model, ErrorClass) {
	if poolSize < 1 || poolSize > MaxPoolSize {
		return nil, ErrBadArg
	}
	return &Model{
		PoolSize:         poolSize,
		Generation:       1,
		LiveTickets:      make(map[uint64]*TicketEntry),
		AbandonedRunning: make(map[uint64]struct{}),
		SpentTickets:     make(map[uint64]struct{}),
		LiveBuffers:      make(map[uint64]int64),
	}, ErrOK
}

// RunningCount returns the number of tickets still executing on workers
// (both live-running and abandoned-running).
func (m *Model) RunningCount() int {
	n := len(m.AbandonedRunning)
	for _, t := range m.LiveTickets {
		if t.Status == TicketRunning {
			n++
		}
	}
	return n
}

// CanAcceptWork reports whether a valid Submit can acquire a permit without blocking.
func (m *Model) CanAcceptWork() bool {
	return !m.Closed && !m.Poisoned && m.HeldPermits < m.PoolSize
}

// PredictSubmit returns the error class for a Submit call before acquiring a permit.
// Precedence matches submit.go and internal/isolate/proc.go:
// Closed > Poisoned > InputTooLarge > Canceled > OK.
func (m *Model) PredictSubmit(inputLen int, ctxCanceled bool) ErrorClass {
	if m.Closed {
		return ErrClosed
	}
	if m.Poisoned {
		return ErrPoisoned
	}
	if inputLen > MaxInlineInput {
		return ErrInputTooLarge
	}
	if ctxCanceled {
		return ErrCanceled
	}
	return ErrOK
}

// Submit allocates a model-generated ticket ID and transitions the model.
func (m *Model) Submit(inputLen int, outcome Outcome, ctxCanceled bool) (uint64, ErrorClass) {
	if cls := m.PredictSubmit(inputLen, ctxCanceled); cls != ErrOK {
		return 0, cls
	}
	if m.HeldPermits >= m.PoolSize {
		return 0, ErrCanceled
	}
	m.nextTicket++
	id := m.nextTicket
	if err := m.RecordSubmitted(id, outcome); err != nil {
		return 0, ErrGeneric
	}
	return id, ErrOK
}

// RecordSubmitted records a live ticket ID issued by an actual runtime backend.
// Returns an error if the ticket ID violates uniqueness or I4 permit bounds.
func (m *Model) RecordSubmitted(ticketID uint64, outcome Outcome) error {
	if m.Closed {
		return fmt.Errorf("model violation: submitted ticket %d on closed handle", ticketID)
	}
	if m.Poisoned {
		return fmt.Errorf("model violation: submitted ticket %d on poisoned handle (I2)", ticketID)
	}
	if ticketID == 0 {
		return fmt.Errorf("model violation: zero ticket id issued")
	}
	if _, ok := m.LiveTickets[ticketID]; ok {
		return fmt.Errorf("model violation: duplicate live ticket %d", ticketID)
	}
	if _, ok := m.AbandonedRunning[ticketID]; ok {
		return fmt.Errorf("model violation: ticket %d collides with abandoned running ticket", ticketID)
	}
	if _, ok := m.SpentTickets[ticketID]; ok {
		return fmt.Errorf("model violation: ticket %d reuses a spent ticket id", ticketID)
	}
	if m.HeldPermits >= m.PoolSize {
		return fmt.Errorf("model violation: held permits %d reached pool size %d (I4)", m.HeldPermits, m.PoolSize)
	}
	m.HeldPermits++
	m.LiveTickets[ticketID] = &TicketEntry{
		ID:      ticketID,
		Status:  TicketRunning,
		Outcome: Outcome{Class: outcome.Class, Data: slices.Clone(outcome.Data)},
	}
	return nil
}

// Complete models a worker finishing execution of ticketID, releasing its pool
// permit (I4) and latching poison if the job panicked (I2).
func (m *Model) Complete(ticketID uint64) error {
	if m.Closed {
		return nil
	}
	if _, abandoned := m.AbandonedRunning[ticketID]; abandoned {
		delete(m.AbandonedRunning, ticketID)
		m.HeldPermits--
		return nil
	}
	t, ok := m.LiveTickets[ticketID]
	if !ok {
		return fmt.Errorf("model: Complete on unknown ticket %d", ticketID)
	}
	if t.Status == TicketCompleted {
		return nil
	}
	t.Status = TicketCompleted
	m.HeldPermits--
	if t.Outcome.Class == ErrPanic {
		m.Poisoned = true
	}
	return nil
}

// Wait models Handle.Wait / Proc.Wait on ticketID.
func (m *Model) Wait(ticketID uint64) (Outcome, ErrorClass) {
	if m.Closed {
		return Outcome{Class: ErrClosed}, ErrClosed
	}
	if t, ok := m.LiveTickets[ticketID]; ok {
		if t.Status == TicketRunning {
			_ = m.Complete(ticketID)
		}
		out := t.Outcome
		delete(m.LiveTickets, ticketID)
		m.SpentTickets[ticketID] = struct{}{}
		return out, out.Class
	}
	if m.WorkerDead {
		return Outcome{Class: ErrPoisoned}, ErrPoisoned
	}
	return Outcome{Class: ErrUnknownTicket}, ErrUnknownTicket
}

// Cancel models Wait with an already-cancelled context.
// If completedBeforeCancel is true (the worker finished before cancellation took effect),
// the completed result wins; otherwise a running ticket is abandoned and retired.
func (m *Model) Cancel(ticketID uint64, completedBeforeCancel bool) (Outcome, ErrorClass) {
	if m.Closed {
		return Outcome{Class: ErrClosed}, ErrClosed
	}
	if t, ok := m.LiveTickets[ticketID]; ok {
		if t.Status == TicketCompleted || completedBeforeCancel {
			if t.Status == TicketRunning {
				_ = m.Complete(ticketID)
			}
			out := t.Outcome
			delete(m.LiveTickets, ticketID)
			m.SpentTickets[ticketID] = struct{}{}
			return out, out.Class
		}
		delete(m.LiveTickets, ticketID)
		m.AbandonedRunning[ticketID] = struct{}{}
		m.SpentTickets[ticketID] = struct{}{}
		return Outcome{Class: ErrCanceled}, ErrCanceled
	}
	if m.WorkerDead {
		return Outcome{Class: ErrPoisoned}, ErrPoisoned
	}
	return Outcome{Class: ErrUnknownTicket}, ErrUnknownTicket
}

// Discard models Handle.Discard / Proc.Discard on ticketID.
func (m *Model) Discard(ticketID uint64) ErrorClass {
	if m.Closed {
		return ErrClosed
	}
	if t, ok := m.LiveTickets[ticketID]; ok {
		delete(m.LiveTickets, ticketID)
		m.SpentTickets[ticketID] = struct{}{}
		if t.Status == TicketRunning {
			m.AbandonedRunning[ticketID] = struct{}{}
		}
		return ErrOK
	}
	return ErrUnknownTicket
}

// DrainAbandoned completes all abandoned-running tickets, returning their permits (I4).
func (m *Model) DrainAbandoned() {
	for id := range m.AbandonedRunning {
		delete(m.AbandonedRunning, id)
		m.HeldPermits--
	}
}

// PredictNewBuffer returns the expected ErrorClass for NewBuffer(size).
func (m *Model) PredictNewBuffer(size int64) ErrorClass {
	if m.Closed {
		return ErrClosed
	}
	if m.Poisoned {
		return ErrPoisoned
	}
	if size <= 0 || size > MaxBufferBytes {
		return ErrBadArg
	}
	return ErrOK
}

// NewBuffer allocates a model-tracked Rust buffer (I1).
func (m *Model) NewBuffer(size int64) (uint64, ErrorClass) {
	if cls := m.PredictNewBuffer(size); cls != ErrOK {
		return 0, cls
	}
	m.nextBuffer++
	id := m.nextBuffer
	m.LiveBuffers[id] = size
	m.LiveBytes += size
	return id, ErrOK
}

// RecordBuffer records a live buffer ID allocated by the runtime backend (I1).
func (m *Model) RecordBuffer(bufID uint64, size int64) error {
	if m.Closed {
		return fmt.Errorf("model violation: buffer %d allocated on closed handle", bufID)
	}
	if m.Poisoned {
		return fmt.Errorf("model violation: buffer %d allocated on poisoned handle (I2)", bufID)
	}
	if size <= 0 || size > MaxBufferBytes {
		return fmt.Errorf("model violation: buffer %d allocated with invalid size %d", bufID, size)
	}
	if _, dup := m.LiveBuffers[bufID]; dup {
		return fmt.Errorf("model violation: duplicate live buffer id %d", bufID)
	}
	m.LiveBuffers[bufID] = size
	m.LiveBytes += size
	return nil
}

// FreeBuffer frees a Rust-owned buffer idempotently (I1).
func (m *Model) FreeBuffer(bufID uint64) ErrorClass {
	if size, ok := m.LiveBuffers[bufID]; ok {
		delete(m.LiveBuffers, bufID)
		m.LiveBytes -= size
	}
	return ErrOK
}

// RetireGeneration models specs/002 worker death / generation retirement:
// the generation becomes dead and poisoned, in-flight running tickets fail with
// ErrPoisoned and release their permits, while already-completed uncollected
// results stay available for Wait until Close.
func (m *Model) RetireGeneration() {
	if m.Closed {
		return
	}
	m.WorkerDead = true
	m.Poisoned = true
	m.Generation++
	for id, t := range m.LiveTickets {
		if t.Status == TicketRunning {
			delete(m.LiveTickets, id)
			m.SpentTickets[id] = struct{}{}
			m.HeldPermits--
		}
	}
	for id := range m.AbandonedRunning {
		delete(m.AbandonedRunning, id)
		m.HeldPermits--
	}
}

// Close models Handle.Close / Proc.Close (idempotent).
// Drops uncollected results, drains permits, and frees all handle-owned buffers (I1, I4).
func (m *Model) Close() ErrorClass {
	if m.Closed {
		return ErrOK
	}
	m.Closed = true
	for id := range m.LiveTickets {
		delete(m.LiveTickets, id)
		m.SpentTickets[id] = struct{}{}
	}
	clear(m.AbandonedRunning)
	m.HeldPermits = 0
	clear(m.LiveBuffers)
	m.LiveBytes = 0
	return ErrOK
}

// CheckInvariants verifies I1, I2, I4, ticket disjointness, and closed-state cleanup.
func (m *Model) CheckInvariants() error {
	if m.PoolSize < 1 || m.PoolSize > MaxPoolSize {
		return fmt.Errorf("I4: invalid pool size %d", m.PoolSize)
	}
	if m.HeldPermits < 0 || m.HeldPermits > m.PoolSize {
		return fmt.Errorf("I4: held permits %d outside [0, %d]", m.HeldPermits, m.PoolSize)
	}
	running := m.RunningCount()
	if m.HeldPermits != running {
		return fmt.Errorf("I4: held permits %d != running tickets %d", m.HeldPermits, running)
	}
	if m.WorkerDead && !m.Poisoned {
		return fmt.Errorf("I2/002: dead worker generation must be poisoned")
	}
	var sumBytes int64
	for id, sz := range m.LiveBuffers {
		if sz <= 0 || sz > MaxBufferBytes {
			return fmt.Errorf("I1: live buffer %d has invalid size %d", id, sz)
		}
		sumBytes += sz
	}
	if m.LiveBytes != sumBytes || m.LiveBytes < 0 {
		return fmt.Errorf("I1: live bytes %d != sum of live buffers %d", m.LiveBytes, sumBytes)
	}
	for id := range m.LiveTickets {
		if _, spent := m.SpentTickets[id]; spent {
			return fmt.Errorf("ticket %d is both live and spent", id)
		}
		if _, ab := m.AbandonedRunning[id]; ab {
			return fmt.Errorf("ticket %d is both live and abandoned-running", id)
		}
	}
	if m.Closed {
		if m.HeldPermits != 0 || len(m.LiveTickets) != 0 || len(m.AbandonedRunning) != 0 || m.LiveBytes != 0 {
			return fmt.Errorf("closed handle retains state: permits=%d live=%d abandoned=%d liveBytes=%d",
				m.HeldPermits, len(m.LiveTickets), len(m.AbandonedRunning), m.LiveBytes)
		}
	}
	return nil
}
