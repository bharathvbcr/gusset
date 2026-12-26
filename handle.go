package gusset

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// callResult is one completion moving from drainPipe to its waiter.
//
// It carries no *Buffer. An earlier design wrapped every large take() result in
// one here; takeIDs replaced that, and this struct is deliberately kept as small
// as it was then — a uint64 added to it measured +10% B/op on CallParallel,
// because a one-byte Call pays for the shape of the largest result.
type callResult struct {
	data []byte
	err  error
}

// callTiming records Go-side submission timestamps for a ticket when
// handleState.observer is non-nil.
type callTiming struct {
	start   time.Time
	semWait time.Duration
}

// pendingObservation holds a completion's CallStats when deliver runs before
// submitInput has registered the ticket's callTiming under mu.
type pendingObservation struct {
	stats       CallStats
	completedAt time.Time
}

// handleState owns the active Gusset runtime session resources (I4).
// Keeping state decoupled from Handle ensures runtime.AddCleanup on Handle
// can collect unreachable handles without a reference cycle with the drainPipe goroutine.
type handleState struct {
	ptr            ffi.Handle
	callFlags      uint32
	defaultOpcode  uint32
	allowedOpcodes []uint32
	traceExtractor func(context.Context) ([16]byte, [8]byte, bool)
	sem            chan struct{}
	// ring is the attached completion ring, if any (!Attached() when not).
	// drainPipe releases it once it has stopped reading.
	ring     ffi.Ring
	poisoned atomic.Bool
	closed   atomic.Bool
	// closing is closed when close begins (after closed.Swap(true) succeeds),
	// before CancelAll or cgoMu.Lock(), so parked waiters (waitInternal,
	// pollResult) return ErrClosed instead of stalling behind the worker join.
	// Parked submitters use stopCh, which a poisoned handle or a dead reader
	// closes too; a waiter must not, because its result may still arrive.
	closing   chan struct{}
	pipe      *os.File
	drainDone chan struct{}
	// bufBudget caps live NewBuffer bytes (0 = unlimited); bufBytes is the
	// current charge. See WithBufferBudget.
	bufBudget int64
	bufBytes  atomic.Int64
	// closeDone is closed once close has fully released the handle, so a
	// second concurrent Close waits for the first rather than returning while
	// workers are still being joined. closeErr is written before closeDone
	// closes, so every caller reports the same outcome.
	closeDone chan struct{}
	closeErr  error
	// drainExited is set, under mu, when drainPipe stops reading. After that
	// no completion can ever be delivered, so a new submission or waiter is
	// refused instead of parking forever.
	drainExited atomic.Bool
	// drainErr is why drainPipe stopped, when it stopped with the handle
	// still open. Stored before drainExited; see closedErr.
	drainErr atomic.Pointer[drainExitError]
	mu       sync.Mutex
	cgoMu    sync.RWMutex
	// pending maps a ticket to its waiter's channel. deliver, and drainPipe's
	// exit when it sends "handle closed", set the entry to nil as they send;
	// the waiter deletes it once it has collected (see collectLocked), so a
	// ticket being collected still reads as busy.
	pending map[uint64]chan callResult
	// waitChans holds empty result channels for reuse (guarded by mu). A
	// buffered channel of callResult is two allocations, the header and the
	// buffer, and they were the only two a Call made. A channel is recycled
	// only once it is empty and no longer referenced by pending: every send
	// happens under mu and replaces the channel's pending entry with nil
	// first, so nothing can send to one here. At most cap(sem) waiters exist
	// at once (each holds a permit), so the list never outgrows that.
	waitChans  []chan callResult
	completed  map[uint64]callResult
	semTickets map[uint64]struct{}
	// abandoned holds tickets whose owner was released by its context before
	// the engine finished. The permit stays in semTickets — the worker is still
	// busy — and deliver reclaims both the result and the permit when the
	// completion finally lands. abandonedCount mirrors len(abandoned) so
	// drainPipe skips locking mu on the normal path when nothing is abandoned.
	abandoned      map[uint64]struct{}
	abandonedCount atomic.Int32
	// parkedWaiters counts waiters blocked on their result channel that parked
	// with at most one call in flight, or two under SpinLowLatency. A delivery
	// to one readies it onto the reader's P, so drainPipe yields after it; with
	// none parked the reader keeps polling (see ticketReader.pollPause).
	parkedWaiters atomic.Int32
	// quietProcs caches quietAt(runtime.GOMAXPROCS(0)), whose read takes the
	// scheduler's global lock. drainPipe refreshes it every gomaxprocsRefresh.
	quietProcs atomic.Bool
	// lastProcs caches runtime.GOMAXPROCS(0) alongside quietProcs for
	// SpinLowLatency's 2-caller threshold (GOMAXPROCS >= 4).
	lastProcs atomic.Int32
	// spinPolicy is the handle's configured spin-wait policy (immutable after Open).
	spinPolicy SpinPolicy
	// takeIDs holds Rust buffer ids for large take() results until a waiter
	// consumes them. Kept off callResult so the completion channel stays the
	// same size as HEAD (a uint64 on that struct was +10% B/op on CallParallel).
	takeIDs map[uint64]uint64
	// inFlightIDs and inFlightIDCounts track in-flight jobs for Rust-backed
	// *Buffers by buffer ID (avoiding both *Buffer escape on Submit and any
	// lock/allocation in NewBuffer or Free).
	inFlightIDs      map[uint64]uint64
	inFlightIDCounts map[uint64]int32
	hasInFlightIDs   atomic.Bool
	// maxUncollected bounds uncollected completed results on this handle (0 = unlimited).
	maxUncollected int
	// uncollectedCh is signaled when completed results are claimed or discarded.
	uncollectedCh chan struct{}
	// stopCh is closed once as soon as the handle is closed or poisoned, waking
	// submitters parked on s.sem or s.maxUncollected immediately without waiting
	// for worker joins or drainDone.
	stopCh   chan struct{}
	stopOnce sync.Once
	// observer is the optional per-call telemetry callback (WithCallObserver).
	// Nil on unobserved handles, keeping GUSSET_FLAG_TELEMETRY clear.
	observer func(CallStats)
	// callTimings and pendingObserve are allocated and accessed only when
	// observer != nil (guarded by mu).
	callTimings    map[uint64]callTiming
	pendingObserve map[uint64]pendingObservation
}

// MaxInlineBytes is the 4 KiB inline copy limit for both ingress and egress (R16).
// Inputs up to MaxInlineBytes bytes are copied during Submit and Call; larger
// inputs must travel in a Rust-owned Buffer from NewBuffer (submitted via
// CallBuffer or Submit). On egress, results this size and under are copied onto
// the Go heap in drainPipe so a one-byte Call does not pay a Buffer wrapper and
// AddCleanup. Larger results keep take()'s Rust buffer id until a waiter consumes
// it: WaitBuffer wraps with no Go copy, Wait copies out and frees. Wrapping in
// drainPipe taxed Wait with a Buffer object it immediately destroyed (6 allocs/op
// vs 3).
const MaxInlineBytes = 4096

// Handle represents an active Gusset runtime session (I4).
type Handle struct {
	state   *handleState
	cleanup runtime.Cleanup
}

// backstopClosers bounds how many GC-backstop closes run at once.
//
// close blocks in cgo while Rust joins the handle's workers, and Go gives
// every goroutine blocked in cgo its own M, which it keeps afterwards: Go
// never returns idle Ms to the OS. One GC that found a burst of N dropped
// handles started N closes and left N threads behind for the life of the
// process. A close waiting here is a parked goroutine and holds no M, so a
// burst of any size now costs at most cap(backstopClosers). Explicit Close is
// not affected; this is only the leak backstop's path.
var backstopClosers = make(chan struct{}, 4)

func backstopClose(s *handleState) {
	backstopClosers <- struct{}{}
	defer func() { <-backstopClosers }()
	_ = s.close()
}

// setNonblock is syscall.SetNonblock, replaceable so a test can fail the call
// Open makes on the duplicated completion-pipe write end.
var setNonblock = syscall.SetNonblock

// Open opens a new Gusset handle with bounded concurrency (I4).
//
// A nil Option, a [WithPoolSize] outside 1 to [MaxPoolSize] and a negative
// [WithBufferBudget] are refused with an error matching [ErrBadArg]; see
// [Option].
func Open(opts ...Option) (*Handle, error) {
	cfg := handleConfig{poolSize: 4}
	for _, opt := range opts {
		if opt == nil {
			return nil, &Error{Code: ErrBadArg.Code, Msg: "nil Option passed to Open"}
		}
		opt(&cfg)
	}
	if cfg.poolSizeErr != nil {
		return nil, cfg.poolSizeErr
	}
	if cfg.maxUncollectedErr != nil {
		return nil, cfg.maxUncollectedErr
	}
	if cfg.spinPolicyErr != nil {
		return nil, cfg.spinPolicyErr
	}
	if cfg.bufferBudget < 0 {
		return nil, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer budget must not be negative (got %d); 0 means unlimited", cfg.bufferBudget)}
	}
	var allowedOpcodes []uint32
	if cfg.allowedOpcodesSet {
		if len(cfg.allowedOpcodes) == 0 {
			return nil, &Error{Code: ErrBadArg.Code, Msg: "allowed opcodes must not be empty"}
		}
		allowedOpcodes = make([]uint32, len(cfg.allowedOpcodes))
		copy(allowedOpcodes, cfg.allowedOpcodes)
		slices.Sort(allowedOpcodes)
		allowedOpcodes = slices.Compact(allowedOpcodes)
		if !opcodeAllowed(allowedOpcodes, cfg.defaultOpcode) {
			return nil, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("default opcode %d is not in allowed opcodes", cfg.defaultOpcode)}
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	// Duplicate write descriptor so Rust owns an independent OS descriptor.
	//
	// Dup does not carry close-on-exec over, and a child process that inherits
	// the write end keeps the pipe open after Rust closes its copy: drainPipe
	// never sees EOF and Close blocks until that child exits. ForkLock stops a
	// concurrent exec from forking between the dup and the flag.
	syscall.ForkLock.RLock()
	writeFD, err := syscall.Dup(int(w.Fd()))
	if err == nil {
		syscall.CloseOnExec(writeFD)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	_ = w.Close()
	if err := setNonblock(writeFD, true); err != nil {
		// Rust would get a blocking write end, and a full pipe would block a
		// worker inside write. Nothing else exists yet to unwind.
		_ = r.Close()
		_ = syscall.Close(writeFD)
		return nil, fmt.Errorf("gusset: set completion pipe non-blocking: %w", err)
	}

	openPoolSize := cfg.poolSize
	if cfg.spinPolicy == SpinLowCPU {
		openPoolSize |= ffi.OpenFlagNoSpin
	}
	hPtr, err := ffi.HandleOpen(openPoolSize, writeFD)
	if err != nil {
		_ = r.Close()
		_ = syscall.Close(writeFD)
		return nil, err
	}

	// Completions go through shared memory; the pipe only wakes a parked
	// reader. The ring reader needs non-blocking reads through the RawConn,
	// so without one it stays on the pipe.
	var ring ffi.Ring
	if _, rcErr := r.SyscallConn(); rcErr == nil && !cfg.pipeOnly {
		ring, err = ffi.HandleRing(hPtr)
		if err != nil {
			_ = ffi.HandleClose(hPtr) // owns and closes writeFD
			_ = r.Close()
			return nil, err
		}
	}

	callFlags := cfg.callFlags | ffi.FlagInlineCompletion | ffi.FlagInlineError | ffi.FlagTakeCopyOut
	if cfg.observer != nil {
		callFlags |= ffi.FlagTelemetry
	}

	state := &handleState{
		ptr:            hPtr,
		callFlags:      callFlags,
		defaultOpcode:  cfg.defaultOpcode,
		allowedOpcodes: allowedOpcodes,
		traceExtractor: cfg.traceExtractor,
		spinPolicy:     cfg.spinPolicy,
		bufBudget:      cfg.bufferBudget,
		sem:            make(chan struct{}, cfg.poolSize),
		ring:           ring,
		pipe:           r,
		closing:        make(chan struct{}),
		drainDone:      make(chan struct{}),
		closeDone:      make(chan struct{}),
		pending:        make(map[uint64]chan callResult),
		waitChans:      make([]chan callResult, 0, cfg.poolSize),
		completed:      make(map[uint64]callResult),
		semTickets:     make(map[uint64]struct{}),
		abandoned:      make(map[uint64]struct{}),
		takeIDs:        make(map[uint64]uint64),
		maxUncollected: func() int {
			if cfg.maxUncollectedSet {
				return cfg.maxUncollected
			}
			return DefaultMaxUncollected
		}(),
		uncollectedCh: make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		observer:      cfg.observer,
	}
	if cfg.observer != nil {
		state.callTimings = make(map[uint64]callTiming)
		state.pendingObserve = make(map[uint64]pendingObservation)
	}

	procs := runtime.GOMAXPROCS(0)
	state.quietProcs.Store(quietAt(procs))
	state.lastProcs.Store(int32(procs))

	h := &Handle{state: state}

	// Register AddCleanup backstop (logs if app forgot to close).
	// Because drainPipe receives state and not h, h can be garbage collected
	// if the application drops all references to it without calling Close().
	//
	// close runs on its own goroutine. The runtime runs the cleanups of one
	// queued block one after another, and close joins worker threads —
	// unbounded for an engine that never calls JobContext::check — so running it
	// inline stalled every cleanup queued behind it, Gusset's own Buffer
	// backstops included.
	h.cleanup = runtime.AddCleanup(h, func(s *handleState) {
		slog.Warn("gusset: handle was garbage collected without explicit Close()")
		go backstopClose(s)
	}, state)

	// Start pipe reader goroutine (parks on netpoller)
	go drainPipe(state)

	return h, nil
}

// Close cancels pending work, joins the pool, and releases resources.
//
// The join is bounded by the Rust close budget (30s). Workers that have
// already finished, or that observe cancellation, are joined and Close
// returns nil. A worker that never returns produces an error instead of
// wedging the caller; the Rust pool stays allocated until that worker exits,
// so the error is not permission to treat the engine's memory as freed.
func (h *Handle) Close() error {
	if h == nil || h.state == nil {
		return ErrNilHandle
	}
	h.cleanup.Stop()
	err := h.state.close()
	runtime.KeepAlive(h)
	return err
}

// CloseContext cancels pending work, begins joining the pool, and waits for
// teardown to finish or for ctx to expire, whichever comes first.
//
// Like [Handle.Close], CloseContext signals shutdown to all parked callers
// immediately via the closing broadcast channel. If ctx expires before the
// Rust worker join completes, CloseContext returns ctx.Err() while the
// background teardown goroutine continues owning Rust handle cleanup and cgoMu
// exclusion safely within Rust's close join budget (30s).
func (h *Handle) CloseContext(ctx context.Context) error {
	if h == nil || h.state == nil {
		return ErrNilHandle
	}
	if ctx == nil {
		return ErrNilContext
	}
	h.cleanup.Stop()
	err := h.state.closeContext(ctx)
	runtime.KeepAlive(h)
	return err
}

func (s *handleState) close() error {
	if s.closed.Swap(true) {
		<-s.closeDone
		return s.closeErr
	}
	s.beginStop()
	return s.finishClose()
}

// beginStop wakes everyone the close must not strand: waiters through closing,
// parked submitters through stopCh. Only the caller that won closed.Swap runs it.
func (s *handleState) beginStop() {
	close(s.closing)
	s.signalStop()
}

func (s *handleState) closeContext(ctx context.Context) error {
	if !s.closed.Swap(true) {
		s.beginStop()
		go func() {
			_ = s.finishClose()
		}()
	}
	select {
	case <-s.closeDone:
		return s.closeErr
	case <-ctx.Done():
	}
	// select picks at random when both are ready, and an error here means the
	// teardown is still running. If it has finished, say so.
	select {
	case <-s.closeDone:
		return s.closeErr
	default:
		return ctx.Err()
	}
}

func (s *handleState) finishClose() error {
	var err error
	defer func() {
		s.closeErr = err
		close(s.closeDone)
	}()

	// 1. Cancel in-flight jobs in Rust memory (R9, I3)
	s.cgoMu.RLock()
	if s.ptr.Valid() {
		_ = ffi.CancelAll(s.ptr)
	}
	s.cgoMu.RUnlock()

	// 2. Wait for all active CGO operations to finish, free any unclaimed take
	// buffers while s.ptr is still valid, and close the Rust handle.
	// Once cgoMu.Lock() is acquired after s.closed is true, no enterCgo() can
	// succeed: every in-flight submitInput has already inserted into semTickets
	// and released cgoMu, and drainPipe cannot call ffi.Take to create any new
	// non-zero takeID.
	s.cgoMu.Lock()
	s.mu.Lock()
	toFree := s.takeUnclaimedLocked()
	s.mu.Unlock()
	for _, id := range toFree {
		if id != 0 && s.ptr.Valid() {
			_ = ffi.BufFree(s.ptr, id)
		}
	}
	err = ffi.HandleClose(s.ptr)
	s.ptr = ffi.Handle{}
	s.cgoMu.Unlock()

	// 3. Stop the drain reader. It used to wait for EOF, which needs every
	// copy of the write end closed: a child forked outside Go's ForkLock (from
	// Rust or C) that inherited it, or a panic inside gusset_handle_close
	// before it closed the descriptor, left Close — and every concurrent
	// Close and every Submit parked on a permit — blocked forever. The workers
	// are joined by now and any ticket still unread would be answered
	// "closed" anyway, so a read deadline ends the reader either way.
	_ = s.pipe.SetReadDeadline(time.Now())
	<-s.drainDone
	_ = s.pipe.Close()

	// 4. Drain any remaining permits from untaken submitted tickets and clear
	// any inline completions delivered before drainPipe exited.
	// semTickets covers abandoned tickets too: their permits were deliberately
	// left with the work, and the work is over now that the pool has joined.
	s.mu.Lock()
	_ = s.takeUnclaimedLocked()
	s.clearAbandonedLocked()
	if s.callTimings != nil {
		clear(s.callTimings)
	}
	if s.pendingObserve != nil {
		clear(s.pendingObserve)
	}
	for ticket := range s.semTickets {
		delete(s.semTickets, ticket)
		<-s.sem
	}
	clear(s.inFlightIDs)
	clear(s.inFlightIDCounts)
	s.hasInFlightIDs.Store(false)
	s.mu.Unlock()

	return err
}

// shutdownCause reports a cancellation caused by Shutdown as ErrShutdown.
//
// Shutdown cancels every job through the same flag a caller's cancel uses, and
// an engine reports it in its own words ("cancelled: Explicit"), which matched
// context.Canceled. A caller whose context is still live did not cancel
// anything; telling it so would send it retrying work the runtime is refusing.
func shutdownCause(ctx context.Context, err error) error {
	if shutdownStarted.Load() && ctx.Err() == nil && errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w (%v)", ErrShutdown, err)
	}
	return err
}

func (s *handleState) isBufInFlight(id uint64) bool {
	if !s.hasInFlightIDs.Load() {
		return false
	}
	s.mu.Lock()
	n := s.inFlightIDCounts[id]
	s.mu.Unlock()
	return n > 0
}

// enterCgo takes cgoMu for reading without ever blocking, and only while the
// handle is open. On true the caller holds the read lock and must RUnlock.
//
// Only close takes cgoMu exclusively, and it sets closed first. A reader that
// passed an earlier closed check and then called RLock parked behind close's
// worker join (up to the 30s budget), ignoring its own context. TryRLock
// fails exactly when that writer is holding or waiting, which is exactly
// "closing".
func (s *handleState) enterCgo() bool {
	if s.closed.Load() || !s.cgoMu.TryRLock() {
		return false
	}
	if s.closed.Load() || !s.ptr.Valid() {
		s.cgoMu.RUnlock()
		return false
	}
	return true
}

func (s *handleState) markAbandonedLocked(ticket uint64) {
	if _, already := s.abandoned[ticket]; !already {
		s.abandoned[ticket] = struct{}{}
		s.abandonedCount.Add(1)
	}
}

func (s *handleState) clearAbandonedLocked() {
	if len(s.abandoned) > 0 {
		s.abandoned = make(map[uint64]struct{})
		s.abandonedCount.Store(0)
	}
}

func (s *handleState) releaseInFlightIDLocked(ticket uint64) {
	if len(s.inFlightIDs) == 0 {
		return
	}
	if id, ok := s.inFlightIDs[ticket]; ok {
		delete(s.inFlightIDs, ticket)
		if s.inFlightIDCounts[id] <= 1 {
			delete(s.inFlightIDCounts, id)
		} else {
			s.inFlightIDCounts[id]--
		}
		if len(s.inFlightIDs) == 0 {
			s.hasInFlightIDs.Store(false)
		}
	}
}

func (s *handleState) consumeAbandoned(ticket uint64) (abandoned bool, readied bool) {
	s.mu.Lock()
	if _, gone := s.abandoned[ticket]; !gone {
		s.mu.Unlock()
		return false, false
	}
	s.releaseInFlightIDLocked(ticket)
	delete(s.abandoned, ticket)
	s.abandonedCount.Add(-1)
	heldPermit := false
	if _, held := s.semTickets[ticket]; held {
		delete(s.semTickets, ticket)
		heldPermit = true
	}
	s.mu.Unlock()
	if heldPermit {
		// Never blocks: the permit for this ticket is held by definition.
		<-s.sem
	}
	return true, heldPermit
}

// signalStop closes stopCh once to wake any submitter parked on s.sem or
// s.maxUncollected when the handle begins closing or becomes poisoned.
func (s *handleState) signalStop() {
	if s.stopCh != nil {
		s.stopOnce.Do(func() {
			close(s.stopCh)
		})
	}
}

// latchPoisoned records that the handle is poisoned (I2/R10) and wakes any
// submitter parked on permits or uncollected backpressure.
func (s *handleState) latchPoisoned() {
	s.poisoned.Store(true)
	s.signalStop()
}
