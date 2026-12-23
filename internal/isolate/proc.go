package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

// closeBudget matches the in-process Close join budget (DECISIONS
// 2026-09-30). Out of process the budget can end in a kill: the worker's
// memory is its own, so ending it frees nothing the host still reads.
const closeBudget = 30 * time.Second

// ErrBufferUnsupported is Submit's answer to a *gusset.Buffer. A Buffer is
// Rust memory in this process; carrying one to a worker needs the shared
// memory transport the spike stands in for.
var ErrBufferUnsupported = errors.New("isolate: *gusset.Buffer input needs a shared-memory transport; pass []byte")

// errNilCommand is Start's answer to a nil *exec.Cmd.
var errNilCommand = errors.New("isolate: nil command")

// errProcClosed is what a waiter released by Close gets, with the text an
// in-process waiter released by the drain reader sees.
var errProcClosed error = &remoteError{msg: "gusset: handle closed", base: gusset.ErrClosed}

// waitDelay bounds cmd.Wait once the worker is dead: a grandchild that
// inherited one of the worker's stderr or stdout pipes cannot hold it open.
const waitDelay = 500 * time.Millisecond

// protocolDrain is how long the process reaper waits, after the worker has
// exited, for the protocol reader to finish on its own. A clean exit closes
// the write end and the reader sees EOF inside this window. Past it, a
// grandchild still holding the write end would leave every waiter parked,
// so the reaper unblocks the read. The reader then takes one more pass so
// bytes already queued are not discarded for that deadline. The window
// restarts while frames are still being delivered: it ends only after a
// whole protocolDrain in which none was. That is bounded, because no ticket
// is registered once the worker has exited (refusalLocked), so at most the
// tickets in flight at the exit can each buy one more window.
const protocolDrain = 200 * time.Millisecond

// queuedFrameProbe is the read deadline after that unblock, re-armed after
// each frame it delivers. Bytes already in the pipe return immediately; the
// probe only expires once no frame has arrived for this long, which is the
// grandchild still holding the write end.
const queuedFrameProbe = 50 * time.Millisecond

// cancelSendBudget bounds Wait's best-effort cancel. context.Background has
// no deadline and no Done channel, so a cancel that acquired the write lock
// on a full stdin pipe would block inside the write until Close and pin the
// lock for the life of the Proc. One second still lands the frame when the
// pipe is only briefly full. It is not the 24h poller arm, and a write that
// actually hits it poisons the Proc instead of holding the lock.
const cancelSendBudget = time.Second

// statsQueryTimeout bounds an on-demand AllocStats query over the control pipe.
const statsQueryTimeout = 200 * time.Millisecond

// EnvProtocolFD names the environment variable Start sets for the worker: the
// descriptor number of the pipe the worker writes its protocol frames to. The
// protocol is off stdout so an engine's own prints (println!, a log line)
// cannot corrupt the framing.
const EnvProtocolFD = "GUSSET_ISOLATE_PROTOCOL_FD"

// EnvControlInFD and EnvControlOutFD name the environment variables Start sets
// for the dedicated control pipe pair carrying lightweight heartbeats and
// worker AllocStats frames, isolated from the data pipes so large writes never
// starve liveness checks.
const (
	EnvControlInFD   = "GUSSET_ISOLATE_CTRL_IN_FD"
	EnvControlOutFD  = "GUSSET_ISOLATE_CTRL_OUT_FD"
	envMaxInputBytes = "GUSSET_ISOLATE_MAX_INPUT_BYTES"
)

// ProtocolOut is the worker half's writer for Serve: the protocol pipe Start
// passed this process. Stdout stays the engine's own.
func ProtocolOut() (*os.File, error) {
	v := os.Getenv(EnvProtocolFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("isolate: %s=%q is not a protocol descriptor; was this process started by isolate.Start?", EnvProtocolFD, v)
	}
	// os.NewFile returns nil only for a negative descriptor, which fd < 3
	// already refused.
	f := os.NewFile(uintptr(fd), "gusset-protocol")
	// The descriptor is inherited from Start with close-on-exec clear, so an
	// engine that execs would leave it open in the child and the host would
	// never see EOF. Closing it in this process is not what we want: Serve
	// still writes it. CLOEXEC drops it only across exec.
	syscall.CloseOnExec(fd)
	return f, nil
}

// ControlPipes opens the worker half of the dedicated control pipe pair passed
// by Start via EnvControlInFD and EnvControlOutFD. When neither environment
// variable is set (e.g. a unit test calling Serve directly on in-memory
// buffers), it returns ok=false, err=nil.
func ControlPipes() (in, out *os.File, ok bool, err error) {
	vin := os.Getenv(EnvControlInFD)
	vout := os.Getenv(EnvControlOutFD)
	if vin == "" && vout == "" {
		return nil, nil, false, nil
	}
	inFD, err := strconv.Atoi(vin)
	if err != nil || inFD < 3 {
		return nil, nil, false, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlInFD, vin)
	}
	outFD, err := strconv.Atoi(vout)
	if err != nil || outFD < 3 {
		return nil, nil, false, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlOutFD, vout)
	}
	syscall.CloseOnExec(inFD)
	syscall.CloseOnExec(outFD)
	_ = syscall.SetNonblock(inFD, true)
	_ = syscall.SetNonblock(outFD, true)
	in = os.NewFile(uintptr(inFD), "gusset-ctrl-in")
	out = os.NewFile(uintptr(outFD), "gusset-ctrl-out")
	return in, out, true, nil
}

// StartOption configures Start.
type StartOption func(*startConfig) error

type startConfig struct {
	maxInput int
}

// WithMaxInputBytes configures the maximum []byte request size accepted by
// Proc.Call and Proc.Submit. n must be in [1, gusset.MaxBufferBytes].
func WithMaxInputBytes(n int) StartOption {
	return func(cfg *startConfig) error {
		if n < 1 || n > gusset.MaxBufferBytes {
			return fmt.Errorf("isolate: MaxInputBytes %d outside [1, %d]", n, gusset.MaxBufferBytes)
		}
		cfg.maxInput = n
		return nil
	}
}

type result struct {
	out []byte
	err error
}

type ticketState struct {
	res       *result
	waiter    chan result
	abandoned bool
	// cancelled is set when Wait gave the ticket up and sent the cancel
	// frame. Discard abandons without cancelling and is not counted: the
	// work it left behind is expected to run on.
	cancelled bool
}

// Proc is the out-of-process Handle: the Caller contract served by a worker
// process running Serve. It keeps the in-process semantics a caller can
// observe — one waiter per ticket, a deadline that bounds the caller and not
// the work, abandoned and discarded tickets spent, poison latched after a
// panic, permits returned when a result lands — and adds one: a worker that
// dies, of anything, poisons this Proc and leaves the host running.
type Proc struct {
	cmd       *exec.Cmd
	transport Transport
	maxInput  int
	sem       chan struct{}

	mu       sync.Mutex
	next     uint64
	tickets  map[uint64]*ticketState
	closed   bool
	poisoned bool
	dead     error // latched worker exit; nil while it runs
	waitErr  error // cmd.Wait's result; published before procExited is closed

	// frames counts frames the reader has delivered. waitProc restarts its
	// drain window while it moves.
	frames atomic.Uint64

	readerDone chan struct{}
	procExited chan struct{} // closed after the one cmd.Wait returns
	closeDone  chan struct{}
	closeErr   error

	// Control-channel state: heartbeat loop and on-demand AllocStats queries.
	ctrlStop     chan struct{}
	ctrlStopOnce sync.Once
	ctrlDone     chan struct{}
	statsReq     chan chan gusset.AllocStats
	statsMu      sync.Mutex
	lastStats    gusset.AllocStats

	// retire is a buffer-1 signal for a supervisor, nil when this Proc has
	// none. deliver, poisonStream, and heartbeat send once under mu. The
	// supervisor's goroutine kills; the goroutine inside writeLocked does not.
	retire      chan struct{}
	retireSent  bool
	retireCause string

	// pgid is the process group start created for the worker (its own pid),
	// or 0 when the group is not one this package owns. killTree signals it
	// only when it is set.
	pgid int

	// stall is the supervisor's liveness bound, 0 when there is none.
	// stallArmed is true while a judgement timer is pending, so a ticket
	// that is dropped and re-abandoned cannot stack a second one.
	// stallTimer holds the active timer so Close, retirement, and reader exit
	// stop it immediately rather than leaking it until expiry.
	stall      time.Duration
	stallArmed bool
	stallTimer *time.Timer

	// killGate is a test seam: when set, killIfAlive runs it before it looks at
	// whether the worker has exited. It lets a test hold the reader until
	// waitProc has reaped the leader, the order in which killIfAlive skips the
	// kill and the group is left to whoever else kills it. Nil outside tests;
	// atomic because the reader is already running when a test sets it.
	killGate atomic.Pointer[func()]

	// sendFailGate is a test seam: submitCounted runs it after a failed send
	// has released its ticket and permit, before it decides what to return. It
	// lets a test make the reader finish at that point, the order in which the
	// caller's deadline and the worker's exit are both ready. Nil outside
	// tests; atomic for the same reason as killGate.
	sendFailGate atomic.Pointer[func()]
}

// Start runs cmd as a worker. cmd must run Serve reading its stdin and
// writing ProtocolOut; Start owns stdin and appends the protocol pipe and
// dedicated control pipe pair to cmd.ExtraFiles, naming their descriptors in
// EnvProtocolFD, EnvControlInFD, and EnvControlOutFD. Existing entries are
// replaced, so a factory that copied a previous command's environment cannot
// leave the child pointed at dead descriptors. cmd.Stdout and cmd.Stderr stay
// as the caller set them. ctx bounds the handshake only: a worker that has not
// announced itself by then is killed.
func Start(ctx context.Context, cmd *exec.Cmd, opts ...StartOption) (*Proc, error) {
	return start(ctx, cmd, nil, 0, opts...)
}

// start is Start with an optional supervisor signal. retire is nil for a Proc
// that poisons in place. waitProc is the only cmd.Wait after a successful
// return; the handshake failure path reaps the process that never became a
// Proc. stall is the supervisor's StallTimeout; 0 turns the liveness rule off,
// as it is for a bare Proc.
func start(ctx context.Context, cmd *exec.Cmd, retire chan struct{}, stall time.Duration, opts ...StartOption) (*Proc, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if cmd == nil {
		return nil, errNilCommand
	}
	cfg := startConfig{maxInput: defaultMaxInlineInput}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(&cfg); err != nil {
				return nil, err
			}
		}
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdin, ok := stdinPipe.(*os.File)
	if !ok {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("isolate: stdin pipe is %T, want *os.File", stdinPipe)
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	ctrlChildRd, ctrlHostWr, err := os.Pipe()
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		_ = stdin.Close()
		return nil, err
	}
	ctrlHostRd, ctrlChildWr, err := os.Pipe()
	if err != nil {
		_ = ctrlChildRd.Close()
		_ = ctrlHostWr.Close()
		_ = rd.Close()
		_ = wr.Close()
		_ = stdin.Close()
		return nil, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	// Drop every previous value, then append the descriptors this Start just
	// created. Getenv returns the first match, so a stale entry left in front
	// would win over one appended after it.
	protoFD := 3 + len(cmd.ExtraFiles)
	ctrlInFD := protoFD + 1
	ctrlOutFD := protoFD + 2
	cmd.Env = replaceEnv(cmd.Env, EnvProtocolFD, strconv.Itoa(protoFD))
	cmd.Env = replaceEnv(cmd.Env, EnvControlInFD, strconv.Itoa(ctrlInFD))
	cmd.Env = replaceEnv(cmd.Env, EnvControlOutFD, strconv.Itoa(ctrlOutFD))
	cmd.Env = replaceEnv(cmd.Env, envMaxInputBytes, strconv.Itoa(cfg.maxInput))
	cmd.ExtraFiles = append(cmd.ExtraFiles, wr, ctrlChildRd, ctrlChildWr)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	ownProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close() // the child holds the only ends that matter
	_ = ctrlChildRd.Close()
	_ = ctrlChildWr.Close()
	if err != nil {
		_ = ctrlHostRd.Close()
		_ = ctrlHostWr.Close()
		_ = rd.Close()
		_ = stdin.Close()
		return nil, err
	}
	br := bufio.NewReader(rd)

	hello := make(chan error, 1)
	var h response
	go func() { hello <- readResponse(br, maxResponseFrame, &h) }()
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && (h.Op != opHello || h.Version != protocolVersion) {
		err = fmt.Errorf("isolate: worker announced op %q version %d, want %q version %d", h.Op, h.Version, opHello, protocolVersion)
	}
	if err == nil && (h.PoolSize < 1 || h.PoolSize > gusset.MaxPoolSize) {
		err = fmt.Errorf("isolate: worker announced pool size %d outside [1, %d]", h.PoolSize, gusset.MaxPoolSize)
	}
	pgid := ownedGroup(cmd)
	if err != nil {
		killTree(cmd, pgid)
		_ = ctrlHostRd.Close()
		_ = ctrlHostWr.Close()
		_ = rd.Close()
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("isolate: worker handshake: %w", err)
	}

	tr := newPipeTransport(stdin, rd, br, ctrlHostWr, ctrlHostRd)
	p := &Proc{
		cmd:        cmd,
		transport:  tr,
		maxInput:   cfg.maxInput,
		sem:        make(chan struct{}, h.PoolSize),
		tickets:    make(map[uint64]*ticketState),
		readerDone: make(chan struct{}),
		procExited: make(chan struct{}),
		closeDone:  make(chan struct{}),
		ctrlStop:   make(chan struct{}),
		ctrlDone:   make(chan struct{}),
		statsReq:   make(chan chan gusset.AllocStats),
		retire:     retire,
		stall:      stall,
		pgid:       pgid,
	}
	// Exactly one goroutine calls cmd.Wait. It runs beside the reader: Wait
	// is what starts WaitDelay, and a grandchild holding the protocol write
	// end would otherwise keep readFrame from ever returning, so Wait would
	// never be reached.
	go p.waitProc()
	go p.controlLoop()
	go p.read()
	return p, nil
}

func (p *Proc) stopControl() {
	if p.ctrlStop != nil {
		p.ctrlStopOnce.Do(func() { close(p.ctrlStop) })
	}
	if p.transport != nil {
		_ = p.transport.CloseControl()
	}
}

func (p *Proc) setLastStats(st gusset.AllocStats) {
	p.statsMu.Lock()
	p.lastStats = st
	p.statsMu.Unlock()
}

func (p *Proc) getLastStats() gusset.AllocStats {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.lastStats
}

// controlLoop owns the host side of the dedicated control channel: it serves
// on-demand AllocStats queries and, when supervised with a positive
// StallTimeout, sends periodic heartbeat pings to detect both frozen workers
// and wedged engine threads even while pool permits remain free.
func (p *Proc) controlLoop() {
	defer close(p.ctrlDone)
	if p.transport == nil || !p.transport.HasControl() {
		return
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	defer loopCancel()
	go func() {
		select {
		case <-p.ctrlStop:
			loopCancel()
		case <-loopCtx.Done():
		}
	}()

	var seq uint64
	doPing := func(timeout time.Duration) (ctrlPong, error) {
		seq++
		pctx, cancel := context.WithTimeout(loopCtx, timeout)
		defer cancel()
		pong, err := p.transport.Ping(pctx, seq)
		if err == nil {
			p.setLastStats(gusset.AllocStats{
				LiveBytes:  pong.LiveBytes,
				PeakBytes:  pong.PeakBytes,
				AllocCount: pong.AllocCount,
			})
		}
		return pong, err
	}

	var tickC <-chan time.Time
	var ticker *time.Ticker
	if p.retire != nil && p.stall > 0 {
		interval := p.stall / 4
		if interval < 15*time.Millisecond {
			interval = 15 * time.Millisecond
		}
		if interval > time.Second {
			interval = time.Second
		}
		if interval > p.stall {
			interval = p.stall
		}
		ticker = time.NewTicker(interval)
		defer ticker.Stop()
		tickC = ticker.C
	}

	for {
		select {
		case <-p.ctrlStop:
			return
		case reply := <-p.statsReq:
			_, err := doPing(statsQueryTimeout)
			if err != nil {
				if loopCtx.Err() != nil {
					reply <- gusset.AllocStats{}
					return
				}
				reply <- p.getLastStats()
			} else {
				reply <- p.getLastStats()
			}
		case <-tickC:
			pong, err := doPing(p.stall)
			if loopCtx.Err() != nil {
				return
			}
			if err != nil {
				p.mu.Lock()
				if !p.closed && p.dead == nil && !p.exited() {
					p.notifyRetireLocked("unresponsive")
				}
				p.mu.Unlock()
				return
			}
			if pong.OldestCancelledNS >= uint64(p.stall) {
				p.mu.Lock()
				if !p.closed && p.dead == nil && !p.exited() {
					p.notifyRetireLocked("unresponsive")
				}
				p.mu.Unlock()
				return
			}
		}
	}
}

// AllocStats returns the worker process's current Rust allocator statistics
// queried over the dedicated control pipe, or a zero AllocStats once the
// worker has closed or exited.
func (p *Proc) AllocStats() gusset.AllocStats {
	if p == nil {
		return gusset.AllocStats{}
	}
	p.mu.Lock()
	inactive := p.closed || p.dead != nil || p.exited()
	p.mu.Unlock()
	if inactive {
		return gusset.AllocStats{}
	}
	if p.transport != nil && p.transport.HasControl() && p.statsReq != nil && p.ctrlDone != nil {
		reply := make(chan gusset.AllocStats, 1)
		select {
		case p.statsReq <- reply:
			select {
			case st := <-reply:
				return st
			case <-p.ctrlDone:
				return gusset.AllocStats{}
			}
		case <-p.ctrlDone:
			return gusset.AllocStats{}
		}
	}
	return p.getLastStats()
}

// waitProc is the only cmd.Wait after a successful Start. Once the worker
// has exited, it gives the reader protocolDrain to deliver frames already
// written, restarting that window while frames keep arriving, then unblocks
// a read that cannot reach EOF.
func (p *Proc) waitProc() {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.waitErr = err
	p.mu.Unlock()
	close(p.procExited)

	seen := p.frames.Load()
	timer := time.NewTimer(protocolDrain)
	defer timer.Stop()
	for {
		select {
		case <-p.readerDone:
			return
		case <-timer.C:
		}
		if n := p.frames.Load(); n != seen {
			seen = n
			timer.Reset(protocolDrain)
			continue
		}
		_ = p.transport.UnblockRecv()
		return
	}
}

// read delivers results until the protocol stream ends, then latches the
// worker's death and releases every waiter with it. It does not call
// cmd.Wait; waitProc owns that, including after a Kill from this loop.
func (p *Proc) read() {
	var cause error
	var resp response
	for {
		err := p.transport.Recv(&resp)
		if err != nil {
			cause = err
			p.killIfAlive()
			break
		}
		if !p.deliver(resp) {
			cause = fmt.Errorf("isolate: worker answered unknown id %d", resp.ID)
			p.killIfAlive()
			break
		}
		p.frames.Add(1)
	}
	p.stopControl()
	_ = p.transport.Close()
	if p.ctrlDone != nil {
		<-p.ctrlDone
	}
	<-p.procExited

	p.mu.Lock()
	p.stopStallLocked()
	waitErr := p.waitErr
	if !p.closed {
		p.dead = workerExitError(cause, waitErr)
	}
	for id, t := range p.tickets {
		if t.waiter != nil {
			err := p.dead
			if err == nil {
				err = errProcClosed
			}
			t.waiter <- result{err: err}
		}
		// A stored result is finished work: Wait still returns it, as a
		// poisoned in-process handle delivers one (DECISIONS 2026-09-22). Its
		// permit came back when it was stored. Close drops it.
		if t.res != nil && !t.abandoned && !p.closed {
			continue
		}
		delete(p.tickets, id)
	}
	p.mu.Unlock()
	close(p.readerDone)
}

// exited reports whether waitProc has reaped the worker. waitErr is published
// under mu before procExited is closed, so a caller holding mu that sees true
// also sees it.
func (p *Proc) exited() bool {
	if p.procExited == nil {
		return false
	}
	select {
	case <-p.procExited:
		return true
	default:
		return false
	}
}

// killIfAlive ends a worker that is still running after the protocol stream
// failed. A worker that has already exited is reaped by waitProc; Kill here
// would only race that Wait.
func (p *Proc) killIfAlive() {
	if gate := p.killGate.Load(); gate != nil {
		(*gate)()
	}
	if !p.exited() {
		p.killTree()
	}
}

// ownProcessGroup puts the worker in a process group of its own, so a kill can
// reach the helpers it spawned and not only the worker. A command that already
// asked for a session (Setsid) is its own group leader and is left alone; one
// that asked to join another group (Pgid != 0) keeps that choice, and
// ownedGroup then reports no group this package may signal.
//
// Setpgid takes the worker out of the host's foreground process group. A
// terminal's Ctrl-C (SIGINT) and job-control signals go to the foreground
// group, so they no longer reach the worker directly: it learns the host is
// going away from EOF on stdin, and the host's Close or a retirement ends it.
func ownProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Setsid || cmd.SysProcAttr.Pgid != 0 {
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

// ownedGroup is the process group id killTree may signal: the started worker's
// own pid, when this package or the caller made it a group leader. It is 0
// when the pid is unknown, is 1 or less, or is the host's own group. A group
// signal to any of those is never sent.
func ownedGroup(cmd *exec.Cmd) int {
	if cmd.Process == nil || cmd.SysProcAttr == nil {
		return 0
	}
	if !cmd.SysProcAttr.Setsid && !(cmd.SysProcAttr.Setpgid && cmd.SysProcAttr.Pgid == 0) {
		return 0
	}
	pid := cmd.Process.Pid
	if pid <= 1 || pid == syscall.Getpgrp() {
		return 0
	}
	return pid
}

// killTree ends the worker and everything left in its group. The leader is
// always killed; the group only when pgid is one ownedGroup vouched for.
func killTree(cmd *exec.Cmd, pgid int) {
	if pgid > 1 && pgid != syscall.Getpgrp() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// killTree is the supervisor's and Close's kill. After the leader has exited
// the group may still hold descendants, and that is what the group signal is
// for. A group keeps its id from being reused only while it has members: once
// the leader is reaped and the group is empty, the number is free, and a signal
// sent then could reach an unrelated group given the same id (DECISIONS
// 2026-11-07 and 2026-11-08). Callers therefore signal soon after the exit and
// never hold a group id for later.
func (p *Proc) killTree() {
	killTree(p.cmd, p.pgid)
}

// workerExitError reports a worker that ended while the Proc was open. It
// matches gusset.ErrPoisoned: like a handle whose job panicked, this one takes
// no more work, and the recovery is the same — Close it and start another.
func workerExitError(cause, waitErr error) error {
	state := "exited"
	if waitErr != nil {
		state = waitErr.Error()
	}
	msg := "worker process " + state
	if cause != nil && !errors.Is(cause, io.EOF) {
		msg += " (" + cause.Error() + ")"
	}
	return &gusset.Error{
		Code: gusset.ErrPoisoned.Code,
		Msg:  msg + "; Close it and start a new worker",
	}
}

func (p *Proc) deliver(resp response) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tickets[resp.ID]
	if !ok || t.res != nil {
		return false
	}
	// The work has stopped, so its permit comes back whether or not anyone
	// has waited (DECISIONS 2026-09-30), abandoned tickets included (I4).
	<-p.sem
	res := result{out: resp.Out}
	if resp.Err != nil {
		res.err = resp.Err.decode()
		if errors.Is(res.err, gusset.ErrPanic) || errors.Is(res.err, gusset.ErrPoisoned) {
			p.poisoned = true
			// Once per generation. A later ErrPoisoned from a sibling job is
			// the same retirement, not another signal.
			p.notifyRetireLocked("engine poison")
		}
	}
	switch {
	case t.abandoned:
		delete(p.tickets, resp.ID)
	case t.waiter != nil:
		t.waiter <- res
		delete(p.tickets, resp.ID)
	default:
		t.res = &res
	}
	return true
}

// Call submits in and waits for its result.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	ticket, err := p.submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx, ticket)
}

// Submit sends a job to the worker and returns its ticket. in is []byte (up to
// the configured MaxInputBytes ceiling, defaulting to defaultMaxInlineInput) or
// nil. *gusset.Buffer returns ErrBufferUnsupported until iceoryx2-go ships.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil || p.sem == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	payload, err := decodeInput(in)
	if err != nil {
		return 0, err
	}
	return p.submit(ctx, payload)
}

func decodeInput(in any) ([]byte, error) {
	switch v := in.(type) {
	case []byte:
		return v, nil
	case nil:
		return nil, nil
	case *gusset.Buffer:
		if v == nil {
			return nil, gusset.ErrNilBuffer
		}
		return nil, ErrBufferUnsupported
	default:
		return nil, errors.New("gusset: input must be []byte or *Buffer")
	}
}

func (p *Proc) submit(ctx context.Context, in []byte) (uint64, error) {
	id, _, err := p.submitCounted(ctx, in)
	return id, err
}

func (p *Proc) inputLimit() int {
	if p.maxInput > 0 {
		return p.maxInput
	}
	return defaultMaxInlineInput
}

// submitCounted is submit that also says whether the request was certainly not
// written to the worker. unsent is true for every refusal before the frame is
// sent (closed, dead, poisoned, a context that ended while queued for a permit,
// an oversized input). It is false once a write began, because a write that
// failed may still have delivered bytes. A supervisor retries on a replacement
// only when unsent is true.
func (p *Proc) submitCounted(ctx context.Context, in []byte) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	if len(in) > p.inputLimit() {
		return 0, true, gusset.ErrInputTooLarge
	}
	req := request{Op: opSubmit, In: in}
	if err := readContext(ctx, &req); err != nil {
		return 0, true, err
	}

	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, true, ctx.Err()
	case <-p.readerDone:
		return 0, true, p.refusal()
	}
	// Stamped after the permit wait, so time queued here is not handed to
	// the worker as time the job may still run (R9, I3).
	req.TimeoutNS = relativeTimeout(ctx)

	p.mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.mu.Unlock()
		<-p.sem
		return 0, true, err
	}
	if p.next >= supervisorIDCeiling-1 {
		p.mu.Unlock()
		<-p.sem
		return 0, true, errTicketSpace
	}
	p.next++
	req.ID = p.next
	p.tickets[req.ID] = &ticketState{}
	p.mu.Unlock()

	if err := p.send(ctx, &req); err != nil {
		p.mu.Lock()
		if t, ok := p.tickets[req.ID]; ok && t.res == nil {
			if t.waiter != nil {
				t.waiter <- result{err: err}
				t.waiter = nil
			}
			delete(p.tickets, req.ID)
			<-p.sem
		}
		p.mu.Unlock()
		if gate := p.sendFailGate.Load(); gate != nil {
			(*gate)()
		}
		// The caller's deadline is the answer when the write itself could not
		// finish in time, whether or not the reader has latched the worker.
		// A write that did not fail that way still waits for the reader: the
		// refusal carries the worker's exit, which is the caller's error.
		// send reports the first case as context.DeadlineExceeded even when the
		// context's own timer has not run yet (ctx.Err() is still nil): the
		// write deadline is the context's deadline, and the two fire together.
		if cerr := ctx.Err(); cerr != nil {
			return 0, false, cerr
		}
		// A cancellable context with no deadline gets the internal write bound
		// (internalWriteDeadline). When it fires, Submit reports
		// context.DeadlineExceeded although the caller set no deadline.
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, false, err
		}
		select {
		case <-p.readerDone:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		}
		if refusal := p.refusal(); refusal != nil {
			return 0, false, refusal
		}
		return 0, false, err
	}
	return req.ID, false, nil
}

// internalWriteDeadline bounds a write whose context can be cancelled but has
// no deadline, so cancellation has a deadline to move into the past. It is a
// variable only so a test can shorten it; production never changes it. When it
// fires, send returns context.DeadlineExceeded and submitCounted passes it on,
// so a caller that set no deadline still sees DeadlineExceeded; that is
// documented behaviour (DECISIONS 2026-11-09), not a caller's deadline.
var internalWriteDeadline = 24 * time.Hour

// send writes one frame through the Transport. A write that hits a deadline or
// cancellation may have been partial: the Proc is poisoned and the send side is
// closed so the stream cannot continue and every writer blocked in the pipe
// unblocks (I3, I4).
func (p *Proc) send(ctx context.Context, req *request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := p.transport.Send(ctx, req)
	if err != nil && (errors.Is(err, os.ErrDeadlineExceeded) || (ctx.Err() != nil && !errors.Is(err, ctx.Err()))) {
		p.poisonStream()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	return err
}

// poisonStream latches poison and closes stdin. A partial frame must not be
// followed by another, and closing the pipe is what unblocks a write stuck
// in the kernel. The notify is under the lock this function already holds.
// Killing the child, when a supervisor is attached, is that supervisor's
// goroutine: the caller is send, and the goroutine it arms only moves the write
// deadline.
func (p *Proc) poisonStream() {
	p.mu.Lock()
	if !p.closed {
		p.poisoned = true
	}
	p.notifyRetireLocked("cut frame")
	p.mu.Unlock()
	p.closeStdin()
}

// notifyRetireLocked sends once on the supervisor signal. The channel is
// buffer-1 and the send does not block; a second call is a no-op. The caller
// holds p.mu.
func (p *Proc) notifyRetireLocked(cause string) {
	p.stopStallLocked()
	if p.retire == nil || p.retireSent {
		return
	}
	p.retireSent = true
	if cause != "" {
		p.retireCause = cause
	}
	select {
	case p.retire <- struct{}{}:
	default:
	}
}

// stopStallLocked stops and clears any armed stall timer. The caller holds
// p.mu. Timer.Stop does not block on I/O or channel sends.
func (p *Proc) stopStallLocked() {
	if p.stallTimer != nil {
		p.stallTimer.Stop()
		p.stallTimer = nil
	}
	p.stallArmed = false
}

// judgeStallLocked is the liveness rule, beside the reader and not in it. It
// runs when Wait abandons a ticket. If every pool permit is now held by a
// cancelled ticket nothing can be submitted, so it arms one timer for stall.
// When the timer fires, the generation is unresponsive only if no frame was
// delivered since it was armed and the permits are still all held. A frame
// inside the window restarts the judgement: if the permits are all held again
// when the timer fires, the timer arms a fresh window itself, because with
// every permit stranded no Submit gets through and no Wait can abandon to arm
// it. The caller holds p.mu. Without a supervisor (retire nil) or a stall
// bound it does nothing.
func (p *Proc) judgeStallLocked() {
	if p.retire == nil || p.stall <= 0 || p.stallArmed || p.retireSent || !p.stalledLocked() {
		return
	}
	p.armStallLocked()
}

// armStallLocked starts one stall window. The caller holds p.mu and has
// checked that the generation is stalled and not yet signalled.
func (p *Proc) armStallLocked() {
	p.stopStallLocked()
	p.stallArmed = true
	seen := p.frames.Load()
	var timer *time.Timer
	timer = time.AfterFunc(p.stall, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.stallTimer != timer {
			return
		}
		p.stallTimer = nil
		p.stallArmed = false
		if p.closed || p.dead != nil || p.retireSent || !p.stalledLocked() {
			return
		}
		if p.frames.Load() != seen {
			p.armStallLocked()
			return
		}
		p.notifyRetireLocked("unresponsive")
	})
	p.stallTimer = timer
}

// stalledLocked reports whether cancelled tickets hold every permit.
func (p *Proc) stalledLocked() bool {
	n := 0
	for _, t := range p.tickets {
		if t.cancelled && t.res == nil {
			n++
		}
	}
	return n >= cap(p.sem)
}

func (p *Proc) retireReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retireCause != "" {
		return p.retireCause
	}
	return "poison"
}

// closeStdin closes the worker's stdin once. poisonStream, retirement, and
// Close all end here; the second and third calls do not close the descriptor
// again.
func (p *Proc) closeStdin() {
	if p == nil || p.transport == nil {
		return
	}
	_ = p.transport.CloseSend()
}

// usable reports whether a new submission can still be sent to this process.
// A supervisor uses it to avoid handing a caller a generation that has
// already been poisoned or reaped. The caller may hold the supervisor lock;
// this takes p.mu and nothing else.
func (p *Proc) usable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && !p.poisoned && p.dead == nil && !p.exited()
}

func (p *Proc) refusal() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refusalLocked()
}

// refusalLocked is the closed, dead, poisoned order of the in-process submit:
// closed first, so a caller whose policy is "on poison, close and reopen" is
// not sent back to close a handle it already closed. A worker that has exited
// refuses new work before the reader has latched it: the drain window is for
// answers already owed, and a ticket registered now could only be answered by
// a descendant still holding the pipes, which would also keep extending it.
func (p *Proc) refusalLocked() error {
	switch {
	case p.closed:
		return gusset.ErrClosed
	case p.dead != nil:
		return p.dead
	case p.exited():
		return workerExitError(nil, p.waitErr)
	case p.poisoned:
		return &gusset.Error{
			Code: gusset.ErrPoisoned.Code,
			Msg:  "handle is poisoned: a job panicked; Close it and open a new handle",
		}
	}
	return nil
}

// Wait waits for ticket's result. On ctx.Done it cancels the job
// best-effort, gives up the ticket and returns ctx.Err() at once; the result,
// when it lands, is dropped.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	p.mu.Lock()
	t, ok := p.tickets[ticket]
	switch {
	// closed before abandoned: close marks every ticket abandoned under the
	// same lock that sets closed, and a Wait that arrives in that window
	// must match ErrClosed, not ErrUnknownTicket. The same order as refusal.
	case p.closed:
		p.mu.Unlock()
		return nil, gusset.ErrClosed
	case !ok && p.dead != nil:
		p.mu.Unlock()
		return nil, p.dead
	case !ok || t.abandoned:
		p.mu.Unlock()
		return nil, gusset.ErrUnknownTicket
	case t.waiter != nil:
		p.mu.Unlock()
		return nil, gusset.ErrTicketBusy
	case t.res != nil:
		delete(p.tickets, ticket)
		p.mu.Unlock()
		return t.res.out, t.res.err
	}
	ch := make(chan result, 1)
	t.waiter = ch
	p.mu.Unlock()

	select {
	case r := <-ch:
		return r.out, r.err
	case <-ctx.Done():
	}
	p.mu.Lock()
	select {
	case r := <-ch: // delivered while the deadline fired
		p.mu.Unlock()
		return r.out, r.err
	default:
	}
	t.waiter = nil
	t.abandoned = true
	t.cancelled = true
	p.judgeStallLocked()
	p.mu.Unlock()
	// Best effort, and not on this goroutine. The cancel takes writeMu; doing
	// that here would make the caller's deadline wait on a writer already in
	// the pipe (I3). Its own budget is cancelSendBudget: Background never
	// arms a write deadline, so this goroutine would otherwise pin writeMu
	// until Close. Waiting out the budget on the lock, with nothing written,
	// does not poison; a write that hits the deadline does.
	go func() {
		cctx, cancel := context.WithTimeout(context.Background(), cancelSendBudget)
		defer cancel()
		_ = p.send(cctx, &request{Op: opCancel, ID: ticket})
	}()
	return nil, ctx.Err()
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil || p.sem == nil {
		return gusset.ErrNilHandle
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return gusset.ErrClosed
	}
	t, ok := p.tickets[ticket]
	switch {
	case !ok || t.abandoned:
		return gusset.ErrUnknownTicket
	case t.waiter != nil:
		return gusset.ErrTicketBusy
	case t.res != nil:
		delete(p.tickets, ticket)
	default:
		t.abandoned = true
	}
	return nil
}

// Close ends the worker: it releases every waiter with ErrClosed, closes the
// worker's stdin so Serve cancels and answers its in-flight work, and waits
// for the worker to exit. A worker still running after the close budget is
// killed and Close reports it. A second Close waits for the first and returns
// its result.
func (p *Proc) Close() error {
	if p == nil || p.sem == nil {
		return gusset.ErrNilHandle
	}
	return p.close(closeBudget)
}

func (p *Proc) close(budget time.Duration) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.closeDone
		return p.closeErr
	}
	p.closed = true
	p.stopStallLocked()
	for id, t := range p.tickets {
		if t.res != nil {
			// Stored and never collected; a closed Proc returns ErrClosed to
			// its Wait. Its permit came back when it was stored.
			delete(p.tickets, id)
			continue
		}
		if t.waiter != nil {
			t.waiter <- result{err: errProcClosed}
			t.waiter = nil
		}
		t.abandoned = true
	}
	p.mu.Unlock()
	defer close(p.closeDone)

	// The budget starts before anything that can block. stdin is closed
	// without writeMu: a writer parked on a full pipe holds it, and Close
	// ending the pipe is what releases that writer.
	timer := time.NewTimer(budget)
	defer timer.Stop()
	p.stopControl()
	p.closeStdin()
	select {
	case <-p.readerDone:
	case <-timer.C:
		// The group, not only the worker: the reader's killIfAlive skips a
		// worker that waitProc has already reaped, so a helper the worker
		// spawned would outlive this Close if the kill here left it alone.
		p.killTree()
		_ = p.transport.Close()
		<-p.readerDone
		p.closeErr = fmt.Errorf("isolate: worker did not exit within %v of Close and was killed", budget)
	}
	return p.closeErr
}

func readContext(ctx context.Context, req *request) error {
	if sc, ok := ctx.Value(gusset.SpanContextKey).(gusset.TraceCarrier); ok && sc != nil {
		// `sc != nil` is true for an interface holding a typed nil. gusset's
		// readTraceCarrier recovers the same panic; it is unexported, and a
		// second public entry point is not part of this contract, so the
		// recover is duplicated here. A reflect nil check would refuse a
		// carrier whose methods are nil-safe.
		var trace [24]byte
		var traceFlags byte
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
				}
			}()
			tid, sid := sc.TraceID(), sc.SpanID()
			copy(trace[:16], tid[:])
			copy(trace[16:], sid[:])
			if fc, ok := sc.(gusset.TraceFlagsCarrier); ok {
				traceFlags = fc.TraceFlags()
			} else if s, ok := sc.(interface{ IsSampled() bool }); ok && s.IsSampled() {
				traceFlags = 0x01
			}
			return nil
		}()
		if err != nil {
			return err
		}
		req.Trace = &trace
		req.TraceFlags = traceFlags
	}
	if v := ctx.Value(gusset.OpcodeContextKey); v != nil {
		op, err := opcodeFromContext(v)
		if err != nil {
			return err
		}
		req.Opcode = &op
	}
	return nil
}

// opcodeFromContext mirrors gusset.opcodeFromContext so out-of-process Submit
// accepts the same integer kinds and named integer types as in-process Handle.
func opcodeFromContext(opVal any) (uint32, error) {
	const reject = "gusset: opcode does not fit in uint32"
	if v, ok := opVal.(uint32); ok { // ContextWithOpcode's type: no reflection
		return v, nil
	}
	rv := reflect.ValueOf(opVal)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := rv.Int()
		if n < 0 || n > math.MaxUint32 {
			return 0, errors.New(reject)
		}
		return uint32(n), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		n := rv.Uint()
		if n > math.MaxUint32 {
			return 0, errors.New(reject)
		}
		return uint32(n), nil
	default:
		return 0, fmt.Errorf("gusset: opcode context value must be an integer, got %T", opVal)
	}
}

func relativeTimeout(ctx context.Context) uint64 {
	if ctx.Err() != nil {
		return 1
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	if remaining := time.Until(deadline); remaining > 0 {
		return uint64(remaining.Nanoseconds())
	}
	return 1
}

// replaceEnv drops every entry of key and appends key=value. The worker's
// getenv returns the first match, so a stale descriptor left in front of a
// newly appended one would be the one the child opens.
func replaceEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		k, _, ok := strings.Cut(e, "=")
		if ok && k == key {
			continue
		}
		out = append(out, e)
	}
	return append(out, key+"="+value)
}
