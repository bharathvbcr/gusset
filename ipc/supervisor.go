package ipc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/gusset"
)

const supervisorIDCeiling uint64 = 1 << 63

// MemoryPolicy bounds worker memory and parked GPU drop threads observed over
// the supervisor's dedicated control telemetry channel.
type MemoryPolicy struct {
	// MaxCombinedBytes caps combined HostHeapLiveBytes + MetalAllocatedBytes +
	// WgpuReservedBytes. Zero disables this check.
	MaxCombinedBytes uint64
	// MaxHostHeapBytes caps HostHeapLiveBytes (gusset::Counting). Zero disables.
	MaxHostHeapBytes uint64
	// MaxVRAMBytes caps observed GPU VRAM (MetalAllocatedBytes +
	// WgpuReservedBytes). Zero disables.
	MaxVRAMBytes uint64
	// MaxParkedDrops caps WgpuDropsParked (stuck ojas-wgpu-queue-drop threads).
	// When WgpuDropsParked >= MaxParkedDrops, the policy triggers. Zero disables.
	MaxParkedDrops uint64
	// RecycleOnLimit, when true, causes a telemetry breach to proactively retire
	// and SIGKILL the worker generation so the OS immediately reclaims VRAM and
	// parked drop threads. When false, new submissions are refused with
	// ErrMemoryLimit until memory drops below the limit.
	RecycleOnLimit bool
}

func (m MemoryPolicy) breachReason(t Telemetry) string {
	if m.MaxParkedDrops > 0 && t.WgpuDropsParked >= m.MaxParkedDrops {
		return fmt.Sprintf("parked wgpu drops %d >= limit %d", t.WgpuDropsParked, m.MaxParkedDrops)
	}
	if m.MaxHostHeapBytes > 0 && t.HostHeapLiveBytes > m.MaxHostHeapBytes {
		return fmt.Sprintf("host heap %d > limit %d", t.HostHeapLiveBytes, m.MaxHostHeapBytes)
	}
	if m.MaxVRAMBytes > 0 && t.VRAMBytes() > m.MaxVRAMBytes {
		return fmt.Sprintf("gpu vram %d > limit %d", t.VRAMBytes(), m.MaxVRAMBytes)
	}
	if m.MaxCombinedBytes > 0 && t.CombinedBytes() > m.MaxCombinedBytes {
		return fmt.Sprintf("combined memory %d > limit %d", t.CombinedBytes(), m.MaxCombinedBytes)
	}
	return ""
}

// RetireEvent describes a worker generation retirement for caller observability
// and session recovery decisions.
type RetireEvent struct {
	Generation   uint64
	Cause        string
	PID          int
	RestartsLeft int
}

// SupervisorStats is a point-in-time snapshot of supervisor state.
type SupervisorStats struct {
	Generation       uint64
	TotalStarts      uint64
	RestartsInWindow int
	MaxRestarts      int
	CircuitOpen      bool
	LastRetireCause  string
	LastTelemetry    Telemetry
}

// Policy configures a Supervisor's restart budget, liveness bounds, kill
// timeouts, shared-memory buffer budget, and memory admission/recycling rules.
type Policy struct {
	MaxRestarts  int
	Window       time.Duration
	StartTimeout time.Duration
	StallTimeout time.Duration
	// CloseTimeout bounds Proc.Close before SIGKILLing the worker process group.
	// Zero defaults to defaultCloseBudget (5s).
	CloseTimeout time.Duration
	// BufferBudget caps live host-allocated shared-memory *Buffer bytes.
	// Zero means unlimited; negative values are refused.
	BufferBudget int64
	// Memory configures telemetry-driven memory admission and proactive recycling.
	Memory MemoryPolicy
	// OnTelemetry is invoked whenever a live worker emits a Telemetry frame.
	OnTelemetry func(Telemetry)
	// OnRetire is invoked whenever a worker generation is retired.
	OnRetire func(RetireEvent)
}

const (
	defaultStartTimeout = 30 * time.Second
	defaultStallTimeout = 30 * time.Second
)

// DefaultPolicy is 3 restarts inside one minute. A zero Policy is refused.
var DefaultPolicy = Policy{MaxRestarts: 3, Window: time.Minute}

var (
	errZeroPolicy  = errors.New("ipc: zero Policy is refused; pass DefaultPolicy or an explicit budget")
	errNegRestarts = errors.New("ipc: MaxRestarts must not be negative")
	errZeroWindow  = errors.New("ipc: Window must be positive")
	errNegTimeout  = errors.New("ipc: StartTimeout, StallTimeout, and CloseTimeout must not be negative")
	errNegBudget   = errors.New("ipc: BufferBudget must not be negative")
	errNilFactory  = errors.New("ipc: nil factory")
	errNoCommand   = errors.New("ipc: factory returned no command")
	errTicketSpace = errors.New("ipc: ticket id space exhausted; refusing to wrap onto a live id")
)

// ErrBudgetExhausted is returned when the supervisor's restart budget is spent
// (circuit breaker open). It also matches gusset.ErrPoisoned via errors.Is.
var ErrBudgetExhausted = errors.New("ipc: restart budget exhausted")

// ErrMemoryLimit is returned when a worker's telemetry exceeds Policy.Memory
// limits and RecycleOnLimit is false.
var ErrMemoryLimit = errors.New("ipc: worker memory limit exceeded")

type budgetError struct{ poisoned *gusset.Error }

func (e *budgetError) Error() string   { return e.poisoned.Error() }
func (e *budgetError) Unwrap() []error { return []error{ErrBudgetExhausted, e.poisoned} }

func budgetExhausted(p Policy) error {
	return &budgetError{poisoned: &gusset.Error{
		Code: gusset.ErrPoisoned.Code,
		Msg:  fmt.Sprintf("ipc: restart budget exhausted (%d restarts in %s)", p.MaxRestarts, p.Window),
	}}
}

func supervisedRefusal(err error) error {
	if err == nil || !errors.Is(err, gusset.ErrPoisoned) {
		return err
	}
	msg, advice, found := strings.Cut(err.Error(), "; Close it and")
	if !found || advice == "" {
		return err
	}
	return &remoteError{msg: msg + "; the supervisor replaces a retired worker on the next call", base: err}
}

// Factory builds one worker generation's command. Each call returns a fresh
// *exec.Cmd. Start replaces EnvProtocolFD, EnvControlFD, and EnvShmDir.
type Factory func() (*exec.Cmd, error)

// Supervisor manages isolated worker generations within Policy, providing the
// same Caller and BufferCaller contract as an in-process *gusset.Handle.
type Supervisor struct {
	ctx     context.Context
	cancel  context.CancelFunc
	factory Factory
	policy  Policy
	now     func() time.Time
	shm     *shmPool

	mu              sync.Mutex
	live            *generation
	draining        *generation
	attempt         *startAttempt
	everAttempted   bool
	prepaid         bool
	restarts        []time.Time
	stop            bool
	closed          bool
	closeErr        error
	done            chan struct{}
	genSeq          uint64
	totalStarts     uint64
	lastRetireCause string
	lastTelemetry   Telemetry

	next    uint64
	tickets map[uint64]supTicket
	kept    map[*generation]struct{}
}

type generation struct {
	id             uint64
	proc           *Proc
	settled        chan struct{}
	retired        bool
	readerFinished bool
	refs           int
}

type supTicket struct {
	gen   *generation
	child uint64
}

type startAttempt struct {
	done    chan struct{}
	g       *generation
	err     error
	prepaid bool
}

// Supervise returns a supervisor that starts nothing until the first Call,
// Submit, or CallBuffer.
func Supervise(ctx context.Context, factory Factory, policy Policy) (*Supervisor, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if factory == nil {
		return nil, errNilFactory
	}
	if policy.MaxRestarts == 0 && policy.Window == 0 && policy.StartTimeout == 0 && policy.StallTimeout == 0 && policy.CloseTimeout == 0 {
		return nil, errZeroPolicy
	}
	if policy.MaxRestarts < 0 {
		return nil, errNegRestarts
	}
	if policy.Window <= 0 {
		return nil, errZeroWindow
	}
	if policy.StartTimeout < 0 || policy.StallTimeout < 0 || policy.CloseTimeout < 0 {
		return nil, errNegTimeout
	}
	if policy.BufferBudget < 0 {
		return nil, errNegBudget
	}
	if policy.StartTimeout == 0 {
		policy.StartTimeout = defaultStartTimeout
	}
	if policy.StallTimeout == 0 {
		policy.StallTimeout = defaultStallTimeout
	}
	if policy.CloseTimeout == 0 {
		policy.CloseTimeout = defaultCloseBudget
	}
	shm, err := newShmPool(policy.BufferBudget)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Supervisor{
		ctx:     ctx,
		cancel:  cancel,
		factory: factory,
		policy:  policy,
		now:     time.Now,
		shm:     shm,
		next:    1,
		tickets: make(map[uint64]supTicket),
		kept:    make(map[*generation]struct{}),
		done:    make(chan struct{}),
	}, nil
}

// Generation returns the monotonically increasing id of the currently live
// worker generation, or 0 if no worker is live.
func (s *Supervisor) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live != nil && !s.live.retired {
		return s.live.id
	}
	return 0
}

// Telemetry returns the most recent Telemetry frame received from the live
// worker (or the last observed telemetry if the worker was just retired).
func (s *Supervisor) Telemetry() Telemetry {
	if s == nil {
		return Telemetry{}
	}
	s.mu.Lock()
	g := s.live
	last := s.lastTelemetry
	s.mu.Unlock()
	if g != nil && g.proc != nil {
		if t := g.proc.Telemetry(); t.TimestampUnixNano != 0 {
			return t
		}
	}
	return last
}

// Stats returns a point-in-time snapshot of supervisor state and restart budget.
func (s *Supervisor) Stats() SupervisorStats {
	if s == nil {
		return SupervisorStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	inWin := s.inWindowLocked(now)
	var genID uint64
	t := s.lastTelemetry
	if s.live != nil && !s.live.retired {
		genID = s.live.id
		if lt := s.live.proc.Telemetry(); lt.TimestampUnixNano != 0 {
			t = lt
		}
	}
	circuitOpen := s.everAttempted && !s.prepaid && inWin >= s.policy.MaxRestarts && (s.live == nil || s.live.retired)
	return SupervisorStats{
		Generation:       genID,
		TotalStarts:      s.totalStarts,
		RestartsInWindow: inWin,
		MaxRestarts:      s.policy.MaxRestarts,
		CircuitOpen:      circuitOpen,
		LastRetireCause:  s.lastRetireCause,
		LastTelemetry:    t,
	}
}

// Recycle proactively retires the live worker generation (SIGKILLing its
// process group) so the next call spawns a fresh generation within Policy.
func (s *Supervisor) Recycle(cause string) error {
	if s == nil {
		return gusset.ErrNilHandle
	}
	if cause == "" {
		cause = "proactive recycle"
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return gusset.ErrClosed
	}
	g := s.live
	s.mu.Unlock()
	if g == nil {
		return nil
	}
	g.proc.triggerRetire(cause)
	<-g.settled
	return nil
}

// NewBuffer allocates a host-owned shared-memory *Buffer of size n, counted
// against Policy.BufferBudget. Valid across worker restarts until Free or Close.
func (s *Supervisor) NewBuffer(n int) (*Buffer, error) {
	if s == nil {
		return nil, gusset.ErrNilHandle
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, gusset.ErrClosed
	}
	s.mu.Unlock()
	return s.shm.allocBuffer(n)
}

// Call submits in (<= 4 KiB) and waits for its result.
func (s *Supervisor) Call(ctx context.Context, in []byte) ([]byte, error) {
	if s == nil {
		return nil, gusset.ErrNilHandle
	}
	id, err := s.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return s.Wait(ctx, id)
}

// CallBuffer submits a shared-memory *Buffer and returns the response as a
// shared-memory *Buffer.
func (s *Supervisor) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if s == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	id, err := s.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	out, err := s.WaitBuffer(ctx, id)
	runtime.KeepAlive(in)
	return out, err
}

// Submit sends one job to the live worker generation. in may be []byte
// (<= 4096 bytes), nil, *ipc.Buffer, or *gusset.Buffer.
func (s *Supervisor) Submit(ctx context.Context, in any) (uint64, error) {
	if s == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	if err := validateInput(in); err != nil {
		return 0, err
	}
	g, err := s.ensure(ctx)
	if err != nil {
		return 0, err
	}
	if reason := s.policy.Memory.breachReason(g.proc.Telemetry()); reason != "" {
		if s.policy.Memory.RecycleOnLimit {
			g.proc.triggerRetire("memory limit: " + reason)
			select {
			case <-g.settled:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			g, err = s.ensure(ctx)
			if err != nil {
				return 0, err
			}
		} else {
			return 0, fmt.Errorf("%w: %s", ErrMemoryLimit, reason)
		}
	}
	return s.submitVia(ctx, in, g)
}

func (s *Supervisor) submitVia(ctx context.Context, in any, g *generation) (uint64, error) {
	child, unsent, err := g.proc.submitAnyCounted(ctx, in)
	if err != nil && unsent && errors.Is(err, gusset.ErrPoisoned) && ctx.Err() == nil {
		var gerr error
		if g, gerr = s.ensure(ctx); gerr != nil {
			return 0, supervisedRefusal(gerr)
		}
		child, _, err = g.proc.submitAnyCounted(ctx, in)
	}
	if err != nil {
		return 0, supervisedRefusal(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = g.proc.Discard(child)
		return 0, gusset.ErrClosed
	}
	id, err := s.mintLocked()
	if err != nil {
		s.mu.Unlock()
		_ = g.proc.Discard(child)
		return 0, err
	}
	s.tickets[id] = supTicket{gen: g, child: child}
	g.refs++
	s.mu.Unlock()
	return id, nil
}

func validateInput(in any) error {
	switch v := in.(type) {
	case []byte:
		if len(v) > maxInlineInput {
			return gusset.ErrInputTooLarge
		}
		return nil
	case nil:
		return nil
	case *Buffer:
		if v == nil || v.freed.Load() {
			return gusset.ErrNilBuffer
		}
		return nil
	case *gusset.SealedBuffer:
		live := false
		if err := v.Read(func(data []byte) error {
			live = data != nil
			return nil
		}); err != nil || !live {
			return gusset.ErrNilBuffer
		}
		return nil
	default:
		return errors.New("gusset: input must be []byte or *Buffer")
	}
}

// Wait waits for the supervisor ticket and returns its response bytes.
func (s *Supervisor) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if s == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, gusset.ErrClosed
	}
	ref, ok := s.tickets[ticket]
	s.mu.Unlock()
	if !ok {
		return nil, gusset.ErrUnknownTicket
	}
	out, err := ref.gen.proc.Wait(ctx, ref.child)
	if errors.Is(err, gusset.ErrTicketBusy) {
		return out, err
	}
	s.forget(ticket)
	return out, supervisedRefusal(err)
}

// WaitBuffer waits for the supervisor ticket and returns its response as a
// shared-memory *Buffer (or heap *Buffer for small outputs).
func (s *Supervisor) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	if s == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, gusset.ErrClosed
	}
	ref, ok := s.tickets[ticket]
	s.mu.Unlock()
	if !ok {
		return nil, gusset.ErrUnknownTicket
	}
	out, err := ref.gen.proc.WaitBuffer(ctx, ref.child)
	if errors.Is(err, gusset.ErrTicketBusy) {
		return out, err
	}
	s.forget(ticket)
	return out, supervisedRefusal(err)
}

// Discard gives up the supervisor ticket and the child ticket under it.
func (s *Supervisor) Discard(ticket uint64) error {
	if s == nil {
		return gusset.ErrNilHandle
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return gusset.ErrClosed
	}
	ref, ok := s.tickets[ticket]
	s.mu.Unlock()
	if !ok {
		return gusset.ErrUnknownTicket
	}
	err := ref.gen.proc.Discard(ref.child)
	if errors.Is(err, gusset.ErrTicketBusy) {
		return err
	}
	s.forget(ticket)
	return err
}

// Close latches do-not-restart, cancels any in-progress Start, closes the live
// generation and any retired generations still held, and removes the
// supervisor's shared-memory directory.
func (s *Supervisor) Close() error {
	if s == nil {
		return gusset.ErrNilHandle
	}
	s.mu.Lock()
	if s.closed {
		done := s.done
		s.mu.Unlock()
		<-done
		return s.closeErr
	}
	s.closed = true
	s.stop = true
	att := s.attempt
	s.mu.Unlock()

	s.cancel()
	if att != nil {
		<-att.done
	}

	s.mu.Lock()
	gens := s.snapshotLocked()
	s.live = nil
	s.draining = nil
	s.kept = nil
	s.tickets = nil
	s.mu.Unlock()

	var err error
	seen := map[*Proc]struct{}{}
	for _, g := range gens {
		if g == nil || g.proc == nil {
			continue
		}
		if _, ok := seen[g.proc]; ok {
			continue
		}
		seen[g.proc] = struct{}{}
		if cerr := g.proc.CloseWithTimeout(s.policy.CloseTimeout); cerr != nil && err == nil {
			err = cerr
		}
	}
	s.shm.close()

	s.mu.Lock()
	s.closeErr = err
	close(s.done)
	s.mu.Unlock()
	return err
}

func (s *Supervisor) snapshotLocked() []*generation {
	seen := map[*generation]struct{}{}
	out := make([]*generation, 0, len(s.kept)+2)
	add := func(g *generation) {
		if g == nil {
			return
		}
		if _, ok := seen[g]; ok {
			return
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	add(s.live)
	add(s.draining)
	for g := range s.kept {
		add(g)
	}
	return out
}

func (s *Supervisor) ensure(ctx context.Context) (*generation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		s.mu.Lock()
		if s.closed || s.stop {
			s.mu.Unlock()
			return nil, gusset.ErrClosed
		}
		if err := s.ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if g := s.live; g != nil && !g.retired && g.proc.usable() {
			s.mu.Unlock()
			return g, nil
		}
		if att := s.attempt; att != nil {
			s.mu.Unlock()
			return s.waitAttempt(ctx, att)
		}
		if g := s.live; g != nil && !g.retired {
			settled := g.settled
			s.mu.Unlock()
			select {
			case <-settled:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if d := s.draining; d != nil {
			settled := d.settled
			s.mu.Unlock()
			select {
			case <-settled:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		now := s.now()
		if s.everAttempted && !s.prepaid && s.inWindowLocked(now) >= s.policy.MaxRestarts {
			err := budgetExhausted(s.policy)
			s.mu.Unlock()
			return nil, err
		}
		att := s.beginAttemptLocked()
		s.mu.Unlock()
		go s.finishAttempt(att)
		return s.waitAttempt(ctx, att)
	}
}

func (s *Supervisor) waitAttempt(ctx context.Context, att *startAttempt) (*generation, error) {
	select {
	case <-att.done:
		if att.err != nil {
			return nil, att.err
		}
		if att.g == nil {
			return nil, errors.New("ipc: start produced no worker")
		}
		return att.g, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Supervisor) beginAttemptLocked() *startAttempt {
	att := &startAttempt{done: make(chan struct{}), prepaid: s.prepaid}
	s.prepaid = false
	s.attempt = att
	s.everAttempted = true
	return att
}

func (s *Supervisor) finishAttempt(att *startAttempt) {
	if s.blocked() {
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}
	cmd, err := s.factory()
	if err == nil && cmd == nil {
		err = errNoCommand
	}
	if err != nil {
		s.finishStart(att, nil, err, true)
		return
	}
	if s.blocked() {
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}

	s.mu.Lock()
	genID := s.genSeq + 1
	s.mu.Unlock()

	var pRef *Proc
	var pRefMu sync.Mutex
	onTel := func(t Telemetry) {
		if t.Generation == 0 {
			t.Generation = genID
		}
		s.mu.Lock()
		s.lastTelemetry = t
		s.mu.Unlock()
		if s.policy.OnTelemetry != nil {
			s.policy.OnTelemetry(t)
		}
		if s.policy.Memory.RecycleOnLimit {
			if reason := s.policy.Memory.breachReason(t); reason != "" {
				pRefMu.Lock()
				p := pRef
				pRefMu.Unlock()
				if p != nil {
					p.triggerRetire("memory limit: " + reason)
				}
			}
		}
	}

	notice := make(chan struct{}, 1)
	sctx, cancel := context.WithTimeout(s.ctx, s.policy.StartTimeout)
	p, err := start(sctx, cmd, notice, s.policy.StallTimeout, s.policy.CloseTimeout, s.shm, false, onTel)
	cancel()
	if err != nil {
		s.finishStart(att, nil, err, true)
		return
	}
	pRefMu.Lock()
	pRef = p
	pRefMu.Unlock()

	s.mu.Lock()
	if s.stop || s.ctx.Err() != nil {
		if s.attempt == att {
			s.attempt = nil
		}
		s.mu.Unlock()
		_ = p.CloseWithTimeout(s.policy.CloseTimeout)
		s.finishStart(att, nil, s.currentStopErr(), false)
		return
	}
	s.genSeq++
	s.totalStarts++
	g := &generation{id: s.genSeq, proc: p, settled: make(chan struct{})}
	s.live = g
	s.kept[g] = struct{}{}
	if s.attempt == att {
		s.attempt = nil
	}
	att.g = g
	s.mu.Unlock()
	close(att.done)
	go s.watch(g)
}

func (s *Supervisor) finishStart(att *startAttempt, g *generation, err error, spend bool) {
	s.mu.Lock()
	if s.attempt == att {
		s.attempt = nil
	}
	if spend && !att.prepaid && err != nil && !s.stop && s.ctx.Err() == nil {
		s.noteRestartLocked(s.now())
	}
	if g != nil {
		att.g = g
	}
	att.err = err
	s.mu.Unlock()
	close(att.done)
}

func (s *Supervisor) blocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop || s.ctx.Err() != nil
}

func (s *Supervisor) currentStopErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stoppedErrorLocked()
}

func (s *Supervisor) stoppedErrorLocked() error {
	if s.closed || s.stop {
		return gusset.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return gusset.ErrClosed
}

func (s *Supervisor) watch(g *generation) {
	s.retire(g, awaitRetire(g.proc))
}

func awaitRetire(p *Proc) string {
	select {
	case <-p.retire:
		return p.retireReason()
	case <-p.procExited:
		select {
		case <-p.retire:
			return p.retireReason()
		default:
			return exitCause(p)
		}
	}
}

func exitCause(p *Proc) string {
	p.mu.Lock()
	err := p.waitErr
	p.mu.Unlock()
	if err == nil {
		return "child exited"
	}
	return "child exited: " + err.Error()
}

func (s *Supervisor) retire(g *generation, cause string) {
	s.mu.Lock()
	if g.retired {
		s.mu.Unlock()
		return
	}
	if s.stop {
		g.retired = true
		if s.live == g {
			s.live = nil
		}
		s.mu.Unlock()
		close(g.settled)
		return
	}
	g.retired = true
	if s.live == g {
		s.live = nil
	}
	now := s.now()
	projected := s.inWindowLocked(now) + 1
	s.noteRestartLocked(now)
	left := s.policy.MaxRestarts - projected
	if left < 0 {
		left = 0
	}
	pid := 0
	if g.proc.cmd != nil && g.proc.cmd.Process != nil {
		pid = g.proc.cmd.Process.Pid
	}
	s.prepaid = projected <= s.policy.MaxRestarts
	s.draining = g
	s.lastRetireCause = cause
	s.mu.Unlock()

	slog.Warn("ipc: worker generation retired",
		"generation", g.id,
		"cause", cause,
		"pid", pid,
		"restarts_left", left,
	)
	if s.policy.OnRetire != nil {
		s.policy.OnRetire(RetireEvent{
			Generation:   g.id,
			Cause:        cause,
			PID:          pid,
			RestartsLeft: left,
		})
	}
	defer close(g.settled)

	g.proc.killTree()
	<-g.proc.readerDone
	_ = g.proc.ctrlRd.Close()
	<-g.proc.controlDone
	g.proc.closeStdin()
	g.proc.cleanupWorkerShm()

	s.mu.Lock()
	g.readerFinished = true
	if s.draining == g {
		s.draining = nil
	}
	s.maybeDropLocked(g)
	s.mu.Unlock()
}

func (s *Supervisor) inWindowLocked(now time.Time) int {
	n := 0
	for _, ts := range s.restarts {
		if now.Sub(ts) < s.policy.Window {
			n++
		}
	}
	return n
}

func (s *Supervisor) noteRestartLocked(now time.Time) {
	fresh := make([]time.Time, 0, len(s.restarts)+1)
	for _, ts := range s.restarts {
		if now.Sub(ts) < s.policy.Window {
			fresh = append(fresh, ts)
		}
	}
	s.restarts = append(fresh, now)
}

func (s *Supervisor) mintLocked() (uint64, error) {
	if s.next == 0 || s.next >= supervisorIDCeiling {
		return 0, errTicketSpace
	}
	id := s.next
	s.next++
	return id, nil
}

func (s *Supervisor) forget(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.tickets[id]
	if !ok {
		return
	}
	delete(s.tickets, id)
	if ref.gen != nil && ref.gen.refs > 0 {
		ref.gen.refs--
	}
	if ref.gen != nil {
		s.maybeDropLocked(ref.gen)
	}
}

func (s *Supervisor) maybeDropLocked(g *generation) {
	if g == nil || !g.retired || !g.readerFinished || g.refs > 0 {
		return
	}
	delete(s.kept, g)
}
