package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/remotestats"
	"github.com/bharathvbcr/gusset/internal/shm"
)

// closeBudget matches the in-process Close join budget (DECISIONS
// 2026-09-30). Out of process the budget can end in a kill: the worker's
// memory is its own, so ending it frees nothing the host still reads.
const closeBudget = 30 * time.Second

// errNilCommand is Start's answer to a nil *exec.Cmd.
var errNilCommand = errors.New("isolate: nil command")

// errProcClosed is what a waiter released by Close gets, with the text an
// in-process waiter released by the drain reader sees.
var errProcClosed error = &remoteError{msg: "gusset: handle closed", base: gusset.ErrClosed}

// waitDelay bounds cmd.Wait once the worker is dead: a grandchild that
// inherited one of the worker's stderr or stdout pipes cannot hold it open.
const waitDelay = 500 * time.Millisecond

// protocolDrain is how long the process reaper waits, after the worker has
// exited, for the protocol reader to finish on its own.
const protocolDrain = 200 * time.Millisecond

// queuedFrameProbe is the read deadline after that unblock, re-armed after
// each frame it delivers.
const queuedFrameProbe = 50 * time.Millisecond

// cancelSendBudget bounds Wait's best-effort cancel.
const cancelSendBudget = time.Second

// maxHostIdleSegs bounds the per-Proc idle cache of host-owned SHM segments.
const maxHostIdleSegs = 8

// EnvProtocolFD names the environment variable Start sets for the worker: the
// descriptor number of the pipe the worker writes its protocol frames to.
const EnvProtocolFD = "GUSSET_ISOLATE_PROTOCOL_FD"

// Option configures Start for a *Proc.
type Option func(*startConfig)

type startConfig struct {
	bufBudget int64
}

// WithBufferBudget caps live NewBuffer bytes on a Proc (0 = unlimited).
// Negative values are refused by Start.
func WithBufferBudget(bytes int64) Option {
	return func(c *startConfig) {
		c.bufBudget = bytes
	}
}

type budgetTracker struct {
	limit int64
	used  atomic.Int64
}

func (b *budgetTracker) reserve(n int64) bool {
	if b == nil || b.limit <= 0 {
		return true
	}
	for {
		cur := b.used.Load()
		if cur+n > b.limit {
			return false
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *budgetTracker) release(n int64) {
	if b != nil && n > 0 {
		b.used.Add(-n)
	}
}

// ProtocolOut is the worker half's writer for Serve: the protocol pipe Start
// passed this process. Stdout stays the engine's own.
func ProtocolOut() (*os.File, error) {
	v := os.Getenv(EnvProtocolFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("isolate: %s=%q is not a protocol descriptor; was this process started by isolate.Start?", EnvProtocolFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-protocol")
	syscall.CloseOnExec(fd)
	return f, nil
}

type result struct {
	out    []byte
	shmID  uint64
	shmLen uint32
	err    error
}

type ticketState struct {
	res       *result
	waiter    chan result
	abandoned bool
	cancelled bool
}

// Proc is the out-of-process Handle: the Caller contract served by a worker
// process running Serve. It supports inline []byte calls as well as zero-copy
// POSIX shared-memory buffers via NewBuffer, CallBuffer, Submit(*Buffer), and
// WaitBuffer.
type Proc struct {
	cmd   *exec.Cmd
	stdin *os.File // write end; a deadline can interrupt a full-pipe write
	rd    *os.File // read end of the protocol pipe; closed to unwedge the reader
	sem   chan struct{}

	// writeMu serializes frames on stdin. A channel, not a mutex, so a send
	// whose context ends can return without waiting out a writer already
	// blocked in the pipe (I3).
	writeMu chan struct{}

	// Control channel (full-duplex AF_UNIX socketpair) for out-of-band
	// heartbeats, AllocStats snapshots, and SCM_RIGHTS SHM attachment.
	ctrlConn  *net.UnixConn
	ctrlWrite sync.Mutex
	ctrlDone  chan struct{}
	ctrlOnce  sync.Once
	statsSrc  *remotestats.Source
	budget    *budgetTracker

	mu        sync.Mutex
	next      uint64
	tickets   map[uint64]*ticketState
	waitChans []chan result // recycled buffer-1 waiter channels
	closed    bool
	closedFlg atomic.Bool
	poisoned  bool
	dead      error // latched worker exit; nil while it runs
	waitErr   error // cmd.Wait's result; published before procExited is closed

	frames atomic.Uint64

	readerDone chan struct{}
	procExited chan struct{} // closed after the one cmd.Wait returns
	closeDone  chan struct{}
	closeErr   error

	retire      chan struct{}
	retireSent  bool
	retireCause string

	pgid int

	stall      time.Duration
	stallArmed bool

	stdinOnce sync.Once

	// Shared-memory state.
	shmMu        sync.Mutex
	nextHostShm  uint64
	hostShm      map[uint64]*shm.Segment
	hostIdle     []uint64
	hostCharges  map[uint64]int64
	workerShm    map[uint64]*shm.Segment
	workerBusy   map[uint64]bool // true while a host *gusset.Buffer or pending result holds the worker segment
	liveHostBufs map[uint64]*gusset.Buffer
	liveOutBufs  map[uint64]*gusset.Buffer
	attachWait   map[uint64]chan struct{}
	unmapWait    map[uint64]chan struct{}
	shmClosed    bool

	// Cached callbacks and scratch buffers to keep hot-path CallBuffer
	// allocations minimal.
	isClosedFn         func() bool
	releaseHostBufFn   func(uint64)
	releaseWorkerBufFn func(uint64)
	writeBuf           []byte               // guarded by writeMu
	respHdr            [respHeaderSize]byte // owned by read goroutine
	freeTickets        []*ticketState       // guarded by mu

	// Heartbeat ping waiters.
	pongMu      sync.Mutex
	pongWait    map[uint32]chan ctrlFrame
	nextPingSeq atomic.Uint32

	killGate     atomic.Pointer[func()]
	sendFailGate atomic.Pointer[func()]
}

// Start runs cmd as a worker. cmd must run Serve reading its stdin and
// writing ProtocolOut; Start owns stdin and appends the protocol pipe and
// control socket to cmd.ExtraFiles, naming their descriptors in EnvProtocolFD
// and EnvControlFD.
func Start(ctx context.Context, cmd *exec.Cmd, opts ...Option) (*Proc, error) {
	var cfg startConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.bufBudget < 0 {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: "buffer budget must not be negative"}
	}
	var bt *budgetTracker
	if cfg.bufBudget > 0 {
		bt = &budgetTracker{limit: cfg.bufBudget}
	}
	return start(ctx, cmd, nil, 0, bt)
}

func start(ctx context.Context, cmd *exec.Cmd, retire chan struct{}, stall time.Duration, budget *budgetTracker) (*Proc, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if cmd == nil {
		return nil, errNilCommand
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
	ctrlHost, ctrlChild, err := shm.Socketpair()
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		_ = stdin.Close()
		return nil, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	protoFD := 3 + len(cmd.ExtraFiles)
	ctrlFD := protoFD + 1
	cmd.Env = replaceEnv(cmd.Env, EnvProtocolFD, strconv.Itoa(protoFD))
	cmd.Env = replaceEnv(cmd.Env, EnvControlFD, strconv.Itoa(ctrlFD))
	cmd.ExtraFiles = append(cmd.ExtraFiles, wr, ctrlChild)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	ownProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close()
	_ = ctrlChild.Close()
	if err != nil {
		_ = ctrlHost.Close()
		_ = rd.Close()
		_ = stdin.Close()
		return nil, err
	}
	br := bufio.NewReader(rd)

	hello := make(chan error, 1)
	var h response
	go func() { hello <- readResponse(br, &h) }()
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && (h.Op != opBinHello || int(h.Version) != protocolVersion) {
		err = fmt.Errorf("isolate: worker announced op %d version %d, want op %d version %d", h.Op, h.Version, opBinHello, protocolVersion)
	}
	if err == nil && (h.PoolSize < 1 || h.PoolSize > gusset.MaxPoolSize) {
		err = fmt.Errorf("isolate: worker announced pool size %d outside [1, %d]", h.PoolSize, gusset.MaxPoolSize)
	}
	pgid := ownedGroup(cmd)
	if err != nil {
		killTree(cmd, pgid)
		_ = ctrlHost.Close()
		_ = rd.Close()
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("isolate: worker handshake: %w", err)
	}

	p := &Proc{
		cmd:          cmd,
		stdin:        stdin,
		rd:           rd,
		sem:          make(chan struct{}, h.PoolSize),
		writeMu:      make(chan struct{}, 1),
		ctrlConn:     ctrlHost,
		ctrlDone:     make(chan struct{}),
		statsSrc:     remotestats.Register(),
		budget:       budget,
		tickets:      make(map[uint64]*ticketState),
		readerDone:   make(chan struct{}),
		procExited:   make(chan struct{}),
		closeDone:    make(chan struct{}),
		retire:       retire,
		stall:        stall,
		pgid:         pgid,
		nextHostShm:  1,
		hostShm:      make(map[uint64]*shm.Segment),
		hostCharges:  make(map[uint64]int64),
		workerShm:    make(map[uint64]*shm.Segment),
		workerBusy:   make(map[uint64]bool),
		liveHostBufs: make(map[uint64]*gusset.Buffer),
		liveOutBufs:  make(map[uint64]*gusset.Buffer),
		attachWait:   make(map[uint64]chan struct{}),
		unmapWait:    make(map[uint64]chan struct{}),
		pongWait:     make(map[uint32]chan ctrlFrame),
		writeBuf:     make([]byte, reqHeaderSize+maxInlineInput),
	}
	p.isClosedFn = p.isClosed
	p.releaseHostBufFn = p.onHostBufFree
	p.releaseWorkerBufFn = p.onWorkerBufFree
	go p.waitProc()
	go p.ctrlReadLoop()
	go p.read(br)
	if retire != nil && stall > 0 {
		go p.heartbeatLoop()
	}
	return p, nil
}

func (p *Proc) isClosed() bool {
	return p.closedFlg.Load()
}

func (p *Proc) closeCtrl() {
	if p == nil || p.ctrlConn == nil {
		return
	}
	p.ctrlOnce.Do(func() {
		_ = p.ctrlConn.Close()
	})
}

func (p *Proc) sendCtrl(f ctrlFrame, fd int) error {
	if p.ctrlConn == nil {
		return gusset.ErrClosed
	}
	b := encodeCtrl(f)
	p.ctrlWrite.Lock()
	err := shm.SendMsg(p.ctrlConn, b[:], fd)
	p.ctrlWrite.Unlock()
	return err
}

func (p *Proc) ctrlReadLoop() {
	defer func() {
		p.shmMu.Lock()
		p.shmClosed = true
		for id, ch := range p.attachWait {
			close(ch)
			delete(p.attachWait, id)
		}
		for id, ch := range p.unmapWait {
			close(ch)
			delete(p.unmapWait, id)
		}
		p.shmMu.Unlock()

		p.pongMu.Lock()
		for seq, ch := range p.pongWait {
			close(ch)
			delete(p.pongWait, seq)
		}
		p.pongMu.Unlock()

		close(p.ctrlDone)
	}()

	var buf [ctrlHeaderSize]byte
	for {
		fd, err := shm.RecvMsg(p.ctrlConn, buf[:])
		if err != nil {
			return
		}
		f := decodeCtrl(buf)
		switch f.Op {
		case ctrlOpStats:
			p.statsSrc.Update(f.Arg1, f.Arg2, f.Arg3)

		case ctrlOpPong:
			p.statsSrc.Update(f.Arg1, f.Arg2, f.Arg3)
			p.pongMu.Lock()
			if ch, ok := p.pongWait[f.Seq]; ok {
				delete(p.pongWait, f.Seq)
				ch <- f
			}
			p.pongMu.Unlock()

		case ctrlOpShmAttach:
			if fd < 0 {
				return
			}
			seg, aerr := shm.Attach(fd, int(f.Arg2))
			if aerr != nil {
				return
			}
			p.shmMu.Lock()
			if p.shmClosed {
				p.shmMu.Unlock()
				_ = seg.UnmapImmediate()
				return
			}
			p.workerShm[f.Arg1] = seg
			p.shmMu.Unlock()
			if serr := p.sendCtrl(ctrlFrame{Op: ctrlOpShmAttachOK, Arg1: f.Arg1}, -1); serr != nil {
				return
			}

		case ctrlOpShmAttachOK:
			p.shmMu.Lock()
			if ch, ok := p.attachWait[f.Arg1]; ok {
				close(ch)
				delete(p.attachWait, f.Arg1)
			}
			p.shmMu.Unlock()

		case ctrlOpShmUnmapOK:
			p.shmMu.Lock()
			if ch, ok := p.unmapWait[f.Arg1]; ok {
				close(ch)
				delete(p.unmapWait, f.Arg1)
			}
			p.shmMu.Unlock()
		}
	}
}

// heartbeatLoop proactively probes the worker over the dedicated control
// channel so a wedged worker or wedged Rust engine thread is retired within
// StallTimeout even when idle pool permits remain free.
func (p *Proc) heartbeatLoop() {
	interval := p.stall / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	pongTimeout := p.stall - interval
	if pongTimeout < 20*time.Millisecond {
		pongTimeout = 20 * time.Millisecond
	}
	if pongTimeout > p.stall {
		pongTimeout = p.stall
	}

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-p.readerDone:
			return
		case <-p.ctrlDone:
			return
		case <-timer.C:
		}

		seq := p.nextPingSeq.Add(1)
		ch := make(chan ctrlFrame, 1)
		p.pongMu.Lock()
		p.pongWait[seq] = ch
		p.pongMu.Unlock()

		if err := p.sendCtrl(ctrlFrame{
			Op:   ctrlOpPing,
			Seq:  seq,
			Arg1: uint64(pongTimeout.Nanoseconds()),
		}, -1); err != nil {
			p.pongMu.Lock()
			delete(p.pongWait, seq)
			p.pongMu.Unlock()
			return
		}

		pt := time.NewTimer(pongTimeout)
		select {
		case pong, ok := <-ch:
			pt.Stop()
			if !ok {
				return
			}
			if pong.Flags&ctrlFlagUnhealthy != 0 {
				p.mu.Lock()
				if !p.closed && p.dead == nil {
					p.notifyRetireLocked("unresponsive")
				}
				p.mu.Unlock()
				return
			}
		case <-pt.C:
			p.pongMu.Lock()
			delete(p.pongWait, seq)
			p.pongMu.Unlock()
			p.mu.Lock()
			if !p.closed && p.dead == nil {
				p.notifyRetireLocked("unresponsive")
			}
			p.mu.Unlock()
			return
		case <-p.readerDone:
			pt.Stop()
			return
		case <-p.ctrlDone:
			pt.Stop()
			return
		}

		timer.Reset(interval)
	}
}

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
		if derr := p.rd.SetReadDeadline(time.Now()); derr != nil {
			_ = p.rd.Close()
		}
		return
	}
}

func (p *Proc) read(initial *bufio.Reader) {
	src := &streamSrc{r: p.rd}
	br := detachBufio(initial, src)
	var cause error
	probed := false
	for {
		var resp response
		err := readResponseWithHdr(br, &resp, &p.respHdr)
		if err != nil && !probed && errors.Is(err, os.ErrDeadlineExceeded) {
			probed = true
			var incomplete *frameError
			errors.As(err, &incomplete)
			br = detachBufio(br, src)
			if incomplete != nil && len(incomplete.consumed) > 0 {
				kept := make([]byte, len(incomplete.consumed)+len(src.pending))
				copy(kept, incomplete.consumed)
				copy(kept[len(incomplete.consumed):], src.pending)
				src.pending = kept
			}
			_ = p.rd.SetReadDeadline(time.Now().Add(queuedFrameProbe))
			continue
		}
		if err != nil {
			cause = err
			p.killIfAlive()
			break
		}
		if resp.Op != opBinResult {
			cause = fmt.Errorf("isolate: unexpected response op %d", resp.Op)
			p.killIfAlive()
			break
		}
		if !p.deliver(resp) {
			cause = fmt.Errorf("isolate: worker answered unknown id %d", resp.ID)
			p.killIfAlive()
			break
		}
		p.frames.Add(1)
		if probed {
			_ = p.rd.SetReadDeadline(time.Now().Add(queuedFrameProbe))
		}
	}
	_ = p.rd.Close()
	<-p.procExited

	// Worker has exited: unregister its remote AllocStats and release/unmap
	// all idle or already-released SHM segments. Caller-held buffers stay
	// mapped until Free() or Close() so a host slice never reads unmapped memory.
	p.statsSrc.Unregister()
	p.closeCtrl()
	p.onWorkerExitShmCleanup()

	p.mu.Lock()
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
		if t.res != nil && !t.abandoned && !p.closed {
			continue
		}
		if t.res != nil && t.res.shmID != 0 {
			p.releaseWorkerShm(t.res.shmID)
		}
		delete(p.tickets, id)
	}
	p.mu.Unlock()
	close(p.readerDone)
}

func (p *Proc) onWorkerExitShmCleanup() {
	p.shmMu.Lock()
	for _, id := range p.hostIdle {
		if seg, ok := p.hostShm[id]; ok {
			delete(p.hostShm, id)
			_ = seg.MarkWorkerDone()
			_ = seg.ReleaseHost()
		}
	}
	p.hostIdle = nil
	for _, seg := range p.hostShm {
		_ = seg.MarkWorkerDone()
	}
	for id, seg := range p.workerShm {
		_ = seg.MarkWorkerDone()
		if !p.workerBusy[id] {
			delete(p.workerShm, id)
			_ = seg.ReleaseHost()
		}
	}
	p.shmMu.Unlock()
}

func (p *Proc) exited() bool {
	select {
	case <-p.procExited:
		return true
	default:
		return false
	}
}

func (p *Proc) killIfAlive() {
	if gate := p.killGate.Load(); gate != nil {
		(*gate)()
	}
	if !p.exited() {
		p.killTree()
	}
}

func ownProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.Setsid || cmd.SysProcAttr.Pgid != 0 {
		return
	}
	cmd.SysProcAttr.Setpgid = true
}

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

func killTree(cmd *exec.Cmd, pgid int) {
	if pgid > 1 && pgid != syscall.Getpgrp() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (p *Proc) killTree() {
	killTree(p.cmd, p.pgid)
}

type streamSrc struct {
	pending []byte
	r       io.Reader
}

func (s *streamSrc) Read(p []byte) (int, error) {
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	return s.r.Read(p)
}

func detachBufio(br *bufio.Reader, src *streamSrc) *bufio.Reader {
	if n := br.Buffered(); n > 0 {
		if peeked, _ := br.Peek(n); len(peeked) > 0 {
			kept := make([]byte, len(peeked)+len(src.pending))
			copy(kept, peeked)
			copy(kept[len(peeked):], src.pending)
			src.pending = kept
		}
	}
	return bufio.NewReader(src)
}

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
	<-p.sem
	res := result{out: resp.Out}
	if resp.Flags&respFlagShmPayload != 0 && resp.Err == nil {
		res.shmID = resp.ShmID
		res.shmLen = resp.PayloadLen
		p.shmMu.Lock()
		p.workerBusy[resp.ShmID] = true
		p.shmMu.Unlock()
	}
	if resp.Err != nil {
		res.err = resp.Err.decode()
		if errors.Is(res.err, gusset.ErrPanic) || errors.Is(res.err, gusset.ErrPoisoned) {
			p.poisoned = true
			p.notifyRetireLocked("engine poison")
		}
	}
	switch {
	case t.abandoned:
		if res.shmID != 0 {
			p.releaseWorkerShm(res.shmID)
		}
		delete(p.tickets, resp.ID)
		p.putTicketStateLocked(t)
	case t.waiter != nil:
		t.waiter <- res
		delete(p.tickets, resp.ID)
		p.putTicketStateLocked(t)
	default:
		t.res = &res
	}
	return true
}

func (p *Proc) onHostBufFree(id uint64) {
	p.shmMu.Lock()
	delete(p.liveHostBufs, id)
	charge := p.hostCharges[id]
	delete(p.hostCharges, id)
	seg := p.hostShm[id]
	p.shmMu.Unlock()
	if charge > 0 {
		p.budget.release(charge)
	}
	if seg != nil {
		p.releaseHostShm(id, seg)
	}
}

func (p *Proc) onWorkerBufFree(id uint64) {
	p.shmMu.Lock()
	delete(p.liveOutBufs, id)
	p.shmMu.Unlock()
	p.releaseWorkerShm(id)
}

// NewBuffer allocates a 64-byte aligned POSIX shared-memory *gusset.Buffer
// attached to this worker process and accounted against WithBufferBudget.
func (p *Proc) NewBuffer(n int) (*gusset.Buffer, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if n <= 0 {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: "buffer size must be greater than zero"}
	}
	if n > gusset.MaxBufferBytes {
		return nil, &gusset.Error{Code: gusset.ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", gusset.MaxBufferBytes)}
	}
	if err := p.refusal(); err != nil {
		return nil, err
	}
	charge := int64(n)
	if !p.budget.reserve(charge) {
		return nil, gusset.ErrBufferBudget
	}

	id, seg, err := p.acquireHostShm(n)
	if err != nil {
		p.budget.release(charge)
		return nil, err
	}

	buf := shm.NewShmBuffer(seg, n, p, p.isClosedFn, p.releaseHostBufFn, id).(*gusset.Buffer)
	p.shmMu.Lock()
	if p.closedFlg.Load() {
		p.shmMu.Unlock()
		p.budget.release(charge)
		p.releaseHostShm(id, seg)
		shm.ForceCloseBuffer(buf)
		return nil, gusset.ErrClosed
	}
	p.hostCharges[id] = charge
	p.liveHostBufs[id] = buf
	p.shmMu.Unlock()
	return buf, nil
}

func (p *Proc) acquireHostShm(size int) (uint64, *shm.Segment, error) {
	p.shmMu.Lock()
	if p.shmClosed {
		p.shmMu.Unlock()
		if err := p.refusal(); err != nil {
			return 0, nil, err
		}
		return 0, nil, gusset.ErrClosed
	}
	// Reuse a cached idle host SHM segment of compatible size.
	bestIdx := -1
	bestCap := 0
	for i, id := range p.hostIdle {
		seg := p.hostShm[id]
		if seg == nil {
			continue
		}
		c := seg.Cap()
		if c >= size && (bestIdx == -1 || c < bestCap) {
			bestIdx = i
			bestCap = c
		}
	}
	if bestIdx >= 0 && bestCap <= max(size*4, 64<<10) {
		id := p.hostIdle[bestIdx]
		p.hostIdle[bestIdx] = p.hostIdle[len(p.hostIdle)-1]
		p.hostIdle = p.hostIdle[:len(p.hostIdle)-1]
		seg := p.hostShm[id]
		p.shmMu.Unlock()
		return id, seg, nil
	}
	id := p.nextHostShm
	p.nextHostShm++
	waitCh := make(chan struct{})
	p.attachWait[id] = waitCh
	p.shmMu.Unlock()

	fd, seg, err := shm.Create(size)
	if err != nil {
		p.shmMu.Lock()
		delete(p.attachWait, id)
		p.shmMu.Unlock()
		return 0, nil, err
	}
	p.shmMu.Lock()
	if p.shmClosed {
		delete(p.attachWait, id)
		p.shmMu.Unlock()
		_ = os.NewFile(uintptr(fd), "shm-tmp").Close()
		_ = seg.UnmapImmediate()
		if rerr := p.refusal(); rerr != nil {
			return 0, nil, rerr
		}
		return 0, nil, gusset.ErrClosed
	}
	p.hostShm[id] = seg
	p.shmMu.Unlock()

	sendErr := p.sendCtrl(ctrlFrame{
		Op:   ctrlOpShmAttach,
		Arg1: id,
		Arg2: uint64(seg.Cap()),
	}, fd)
	_ = os.NewFile(uintptr(fd), "shm-sent").Close()
	if sendErr != nil {
		p.shmMu.Lock()
		delete(p.attachWait, id)
		delete(p.hostShm, id)
		p.shmMu.Unlock()
		_ = seg.UnmapImmediate()
		if rerr := p.refusal(); rerr != nil {
			return 0, nil, rerr
		}
		return 0, nil, sendErr
	}

	select {
	case <-waitCh:
		p.shmMu.Lock()
		closed := p.shmClosed
		p.shmMu.Unlock()
		if closed {
			if rerr := p.refusal(); rerr != nil {
				return 0, nil, rerr
			}
			return 0, nil, gusset.ErrClosed
		}
		return id, seg, nil
	case <-p.ctrlDone:
		if rerr := p.refusal(); rerr != nil {
			return 0, nil, rerr
		}
		return 0, nil, gusset.ErrClosed
	}
}

func (p *Proc) releaseHostShm(id uint64, seg *shm.Segment) {
	p.shmMu.Lock()
	if !p.shmClosed && !p.closedFlg.Load() && !p.exited() && len(p.hostIdle) < maxHostIdleSegs {
		if _, ok := p.hostShm[id]; ok {
			p.hostIdle = append(p.hostIdle, id)
			p.shmMu.Unlock()
			return
		}
	}
	delete(p.hostShm, id)
	if p.exited() || p.shmClosed {
		p.shmMu.Unlock()
		_ = seg.MarkWorkerDone()
		_ = seg.ReleaseHost()
		return
	}
	waitCh := make(chan struct{})
	p.unmapWait[id] = waitCh
	p.shmMu.Unlock()

	_ = seg.ReleaseHost()
	if err := p.sendCtrl(ctrlFrame{Op: ctrlOpShmUnmap, Arg1: id}, -1); err != nil {
		p.shmMu.Lock()
		delete(p.unmapWait, id)
		p.shmMu.Unlock()
		if p.exited() {
			_ = seg.MarkWorkerDone()
		}
		return
	}
	go func() {
		select {
		case <-waitCh:
		case <-p.procExited:
		case <-p.ctrlDone:
		}
		_ = seg.MarkWorkerDone()
	}()
}

func (p *Proc) releaseWorkerShm(id uint64) {
	p.shmMu.Lock()
	delete(p.workerBusy, id)
	seg, ok := p.workerShm[id]
	exited := p.exited() || p.shmClosed
	if exited {
		delete(p.workerShm, id)
	}
	p.shmMu.Unlock()

	if !ok || seg == nil {
		return
	}
	if exited {
		_ = seg.MarkWorkerDone()
		_ = seg.ReleaseHost()
		return
	}
	_ = p.sendCtrl(ctrlFrame{Op: ctrlOpShmRelease, Arg1: id}, -1)
}

func (p *Proc) findHostShmID(target *shm.Segment) (uint64, bool) {
	p.shmMu.Lock()
	defer p.shmMu.Unlock()
	for id, seg := range p.hostShm {
		if seg == target {
			return id, true
		}
	}
	for id, seg := range p.workerShm {
		if seg == target {
			return id, true
		}
	}
	return 0, false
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

// CallBuffer submits a shared-memory *gusset.Buffer and returns the result as
// a *gusset.Buffer (zero-copy over POSIX shared memory for results > 4 KiB, or
// 64-byte aligned Go memory for small results).
func (p *Proc) CallBuffer(ctx context.Context, in *gusset.Buffer) (*gusset.Buffer, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	defer runtime.KeepAlive(in)
	ticket, _, err := p.submitBufferCounted(ctx, in, true)
	if err != nil {
		return nil, err
	}
	return p.WaitBuffer(ctx, ticket)
}

// Submit sends a job to the worker and returns its ticket. in is []byte (at
// most 4096 bytes, as in process), *gusset.Buffer (any size up to
// MaxBufferBytes), or nil.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil || p.sem == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	payload, buf, err := decodeInput(in)
	if err != nil {
		return 0, err
	}
	if buf != nil {
		defer runtime.KeepAlive(buf)
		id, _, err := p.submitBufferCounted(ctx, buf, false)
		return id, err
	}
	return p.submit(ctx, payload)
}

func decodeInput(in any) ([]byte, *gusset.Buffer, error) {
	switch v := in.(type) {
	case []byte:
		return v, nil, nil
	case nil:
		return nil, nil, nil
	case *gusset.Buffer:
		if v == nil {
			return nil, nil, gusset.ErrNilBuffer
		}
		return nil, v, nil
	default:
		return nil, nil, errors.New("gusset: input must be []byte or *Buffer")
	}
}

func (p *Proc) submit(ctx context.Context, in []byte) (uint64, error) {
	id, _, err := p.submitCounted(ctx, in)
	return id, err
}

func (p *Proc) submitBufferCounted(ctx context.Context, buf *gusset.Buffer, wantShm bool) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	seg, dataLen, owner, freed, isShm := shm.ExtractBuffer(buf)
	if !isShm {
		// Could be an id-0 heap buffer returned by WaitBuffer or a foreign
		// in-process Rust buffer.
		if buf.ID() != 0 {
			return 0, true, errors.New("gusset: buffer belongs to a different handle")
		}
		if freed {
			return 0, true, errors.New("gusset: buffer is freed or closed")
		}
		data := buf.Bytes()
		if data == nil && dataLen > 0 {
			return 0, true, errors.New("gusset: buffer is freed or closed")
		}
		if len(data) > maxInlineInput {
			return 0, true, gusset.ErrInputTooLarge
		}
		return p.submitReqCounted(ctx, request{Op: opBinSubmit, In: data})
	}
	if freed {
		return 0, true, errors.New("gusset: buffer is freed or closed")
	}
	if owner != p {
		return 0, true, errors.New("gusset: buffer belongs to a different handle")
	}
	shmID, ok := p.findHostShmID(seg)
	if !ok {
		return 0, true, errors.New("gusset: buffer is freed or closed")
	}
	flags := reqFlagShmPayload
	if wantShm {
		flags |= reqFlagWantShm
	}
	return p.submitReqCounted(ctx, request{
		Op:         opBinSubmit,
		Flags:      flags,
		ShmID:      shmID,
		PayloadLen: uint32(dataLen),
	})
}

func (p *Proc) submitCounted(ctx context.Context, in []byte) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	if len(in) > maxInlineInput {
		return 0, true, gusset.ErrInputTooLarge
	}
	return p.submitReqCounted(ctx, request{Op: opBinSubmit, In: in})
}

func (p *Proc) submitReqCounted(ctx context.Context, req request) (id uint64, unsent bool, err error) {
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
	req.TimeoutNS = relativeTimeout(ctx)

	p.mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.mu.Unlock()
		<-p.sem
		return 0, true, err
	}
	p.next++
	req.ID = p.next
	p.tickets[req.ID] = p.getTicketStateLocked()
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
		if cerr := ctx.Err(); cerr != nil {
			return 0, false, cerr
		}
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

func (p *Proc) send(ctx context.Context, req *request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case p.writeMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.writeMu }()
	return p.writeLocked(ctx, req)
}

var internalWriteDeadline = 24 * time.Hour

func (p *Proc) writeLocked(ctx context.Context, req *request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	arm := false
	if d, ok := ctx.Deadline(); ok {
		if err := p.stdin.SetWriteDeadline(d); err != nil {
			return err
		}
		arm = true
	} else if ctx.Done() != nil {
		if err := p.stdin.SetWriteDeadline(time.Now().Add(internalWriteDeadline)); err != nil {
			return err
		}
		arm = true
	}
	var err error
	if ctx.Done() != nil {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			select {
			case <-ctx.Done():
				_ = p.stdin.SetWriteDeadline(time.Unix(1, 0))
			case <-stop:
			}
		})
		err = writeRequestWithBuf(p.stdin, req, p.writeBuf)
		close(stop)
		wg.Wait()
	} else {
		err = writeRequestWithBuf(p.stdin, req, p.writeBuf)
	}
	if arm {
		_ = p.stdin.SetWriteDeadline(time.Time{})
	}
	if err != nil && (ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded)) {
		p.poisonStream()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	return err
}

func (p *Proc) poisonStream() {
	p.mu.Lock()
	if !p.closed {
		p.poisoned = true
	}
	p.notifyRetireLocked("cut frame")
	p.mu.Unlock()
	p.closeStdin()
}

func (p *Proc) notifyRetireLocked(cause string) {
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

func (p *Proc) judgeStallLocked() {
	if p.retire == nil || p.stall <= 0 || p.stallArmed || p.retireSent || !p.stalledLocked() {
		return
	}
	p.armStallLocked()
}

func (p *Proc) armStallLocked() {
	p.stallArmed = true
	seen := p.frames.Load()
	time.AfterFunc(p.stall, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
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
}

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

func (p *Proc) closeStdin() {
	if p == nil || p.stdin == nil {
		return
	}
	p.stdinOnce.Do(func() { _ = p.stdin.Close() })
}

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

func (p *Proc) getWaitChanLocked() chan result {
	if n := len(p.waitChans); n > 0 {
		ch := p.waitChans[n-1]
		p.waitChans = p.waitChans[:n-1]
		return ch
	}
	return make(chan result, 1)
}

func (p *Proc) putWaitChanLocked(ch chan result) {
	if len(p.waitChans) < cap(p.sem) {
		p.waitChans = append(p.waitChans, ch)
	}
}

func (p *Proc) getTicketStateLocked() *ticketState {
	if n := len(p.freeTickets); n > 0 {
		t := p.freeTickets[n-1]
		p.freeTickets[n-1] = nil
		p.freeTickets = p.freeTickets[:n-1]
		*t = ticketState{}
		return t
	}
	return &ticketState{}
}

func (p *Proc) putTicketStateLocked(t *ticketState) {
	if len(p.freeTickets) < cap(p.sem)*2 {
		*t = ticketState{}
		p.freeTickets = append(p.freeTickets, t)
	}
}

func (p *Proc) waitResult(ctx context.Context, ticket uint64) (result, error) {
	p.mu.Lock()
	t, ok := p.tickets[ticket]
	switch {
	case p.closed:
		p.mu.Unlock()
		return result{}, gusset.ErrClosed
	case !ok && p.dead != nil:
		p.mu.Unlock()
		return result{}, p.dead
	case !ok || t.abandoned:
		p.mu.Unlock()
		return result{}, gusset.ErrUnknownTicket
	case t.waiter != nil:
		p.mu.Unlock()
		return result{}, gusset.ErrTicketBusy
	case t.res != nil:
		res := *t.res
		delete(p.tickets, ticket)
		p.putTicketStateLocked(t)
		p.mu.Unlock()
		return res, nil
	}
	ch := p.getWaitChanLocked()
	t.waiter = ch
	p.mu.Unlock()

	select {
	case r := <-ch:
		p.mu.Lock()
		p.putWaitChanLocked(ch)
		p.mu.Unlock()
		return r, nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	select {
	case r := <-ch:
		p.putWaitChanLocked(ch)
		p.mu.Unlock()
		return r, nil
	default:
	}
	t.waiter = nil
	t.abandoned = true
	t.cancelled = true
	p.judgeStallLocked()
	p.mu.Unlock()
	go func() {
		cctx, cancel := context.WithTimeout(context.Background(), cancelSendBudget)
		defer cancel()
		_ = p.send(cctx, &request{Op: opBinCancel, ID: ticket})
	}()
	return result{}, ctx.Err()
}

// Wait waits for ticket's result and returns its bytes.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	r, err := p.waitResult(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		if r.shmID != 0 {
			p.releaseWorkerShm(r.shmID)
		}
		return nil, r.err
	}
	if r.shmID != 0 {
		p.shmMu.Lock()
		seg := p.workerShm[r.shmID]
		p.shmMu.Unlock()
		if seg == nil || int(r.shmLen) > seg.Cap() {
			p.releaseWorkerShm(r.shmID)
			return nil, errors.New("isolate: missing shared-memory result segment")
		}
		out := make([]byte, r.shmLen)
		copy(out, seg.Data()[:r.shmLen])
		p.releaseWorkerShm(r.shmID)
		return out, nil
	}
	return r.out, nil
}

// WaitBuffer waits for ticket's result and returns it as a *gusset.Buffer
// (zero-copy over POSIX shared memory when > 4 KiB, or 64-byte aligned Go
// memory otherwise).
func (p *Proc) WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error) {
	if p == nil || p.sem == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	r, err := p.waitResult(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		if r.shmID != 0 {
			p.releaseWorkerShm(r.shmID)
		}
		return nil, r.err
	}
	if p.closedFlg.Load() {
		if r.shmID != 0 {
			p.releaseWorkerShm(r.shmID)
		}
		return nil, gusset.ErrClosed
	}
	if r.shmID != 0 {
		p.shmMu.Lock()
		seg := p.workerShm[r.shmID]
		p.shmMu.Unlock()
		if seg == nil || int(r.shmLen) > seg.Cap() {
			p.releaseWorkerShm(r.shmID)
			return nil, errors.New("isolate: missing shared-memory result segment")
		}
		buf := shm.NewShmBuffer(seg, int(r.shmLen), p, p.isClosedFn, p.releaseWorkerBufFn, r.shmID).(*gusset.Buffer)
		p.shmMu.Lock()
		if p.closedFlg.Load() {
			p.shmMu.Unlock()
			_ = buf.Free()
			return nil, gusset.ErrClosed
		}
		p.liveOutBufs[r.shmID] = buf
		p.shmMu.Unlock()
		return buf, nil
	}
	return shm.NewHeapBuffer(r.out, p.isClosedFn).(*gusset.Buffer), nil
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
		if t.res.shmID != 0 {
			p.releaseWorkerShm(t.res.shmID)
		}
		delete(p.tickets, ticket)
	default:
		t.abandoned = true
	}
	return nil
}

// Close ends the worker, closes the control channel, releases any unfreed
// shared-memory buffers deterministically, and unmaps all segments.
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
	p.closedFlg.Store(true)
	for id, t := range p.tickets {
		if t.res != nil {
			if t.res.shmID != 0 {
				p.releaseWorkerShm(t.res.shmID)
			}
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

	timer := time.NewTimer(budget)
	defer timer.Stop()
	p.closeStdin()
	select {
	case <-p.readerDone:
	case <-timer.C:
		p.killTree()
		_ = p.rd.Close()
		<-p.readerDone
		p.closeErr = fmt.Errorf("isolate: worker did not exit within %v of Close and was killed", budget)
	}
	p.closeCtrl()
	<-p.ctrlDone

	// Deterministically release any unfreed SHM buffers and unmap remaining
	// segments now that the worker has exited and p.closedFlg is set.
	p.shmMu.Lock()
	bufs := make([]*gusset.Buffer, 0, len(p.liveHostBufs)+len(p.liveOutBufs))
	for _, b := range p.liveHostBufs {
		bufs = append(bufs, b)
	}
	for _, b := range p.liveOutBufs {
		bufs = append(bufs, b)
	}
	p.shmMu.Unlock()
	for _, b := range bufs {
		shm.ForceCloseBuffer(b)
	}
	p.shmMu.Lock()
	for id, seg := range p.hostShm {
		delete(p.hostShm, id)
		_ = seg.MarkWorkerDone()
		_ = seg.ReleaseHost()
	}
	for id, seg := range p.workerShm {
		delete(p.workerShm, id)
		_ = seg.MarkWorkerDone()
		_ = seg.ReleaseHost()
	}
	p.hostIdle = nil
	p.shmMu.Unlock()

	return p.closeErr
}

func readContext(ctx context.Context, req *request) error {
	if sc, ok := ctx.Value(gusset.SpanContextKey).(gusset.TraceCarrier); ok && sc != nil {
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
		req.Flags |= reqFlagHasTrace
		req.Trace = trace
		req.TraceFlags = traceFlags
	}
	if v := ctx.Value(gusset.OpcodeContextKey); v != nil {
		op, ok := v.(uint32)
		if !ok {
			return fmt.Errorf("isolate: opcode context value must be uint32 (gusset.ContextWithOpcode), got %T", v)
		}
		req.Flags |= reqFlagHasOpcode
		req.Opcode = op
	}
	return nil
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
