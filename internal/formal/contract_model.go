// Package formal implements a self-contained, zero-dependency pure-Go
// executable reference model of Gusset's documented runtime contracts:
//   - In-process handle lifecycle, pool permit bounds (I4), panic poisoning (I2),
//     buffer allocator ownership and budget accounting (I1), and closed-handle
//     finality (specs/001-in-process-runtime-contract/data-model.md).
//   - Out-of-process isolated worker handshake, frame bounds, poison-on-death,
//     stored-result survival, and supervisor generation retirement within a
//     restart policy (specs/002-out-of-process-isolation/data-model.md).
//
// This package intentionally has no cgo dependency so it executes cleanly on
// every platform and under GOEXPERIMENT=simd as part of standard `go test ./...`.
package formal

import (
	"fmt"
	"time"
)

// Contract constants mirroring specs/001 and specs/002.
const (
	MaxPoolSize      = 1024
	MaxInlineInput   = 4096
	MaxBufferBytes   = 1 << 30 // 1 GiB
	ProtocolVersion  = 1
	MaxRequestFrame  = 64 << 10
	MaxResponseFrame = MaxBufferBytes/3*4 + 64<<10
)

// StatusCode mirrors the C ABI status codes in internal/ffi/gusset.h and
// specs/001-in-process-runtime-contract/data-model.md.
type StatusCode int

const (
	FFIOK       StatusCode = 0
	FFIErr      StatusCode = 1
	FFIPanic    StatusCode = 2
	FFIPoisoned StatusCode = 3
	FFIBadArg   StatusCode = 4
)

// String returns the canonical C ABI status code name.
func (s StatusCode) String() string {
	switch s {
	case FFIOK:
		return "FFI_OK"
	case FFIErr:
		return "FFI_ERR"
	case FFIPanic:
		return "FFI_PANIC"
	case FFIPoisoned:
		return "FFI_POISONED"
	case FFIBadArg:
		return "FFI_BAD_ARG"
	default:
		return fmt.Sprintf("FFI_UNKNOWN(%d)", int(s))
	}
}

// Regime selects whether the model enforces Gusset's full runtime contract
// (RegimeContracted) or omits boundary guards (RegimeUnchecked) to demonstrate
// concrete invariant violations on witness traces.
type Regime int

const (
	RegimeContracted Regime = iota
	RegimeUnchecked
)

// InvariantKind identifies which documented invariant (I1–I6) or isolation
// contract rule was violated.
type InvariantKind string

const (
	InvI1CrossAllocatorFree InvariantKind = "I1_CrossAllocatorFree"
	InvI1UseAfterFree       InvariantKind = "I1_UseAfterFree"
	InvI1BufferAliasing     InvariantKind = "I1_BufferAliasing"
	InvI1BudgetExceeded     InvariantKind = "I1_BudgetExceeded"
	InvI2PoisonBypassed     InvariantKind = "I2_PoisonBypassed"
	InvI4PermitOverflow     InvariantKind = "I4_PermitOverflow"
	InvI4PermitUnderflow    InvariantKind = "I4_PermitUnderflow"
	InvClosedHandleUsed     InvariantKind = "ClosedHandleUsed"
	InvIsolateProtocol      InvariantKind = "IsolateProtocolViolation"
	InvIsolateRetiredReuse  InvariantKind = "IsolateRetiredGenerationReuse"
	InvIsolateBudgetBypass  InvariantKind = "IsolateRestartBudgetBypass"
	InvIsolateStoredLost    InvariantKind = "IsolateStoredResultLost"
)

// InvariantViolation records a concrete invariant failure observed at a step.
type InvariantViolation struct {
	Step      int
	Invariant InvariantKind
	Detail    string
}

func (v InvariantViolation) Error() string {
	return fmt.Sprintf("step %d [%s]: %s", v.Step, v.Invariant, v.Detail)
}

// =============================================================================
// Part 1: In-Process Handle & Buffer Lifecycle Model (specs/001)
// =============================================================================

// HandleState represents the three lifecycle states of a Gusset Handle.
type HandleState int

const (
	HandleOpen HandleState = iota
	HandlePoisoned
	HandleClosed
)

// String returns the human-readable handle state name.
func (s HandleState) String() string {
	switch s {
	case HandleOpen:
		return "Open"
	case HandlePoisoned:
		return "Poisoned"
	case HandleClosed:
		return "Closed"
	default:
		return "Unknown"
	}
}

// Allocator identifies which side allocated a Buffer (I1 / R4).
type Allocator int

const (
	AllocRust Allocator = iota
	AllocGo
)

// BufferRecord models a Rust- or Go-owned buffer tracked by the handle.
type BufferRecord struct {
	ID         uint64
	Owner      Allocator
	Size       int64
	CallerHeld bool
	Freed      bool
	Budgeted   int64
}

// TicketPhase tracks the lifecycle of one submitted ticket.
type TicketPhase int

const (
	TicketInFlight TicketPhase = iota
	TicketCompleted
	TicketCollected
)

// TicketRecord models a single submitted job ticket.
type TicketRecord struct {
	ID         uint64
	Phase      TicketPhase
	HasWaiter  bool
	ResultCode StatusCode
	HasPermit  bool
}

// HandleModel is the executable state machine for specs/001.
type HandleModel struct {
	Regime       Regime
	State        HandleState
	PoolSize     int
	InFlight     int
	BufferBudget int64
	LiveBufBytes int64

	NextTicket uint64
	NextBufID  uint64
	Tickets    map[uint64]*TicketRecord
	Buffers    map[uint64]*BufferRecord

	StepCount  int
	Violations []InvariantViolation
}

// NewHandleModel opens a modeled Handle with the given pool size and optional
// buffer budget (0 = unlimited).
func NewHandleModel(poolSize int, bufferBudget int64, regime Regime) (*HandleModel, StatusCode, error) {
	if poolSize < 1 || poolSize > MaxPoolSize {
		return nil, FFIBadArg, fmt.Errorf("pool size %d outside 1..%d", poolSize, MaxPoolSize)
	}
	if bufferBudget < 0 {
		return nil, FFIBadArg, fmt.Errorf("buffer budget %d must not be negative", bufferBudget)
	}
	return &HandleModel{
		Regime:       regime,
		State:        HandleOpen,
		PoolSize:     poolSize,
		BufferBudget: bufferBudget,
		NextTicket:   1,
		NextBufID:    1,
		Tickets:      map[uint64]*TicketRecord{},
		Buffers:      map[uint64]*BufferRecord{},
	}, FFIOK, nil
}

func (m *HandleModel) recordViolation(inv InvariantKind, format string, args ...any) {
	m.Violations = append(m.Violations, InvariantViolation{
		Step:      m.StepCount,
		Invariant: inv,
		Detail:    fmt.Sprintf(format, args...),
	})
}

// CheckInvariants verifies global invariants I1, I2, and I4 on the current state.
func (m *HandleModel) CheckInvariants() []InvariantViolation {
	var out []InvariantViolation
	if m.InFlight < 0 {
		out = append(out, InvariantViolation{
			Step:      m.StepCount,
			Invariant: InvI4PermitUnderflow,
			Detail:    fmt.Sprintf("in-flight permits went negative (%d)", m.InFlight),
		})
	}
	if m.InFlight > m.PoolSize {
		out = append(out, InvariantViolation{
			Step:      m.StepCount,
			Invariant: InvI4PermitOverflow,
			Detail:    fmt.Sprintf("in-flight permits %d exceed pool size %d", m.InFlight, m.PoolSize),
		})
	}
	if m.BufferBudget > 0 && m.LiveBufBytes > m.BufferBudget {
		out = append(out, InvariantViolation{
			Step:      m.StepCount,
			Invariant: InvI1BudgetExceeded,
			Detail:    fmt.Sprintf("live buffer bytes %d exceed budget %d", m.LiveBufBytes, m.BufferBudget),
		})
	}
	var sumBudgeted int64
	for _, b := range m.Buffers {
		if !b.Freed {
			sumBudgeted += b.Budgeted
		}
	}
	if sumBudgeted != m.LiveBufBytes {
		out = append(out, InvariantViolation{
			Step:      m.StepCount,
			Invariant: InvI1BudgetExceeded,
			Detail:    fmt.Sprintf("live buffer bytes accounting drift: tracked=%d sum=%d", m.LiveBufBytes, sumBudgeted),
		})
	}
	return append(out, m.Violations...)
}

// SubmitInline models gusset_submit with an inline byte slice of length inputLen.
func (m *HandleModel) SubmitInline(inputLen int) (uint64, StatusCode, error) {
	m.StepCount++
	if m.State == HandleClosed {
		if m.Regime == RegimeContracted {
			return 0, FFIErr, fmt.Errorf("gusset: handle closed")
		}
		m.recordViolation(InvClosedHandleUsed, "SubmitInline executed on closed handle")
	}
	if m.State == HandlePoisoned {
		if m.Regime == RegimeContracted {
			return 0, FFIPoisoned, fmt.Errorf("gusset: handle poisoned")
		}
		m.recordViolation(InvI2PoisonBypassed, "SubmitInline entered Rust on poisoned handle")
	}
	if inputLen < 0 || inputLen > MaxInlineInput {
		if m.Regime == RegimeContracted {
			return 0, FFIBadArg, fmt.Errorf("inline input %d exceeds %d bytes", inputLen, MaxInlineInput)
		}
	}
	if m.InFlight >= m.PoolSize {
		if m.Regime == RegimeContracted {
			return 0, FFIErr, fmt.Errorf("pool permit limit %d reached", m.PoolSize)
		}
		m.recordViolation(InvI4PermitOverflow, "SubmitInline bypassed semaphore at %d/%d", m.InFlight+1, m.PoolSize)
	}
	id := m.NextTicket
	m.NextTicket++
	m.InFlight++
	m.Tickets[id] = &TicketRecord{
		ID:        id,
		Phase:     TicketInFlight,
		HasPermit: true,
	}
	return id, FFIOK, nil
}

// AllocBuffer models Handle.NewBuffer / gusset_buf_alloc.
func (m *HandleModel) AllocBuffer(size int64) (uint64, StatusCode, error) {
	m.StepCount++
	if size <= 0 || size > MaxBufferBytes {
		return 0, FFIBadArg, fmt.Errorf("buffer size %d outside 1..%d", size, MaxBufferBytes)
	}
	if m.State == HandleClosed {
		if m.Regime == RegimeContracted {
			return 0, FFIErr, fmt.Errorf("gusset: handle closed")
		}
		m.recordViolation(InvClosedHandleUsed, "AllocBuffer executed on closed handle")
	}
	if m.State == HandlePoisoned {
		if m.Regime == RegimeContracted {
			return 0, FFIPoisoned, fmt.Errorf("gusset: handle poisoned")
		}
		m.recordViolation(InvI2PoisonBypassed, "AllocBuffer entered Rust on poisoned handle")
	}
	if m.BufferBudget > 0 && m.LiveBufBytes+size > m.BufferBudget {
		if m.Regime == RegimeContracted {
			return 0, FFIErr, fmt.Errorf("gusset: handle buffer budget exhausted")
		}
		m.recordViolation(InvI1BudgetExceeded, "AllocBuffer exceeded budget (%d+%d > %d)", m.LiveBufBytes, size, m.BufferBudget)
	}
	id := m.NextBufID
	m.NextBufID++
	m.LiveBufBytes += size
	m.Buffers[id] = &BufferRecord{
		ID:         id,
		Owner:      AllocRust,
		Size:       size,
		CallerHeld: true,
		Budgeted:   size,
	}
	return id, FFIOK, nil
}

// BufferBytes models Buffer.Bytes() access, which must refuse freed buffers or
// closed handles to prevent use-after-free (I1).
func (m *HandleModel) BufferBytes(bufID uint64) (bool, error) {
	m.StepCount++
	b, ok := m.Buffers[bufID]
	if !ok {
		return false, fmt.Errorf("unknown buffer %d", bufID)
	}
	if m.State == HandleClosed {
		if m.Regime == RegimeContracted {
			return false, fmt.Errorf("gusset: handle closed")
		}
		m.recordViolation(InvI1UseAfterFree, "BufferBytes read buffer %d after handle Close", bufID)
		return true, nil
	}
	if b.Freed {
		if m.Regime == RegimeContracted {
			return false, fmt.Errorf("gusset: buffer %d already freed", bufID)
		}
		m.recordViolation(InvI1UseAfterFree, "BufferBytes read already-freed buffer %d", bufID)
		return true, nil
	}
	return true, nil
}

// FreeBuffer models freeing a buffer with the specified allocator. Under I1/R4,
// a Rust-owned buffer must only be freed by AllocRust (gusset_buf_free).
func (m *HandleModel) FreeBuffer(bufID uint64, freedBy Allocator) (StatusCode, error) {
	m.StepCount++
	b, ok := m.Buffers[bufID]
	if !ok {
		return FFIErr, fmt.Errorf("unknown buffer %d", bufID)
	}
	if b.Freed {
		// Double Free is idempotent in Buffer.Free.
		return FFIOK, nil
	}
	if b.Owner != freedBy {
		if m.Regime == RegimeContracted {
			return FFIBadArg, fmt.Errorf("cross-allocator free refused: buffer %d owned by %d, freed by %d", bufID, b.Owner, freedBy)
		}
		m.recordViolation(InvI1CrossAllocatorFree, "buffer %d owned by %d freed by wrong allocator %d", bufID, b.Owner, freedBy)
	}
	b.Freed = true
	b.CallerHeld = false
	m.LiveBufBytes -= b.Budgeted
	return FFIOK, nil
}

// EngineReturnBuffer models an engine attempting to return bufID as a job
// result. Returning a buffer still held by the caller violates I1 aliasing.
func (m *HandleModel) EngineReturnBuffer(bufID uint64) (StatusCode, error) {
	m.StepCount++
	b, ok := m.Buffers[bufID]
	if !ok {
		return FFIErr, fmt.Errorf("unknown buffer %d", bufID)
	}
	if b.CallerHeld {
		if m.Regime == RegimeContracted {
			return FFIErr, fmt.Errorf("engine refused: buffer %d is caller-held", bufID)
		}
		m.recordViolation(InvI1BufferAliasing, "engine returned caller-held buffer %d", bufID)
	}
	return FFIOK, nil
}

// Complete models a worker finishing a ticket with resultCode. A completion with
// FFIPanic latches HandlePoisoned (I2 / R10).
func (m *HandleModel) Complete(ticketID uint64, resultCode StatusCode) error {
	m.StepCount++
	tk, ok := m.Tickets[ticketID]
	if !ok {
		return fmt.Errorf("unknown ticket %d", ticketID)
	}
	if tk.Phase != TicketInFlight {
		return fmt.Errorf("ticket %d is not in-flight", ticketID)
	}
	tk.Phase = TicketCompleted
	tk.ResultCode = resultCode
	if resultCode == FFIPanic && m.State == HandleOpen {
		if m.Regime == RegimeContracted {
			m.State = HandlePoisoned
		} else {
			m.recordViolation(InvI2PoisonBypassed, "ticket %d completed with FFI_PANIC without poisoning handle", ticketID)
		}
	}
	return nil
}

// AttachWaiter marks a waiter as actively waiting on ticketID. A second waiter
// on the same ticket receives ErrTicketBusy and must NOT release the permit.
func (m *HandleModel) AttachWaiter(ticketID uint64) error {
	m.StepCount++
	tk, ok := m.Tickets[ticketID]
	if !ok {
		return fmt.Errorf("gusset: unknown ticket %d", ticketID)
	}
	if tk.HasWaiter {
		if m.Regime == RegimeUnchecked {
			// Models the historical bug where ErrTicketBusy deferred releaseSem.
			m.InFlight--
			m.recordViolation(InvI4PermitUnderflow, "double Wait on ticket %d released owner's semaphore permit", ticketID)
		}
		return fmt.Errorf("gusset: ticket %d already has a waiter (ErrTicketBusy)", ticketID)
	}
	tk.HasWaiter = true
	return nil
}

// Wait collects a completed ticket and releases its pool permit exactly once.
func (m *HandleModel) Wait(ticketID uint64) (StatusCode, error) {
	m.StepCount++
	if m.State == HandleClosed {
		return FFIErr, fmt.Errorf("gusset: handle closed")
	}
	tk, ok := m.Tickets[ticketID]
	if !ok {
		return FFIErr, fmt.Errorf("gusset: unknown ticket %d", ticketID)
	}
	if tk.Phase == TicketCollected {
		return FFIErr, fmt.Errorf("gusset: ticket %d already collected", ticketID)
	}
	if tk.Phase != TicketCompleted {
		return FFIErr, fmt.Errorf("gusset: ticket %d not yet completed", ticketID)
	}
	tk.Phase = TicketCollected
	tk.HasWaiter = false
	if tk.HasPermit {
		tk.HasPermit = false
		m.InFlight--
	}
	return tk.ResultCode, nil
}

// Close transitions the handle to HandleClosed, releasing all remaining permits
// and freeing all Rust-owned buffers belonging to this handle. Close is idempotent.
func (m *HandleModel) Close() {
	m.StepCount++
	if m.State == HandleClosed {
		return
	}
	m.State = HandleClosed
	for _, tk := range m.Tickets {
		if tk.HasPermit {
			tk.HasPermit = false
			m.InFlight--
		}
		tk.HasWaiter = false
	}
	for _, b := range m.Buffers {
		if !b.Freed && b.Owner == AllocRust {
			b.Freed = true
			b.CallerHeld = false
			m.LiveBufBytes -= b.Budgeted
		}
	}
}

// =============================================================================
// Part 2: Out-of-Process Isolated Worker & Supervisor Model (specs/002)
// =============================================================================

// IsolatePolicy mirrors internal/isolate.Policy.
type IsolatePolicy struct {
	MaxRestarts  int
	Window       time.Duration
	StartTimeout time.Duration
	StallTimeout time.Duration
}

// ValidatePolicy enforces specs/002 policy refusal rules: zero Policy, negative
// MaxRestarts, non-positive Window, and negative timeouts are all refused.
func ValidatePolicy(p IsolatePolicy) error {
	if p == (IsolatePolicy{}) {
		return fmt.Errorf("isolate: zero Policy is refused")
	}
	if p.MaxRestarts < 0 {
		return fmt.Errorf("isolate: MaxRestarts (%d) must not be negative", p.MaxRestarts)
	}
	if p.Window <= 0 {
		return fmt.Errorf("isolate: Window (%v) must be positive", p.Window)
	}
	if p.StartTimeout < 0 || p.StallTimeout < 0 {
		return fmt.Errorf("isolate: timeouts must not be negative")
	}
	return nil
}

// GenerationState tracks one worker process generation.
type GenerationState int

const (
	GenLive GenerationState = iota
	GenRetired
)

type isolatedTicket struct {
	ID         uint64
	GenID      int
	Stored     bool
	StoredCode StatusCode
	Collected  bool
}

// WorkerGeneration models one worker process (*isolate.Proc).
type WorkerGeneration struct {
	ID       int
	State    GenerationState
	PoolSize int
	InFlight int
}

// SupervisorModel models internal/isolate.Supervisor generation retirement,
// poison-on-death, stored-result survival, and restart budget enforcement.
type SupervisorModel struct {
	Regime Regime
	Policy IsolatePolicy
	Closed bool

	Now        time.Time
	Restarts   []time.Time
	NextGenID  int
	NextTicket uint64
	Live       *WorkerGeneration
	Gens       map[int]*WorkerGeneration
	Tickets    map[uint64]*isolatedTicket

	StepCount  int
	Violations []InvariantViolation
}

// NewSupervisorModel validates policy and creates a SupervisorModel starting at
// clock t0.
func NewSupervisorModel(policy IsolatePolicy, t0 time.Time, regime Regime) (*SupervisorModel, error) {
	if err := ValidatePolicy(policy); err != nil {
		return nil, err
	}
	return &SupervisorModel{
		Regime:     regime,
		Policy:     policy,
		Now:        t0,
		NextGenID:  1,
		NextTicket: 1,
		Gens:       map[int]*WorkerGeneration{},
		Tickets:    map[uint64]*isolatedTicket{},
	}, nil
}

// StartWorker performs the worker hello handshake (checking protocol version
// and pool size) and installs a new live generation.
func (s *SupervisorModel) StartWorker(helloVersion int, poolSize int) (*WorkerGeneration, error) {
	s.StepCount++
	if s.Closed {
		return nil, fmt.Errorf("isolate: supervisor closed")
	}
	if helloVersion != ProtocolVersion {
		if s.Regime == RegimeContracted {
			return nil, fmt.Errorf("isolate: protocol version %d != %d", helloVersion, ProtocolVersion)
		}
		s.Violations = append(s.Violations, InvariantViolation{
			Step:      s.StepCount,
			Invariant: InvIsolateProtocol,
			Detail:    fmt.Sprintf("accepted worker hello with protocol version %d (want %d)", helloVersion, ProtocolVersion),
		})
	}
	if poolSize < 1 || poolSize > MaxPoolSize {
		return nil, fmt.Errorf("isolate: invalid worker pool_size %d", poolSize)
	}
	gen := &WorkerGeneration{
		ID:       s.NextGenID,
		State:    GenLive,
		PoolSize: poolSize,
	}
	s.NextGenID++
	s.Gens[gen.ID] = gen
	s.Live = gen
	return gen, nil
}

// ValidateRequestFrame enforces specs/002 request frame and inline input bounds.
func ValidateRequestFrame(frameBytes, inlineInputBytes int) error {
	if inlineInputBytes < 0 || inlineInputBytes > MaxInlineInput {
		return fmt.Errorf("isolate: inline input %d exceeds %d", inlineInputBytes, MaxInlineInput)
	}
	if frameBytes < 0 || frameBytes > MaxRequestFrame {
		return fmt.Errorf("isolate: request frame %d exceeds %d", frameBytes, MaxRequestFrame)
	}
	return nil
}

// ValidateResponseFrame enforces specs/002 response frame bounds.
func ValidateResponseFrame(frameBytes int64) error {
	if frameBytes < 0 || frameBytes > MaxResponseFrame {
		return fmt.Errorf("isolate: response frame %d exceeds %d", frameBytes, MaxResponseFrame)
	}
	return nil
}

// Submit submits a ticket to the currently live generation.
func (s *SupervisorModel) Submit(inlineInputBytes int) (uint64, error) {
	s.StepCount++
	if s.Closed {
		return 0, fmt.Errorf("isolate: supervisor closed")
	}
	if inlineInputBytes < 0 || inlineInputBytes > MaxInlineInput {
		return 0, fmt.Errorf("isolate: inline input %d exceeds %d", inlineInputBytes, MaxInlineInput)
	}
	if s.Live == nil {
		return 0, fmt.Errorf("isolate: no live worker generation")
	}
	if s.Live.State == GenRetired {
		if s.Regime == RegimeContracted {
			return 0, fmt.Errorf("isolate: cannot submit to retired generation %d", s.Live.ID)
		}
		s.Violations = append(s.Violations, InvariantViolation{
			Step:      s.StepCount,
			Invariant: InvIsolateRetiredReuse,
			Detail:    fmt.Sprintf("submitted ticket to retired generation %d", s.Live.ID),
		})
	}
	if s.Live.InFlight >= s.Live.PoolSize {
		return 0, fmt.Errorf("isolate: generation %d pool permits exhausted (%d)", s.Live.ID, s.Live.PoolSize)
	}
	id := s.NextTicket
	s.NextTicket++
	s.Live.InFlight++
	s.Tickets[id] = &isolatedTicket{
		ID:    id,
		GenID: s.Live.ID,
	}
	return id, nil
}

// StoreResult models the protocol reader storing a completed frame before the
// worker dies; specs/002 guarantees this result survives worker death.
func (s *SupervisorModel) StoreResult(ticketID uint64, code StatusCode) error {
	s.StepCount++
	tk, ok := s.Tickets[ticketID]
	if !ok {
		return fmt.Errorf("isolate: unknown ticket %d", ticketID)
	}
	gen := s.Gens[tk.GenID]
	if gen.State == GenRetired {
		return fmt.Errorf("isolate: generation %d already retired", gen.ID)
	}
	tk.Stored = true
	tk.StoredCode = code
	if gen.InFlight > 0 {
		gen.InFlight--
	}
	return nil
}

// RetireOnDeath models a worker crash (SIGKILL/SIGABRT) or stall retirement.
// It poisons and retires the live generation, charges one restart against the
// sliding window, and reports whether a replacement is allowed by Policy.
func (s *SupervisorModel) RetireOnDeath() (canReplace bool, err error) {
	s.StepCount++
	if s.Live == nil {
		return false, fmt.Errorf("isolate: no live generation to retire")
	}
	gen := s.Live
	gen.State = GenRetired
	gen.InFlight = 0
	s.Live = nil

	// Prune restarts outside Policy.Window.
	cutoff := s.Now.Add(-s.Policy.Window)
	var kept []time.Time
	for _, ts := range s.Restarts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.Restarts = kept

	if len(s.Restarts) >= s.Policy.MaxRestarts {
		if s.Regime == RegimeContracted {
			return false, fmt.Errorf("isolate: restart budget exhausted (%d/%d in %v)", len(s.Restarts), s.Policy.MaxRestarts, s.Policy.Window)
		}
		s.Violations = append(s.Violations, InvariantViolation{
			Step:      s.StepCount,
			Invariant: InvIsolateBudgetBypass,
			Detail:    fmt.Sprintf("replaced worker after budget exhausted (%d/%d)", len(s.Restarts), s.Policy.MaxRestarts),
		})
		return true, nil
	}
	s.Restarts = append(s.Restarts, s.Now)
	return true, nil
}

// Wait models waiting on a ticket across generation retirement:
//   - If a result was stored before death, it is still returned even after the
//     generation is retired (specs/002 data-model.md).
//   - If the generation is retired and no result was stored, Wait returns FFIPoisoned.
func (s *SupervisorModel) Wait(ticketID uint64) (StatusCode, error) {
	s.StepCount++
	tk, ok := s.Tickets[ticketID]
	if !ok {
		return FFIErr, fmt.Errorf("isolate: unknown ticket %d", ticketID)
	}
	if tk.Collected {
		return FFIErr, fmt.Errorf("isolate: ticket %d already collected", ticketID)
	}
	gen := s.Gens[tk.GenID]
	if tk.Stored {
		if gen.State == GenRetired && s.Regime == RegimeUnchecked {
			// Models a faulty implementation that discards stored results on death.
			tk.Collected = true
			s.Violations = append(s.Violations, InvariantViolation{
				Step:      s.StepCount,
				Invariant: InvIsolateStoredLost,
				Detail:    fmt.Sprintf("discarded stored result for ticket %d on retired generation %d", ticketID, gen.ID),
			})
			return FFIPoisoned, fmt.Errorf("gusset: handle poisoned")
		}
		tk.Collected = true
		return tk.StoredCode, nil
	}
	if gen.State == GenRetired {
		tk.Collected = true
		return FFIPoisoned, fmt.Errorf("gusset: handle poisoned (worker generation %d retired)", gen.ID)
	}
	return FFIErr, fmt.Errorf("isolate: ticket %d still in flight", ticketID)
}

// AdvanceClock advances the supervisor's restart-window clock deterministically.
func (s *SupervisorModel) AdvanceClock(d time.Duration) {
	s.Now = s.Now.Add(d)
}

// CheckInvariants verifies supervisor invariants on the current state.
func (s *SupervisorModel) CheckInvariants() []InvariantViolation {
	var out []InvariantViolation
	if s.Live != nil && s.Live.State == GenRetired {
		out = append(out, InvariantViolation{
			Step:      s.StepCount,
			Invariant: InvIsolateRetiredReuse,
			Detail:    fmt.Sprintf("live generation %d is marked retired", s.Live.ID),
		})
	}
	if len(s.Restarts) > s.Policy.MaxRestarts {
		out = append(out, InvariantViolation{
			Step:      s.StepCount,
			Invariant: InvIsolateBudgetBypass,
			Detail:    fmt.Sprintf("restarts %d exceed MaxRestarts %d", len(s.Restarts), s.Policy.MaxRestarts),
		})
	}
	return append(out, s.Violations...)
}
