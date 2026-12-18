package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/bharathvbcr/gusset/internal/ipcbridge"
)

// closeBudget matches the in-process Close join budget (DECISIONS
// 2026-09-30). Out of process the budget can end in a kill: the worker's
// memory is its own, so ending it frees nothing the host still reads.
const closeBudget = 30 * time.Second

// ErrBufferUnsupported is retained for source compatibility; *gusset.Buffer
// inputs are now supported via SCM_RIGHTS fd passing over the companion
// AF_UNIX control socket.
var ErrBufferUnsupported = errors.New("isolate: *gusset.Buffer input needs a shared-memory transport; pass []byte")

// ErrTooManyFDs is returned when a Proc reaches its hard cap on open
// in-flight shared-memory descriptors (RLIMIT_NOFILE protection).
var ErrTooManyFDs = errors.New("isolate: in-flight descriptor limit reached; Free buffers before allocating more")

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

// EnvProtocolFD names the environment variable Start sets for the worker: the
// descriptor number of the pipe the worker writes its protocol frames to.
const EnvProtocolFD = "GUSSET_ISOLATE_PROTOCOL_FD"

// ProcOption configures optional Proc settings on Start.
type ProcOption func(*procConfig)

type procConfig struct {
	bufBudget int64
	maxFDs    int
}

// WithBufferBudget caps live bytes of fd-backed buffers allocated via
// Proc.NewBuffer. 0 (the default) means unlimited; a negative budget is
// refused with an error matching gusset.ErrBadArg.
func WithBufferBudget(bytes int64) ProcOption {
	return func(c *procConfig) {
		c.bufBudget = bytes
	}
}

// WithMaxInFlightFDs overrides the per-Proc hard cap on open in-flight
// shared-memory descriptors. Values <= 0 use defaultMaxInFlightFDs.
func WithMaxInFlightFDs(n int) ProcOption {
	return func(c *procConfig) {
		c.maxFDs = n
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
	out   []byte
	fd    int // >= 0 when payload arrived via SCM_RIGHTS; -1 otherwise
	fdLen uint32
	err   error
}

func (r *result) closeFD(p *Proc) {
	if r == nil || r.fd < 0 {
		return
	}
	_ = syscall.Close(r.fd)
	r.fd = -1
	if p != nil {
		p.releaseFD()
	}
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
// process running Serve.
type Proc struct {
	cmd   *exec.Cmd
	stdin *os.File // write end; kept for internal tests and transport
	rd    *os.File // read end of the protocol pipe
	tr    transport
	sem   chan struct{}

	// writeMu serializes frames on stdin. A channel, not a mutex, so a send
	// whose context ends can return without waiting out a writer already
	// blocked in the pipe (I3).
	writeMu chan struct{}

	mu       sync.Mutex
	next     uint64
	tickets  map[uint64]*ticketState
	closed   bool
	poisoned bool
	dead     error // latched worker exit; nil while it runs
	waitErr  error // cmd.Wait's result; published before procExited is closed

	// Host-side buffer budget and live fd-backed buffers tracked for automatic
	// cleanup on Free, Close, or worker death.
	bufBudget   int64
	bufBytes    atomic.Int64
	maxFDs      int
	inFlightFDs atomic.Int64
	nextBufID   uint64
	liveBufs    map[uint64]*gusset.Buffer

	// workerID is this Proc's registration in ipcbridge for AdviseMemoryLimit.
	workerID uint64

	// frames counts frames the reader has delivered. waitProc restarts its
	// drain window while it moves.
	frames atomic.Uint64

	readerDone chan struct{}
	procExited chan struct{} // closed after the one cmd.Wait returns
	closeDone  chan struct{}
	closeErr   error

	// retire is a buffer-1 signal for a supervisor, nil when this Proc has
	// none. deliver and poisonStream send once under mu.
	retire      chan struct{}
	retireSent  bool
	retireCause string

	// pgid is the process group start created for the worker (its own pid),
	// or 0 when the group is not one this package owns.
	pgid int

	// stall is the supervisor's liveness bound, 0 when there is none.
	stall      time.Duration
	stallArmed bool

	// stdinOnce makes the retirement close and poisonStream's close the same
	// close.
	stdinOnce sync.Once

	// Test seams.
	killGate     atomic.Pointer[func()]
	sendFailGate atomic.Pointer[func()]
}

// Start runs cmd as a worker. cmd must run Serve reading its stdin and
// writing ProtocolOut; Start owns stdin, appends the protocol pipe
// (EnvProtocolFD) and AF_UNIX control socket (EnvControlFD) to cmd.ExtraFiles,
// and validates both during the v2 hello handshake.
func Start(ctx context.Context, cmd *exec.Cmd, opts ...ProcOption) (*Proc, error) {
	return start(ctx, cmd, nil, 0, opts...)
}

func start(ctx context.Context, cmd *exec.Cmd, retire chan struct{}, stall time.Duration, opts ...ProcOption) (*Proc, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	var cfg procConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.bufBudget < 0 {
		return nil, &gusset.Error{
			Code: gusset.ErrBadArg.Code,
			Msg:  fmt.Sprintf("buffer budget must not be negative (got %d); 0 means unlimited", cfg.bufBudget),
		}
	}
	maxFDs := cfg.maxFDs
	if maxFDs <= 0 {
		maxFDs = defaultMaxInFlightFDs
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
	hostCtrl, workerCtrl, err := newControlSocketpair()
	if err != nil {
		_ = rd.Close()
		_ = wr.Close()
		_ = stdin.Close()
		return nil, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	protoFDNum := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, wr)
	ctrlFDNum := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, workerCtrl)
	cmd.Env = replaceEnv(cmd.Env, EnvProtocolFD, strconv.Itoa(protoFDNum))
	cmd.Env = replaceEnv(cmd.Env, EnvControlFD, strconv.Itoa(ctrlFDNum))
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	ownProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close()         // child holds the write end
	_ = workerCtrl.Close() // child holds the worker end of the socketpair
	if err != nil {
		_ = hostCtrl.Close()
		_ = rd.Close()
		_ = stdin.Close()
		return nil, err
	}
	br := bufio.NewReader(rd)

	type helloRes struct {
		h   response
		err error
	}
	type ctrlHelloRes struct {
		msg ctrlMsg
		fd  int
		err error
	}
	helloCh := make(chan helloRes, 1)
	go func() {
		var h response
		herr := readFrame(br, maxResponseFrame, &h)
		helloCh <- helloRes{h: h, err: herr}
	}()
	ctrlCh := make(chan ctrlHelloRes, 1)
	go func() {
		msg, fd, cerr := recvControlMsg(hostCtrl)
		ctrlCh <- ctrlHelloRes{msg: msg, fd: fd, err: cerr}
	}()

	var h response
	var cmsg ctrlMsg
	gotPipe := false
	gotCtrl := false
	for err == nil && (!gotPipe || !gotCtrl) {
		select {
		case hr := <-helloCh:
			gotPipe = true
			if hr.err != nil {
				err = hr.err
			} else {
				h = hr.h
			}
		case cr := <-ctrlCh:
			gotCtrl = true
			if cr.fd >= 0 {
				_ = syscall.Close(cr.fd)
			}
			if cr.err != nil {
				err = fmt.Errorf("control socket handshake: %w", cr.err)
			} else if cr.msg.Type != ctrlHello || cr.msg.Arg1 != protocolVersion {
				err = fmt.Errorf("control socket announced type %d version %d, want %d version %d", cr.msg.Type, cr.msg.Arg1, ctrlHello, protocolVersion)
			} else {
				cmsg = cr.msg
			}
		case <-ctx.Done():
			err = ctx.Err()
		}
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
		_ = hostCtrl.Close()
		_ = rd.Close()
		_ = stdin.Close()
		// Drain handshake goroutines so no fd or goroutine leaks.
		if !gotPipe {
			<-helloCh
		}
		if !gotCtrl {
			if cr := <-ctrlCh; cr.fd >= 0 {
				_ = syscall.Close(cr.fd)
			}
		}
		_ = cmd.Wait()
		return nil, fmt.Errorf("isolate: worker handshake: %w", err)
	}

	workerID := ipcbridge.RegisterWorker()
	ipcbridge.SetRemoteLiveBytes(workerID, cmsg.Arg2)

	tr := newPipeFDTransport(stdin, rd, br, hostCtrl, maxFDs, func(st gusset.AllocStats) {
		ipcbridge.SetRemoteLiveBytes(workerID, st.LiveBytes)
	})

	p := &Proc{
		cmd:        cmd,
		stdin:      stdin,
		rd:         rd,
		tr:         tr,
		sem:        make(chan struct{}, h.PoolSize),
		writeMu:    make(chan struct{}, 1),
		tickets:    make(map[uint64]*ticketState),
		bufBudget:  cfg.bufBudget,
		maxFDs:     maxFDs,
		liveBufs:   make(map[uint64]*gusset.Buffer),
		workerID:   workerID,
		readerDone: make(chan struct{}),
		procExited: make(chan struct{}),
		closeDone:  make(chan struct{}),
		retire:     retire,
		stall:      stall,
		pgid:       pgid,
	}
	go p.waitProc()
	go p.read(br)
	go p.heartbeatLoop()
	return p, nil
}

// Ping sends an out-of-band heartbeat over the companion AF_UNIX control
// socket and returns the worker's AllocStats snapshot, also updating host
// AdviseMemoryLimit accounting.
func (p *Proc) Ping(ctx context.Context) (gusset.AllocStats, error) {
	if p == nil {
		return gusset.AllocStats{}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return gusset.AllocStats{}, gusset.ErrNilContext
	}
	if p.tr == nil {
		return gusset.AllocStats{}, errors.New("isolate: transport unavailable")
	}
	return p.tr.Ping(ctx)
}

// heartbeatLoop exchanges periodic pings over the AF_UNIX control socket.
// When supervised (retire != nil && stall > 0), a worker that fails to answer
// within StallTimeout is retired as "unresponsive" even when permits are free.
// On every pong, worker AllocStats.LiveBytes feeds host AdviseMemoryLimit.
func (p *Proc) heartbeatLoop() {
	supervised := p.retire != nil && p.stall > 0
	var interval time.Duration
	if supervised {
		interval = p.stall / 3
		if interval < 15*time.Millisecond {
			interval = 15 * time.Millisecond
		}
		if interval > 2*time.Second {
			interval = 2 * time.Second
		}
	} else {
		interval = 500 * time.Millisecond
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastPong := time.Now()
	for {
		select {
		case <-p.readerDone:
			return
		case <-p.closeDone:
			return
		case <-ticker.C:
		}

		if p.exited() {
			return
		}

		timeout := interval
		if supervised {
			rem := p.stall - time.Since(lastPong)
			if rem <= 0 {
				p.retireUnresponsive()
				return
			}
			timeout = rem
		}

		pctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := p.tr.Ping(pctx)
		cancel()
		if err == nil {
			lastPong = time.Now()
			continue
		}
		if !supervised {
			// Bare Proc: stats refresh is best-effort and never poisons.
			select {
			case <-p.tr.ControlDone():
				return
			default:
				continue
			}
		}
		// Supervised Proc: retire if stall budget elapsed or control channel died.
		if time.Since(lastPong) >= p.stall {
			p.retireUnresponsive()
			return
		}
		select {
		case <-p.tr.ControlDone():
			p.retireUnresponsive()
			return
		default:
		}
	}
}

func (p *Proc) retireUnresponsive() {
	p.mu.Lock()
	if !p.closed && p.dead == nil && !p.retireSent {
		p.notifyRetireLocked("unresponsive")
	}
	p.mu.Unlock()
}

// waitProc is the only cmd.Wait after a successful Start.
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
		if derr := p.tr.SetReadDeadline(time.Now()); derr != nil {
			_ = p.tr.CloseRead()
		}
		return
	}
}

// read delivers results until the protocol stream ends, then latches the
// worker's death, cleans up live descriptors, and releases every waiter.
func (p *Proc) read(initial *bufio.Reader) {
	if p.tr == nil {
		p.tr = newPipeFDTransport(p.stdin, p.rd, initial, nil, defaultMaxInFlightFDs, nil)
	}
	var cause error
	probed := false
	for {
		var resp response
		fd, err := p.tr.ReadResponse(&resp)
		if err != nil && !probed && errors.Is(err, os.ErrDeadlineExceeded) {
			probed = true
			var incomplete *frameError
			errors.As(err, &incomplete)
			var consumed []byte
			if incomplete != nil {
				consumed = incomplete.consumed
			}
			p.tr.ResetReader(consumed)
			_ = p.tr.SetReadDeadline(time.Now().Add(queuedFrameProbe))
			continue
		}
		if err != nil {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			cause = err
			p.killIfAlive()
			break
		}
		if !p.deliver(resp, fd) {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			cause = fmt.Errorf("isolate: worker answered unknown id %d", resp.ID)
			p.killIfAlive()
			break
		}
		p.frames.Add(1)
		if probed {
			_ = p.tr.SetReadDeadline(time.Now().Add(queuedFrameProbe))
		}
	}
	_ = p.tr.CloseRead()
	_ = p.tr.CloseControl()
	<-p.procExited
	ipcbridge.RemoveWorker(p.workerID)

	p.mu.Lock()
	waitErr := p.waitErr
	if !p.closed {
		p.dead = workerExitError(cause, waitErr)
	}
	var toCloseFDs []*result
	for id, t := range p.tickets {
		if t.waiter != nil {
			err := p.dead
			if err == nil {
				err = errProcClosed
			}
			t.waiter <- result{fd: -1, err: err}
		}
		if t.res != nil && !t.abandoned && !p.closed {
			continue
		}
		if t.res != nil && t.res.fd >= 0 {
			toCloseFDs = append(toCloseFDs, t.res)
		}
		delete(p.tickets, id)
	}
	p.mu.Unlock()

	for _, r := range toCloseFDs {
		r.closeFD(p)
	}
	// Close all fd-backed buffers on worker death so descriptors never leak.
	p.closeLiveBufs()
	close(p.readerDone)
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

func (p *Proc) deliver(resp response, fd int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tickets[resp.ID]
	if !ok || t.res != nil {
		return false
	}
	<-p.sem
	res := result{out: resp.Out, fd: fd, fdLen: resp.FDLen}
	if fd >= 0 {
		p.inFlightFDs.Add(1)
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
		res.closeFD(p)
		delete(p.tickets, resp.ID)
	case t.waiter != nil:
		t.waiter <- res
		delete(p.tickets, resp.ID)
	default:
		t.res = &res
	}
	return true
}

// Buffer budget and in-flight descriptor accounting.
func (p *Proc) reserveBudget(n int64) bool {
	if p.bufBudget <= 0 {
		return true
	}
	for {
		cur := p.bufBytes.Load()
		if cur+n > p.bufBudget {
			return false
		}
		if p.bufBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (p *Proc) releaseBudget(n int64) {
	if n > 0 {
		p.bufBytes.Add(-n)
	}
}

func (p *Proc) tryAcquireFD() bool {
	capFDs := int64(p.maxFDs)
	if capFDs <= 0 {
		capFDs = defaultMaxInFlightFDs
	}
	for {
		cur := p.inFlightFDs.Load()
		if cur >= capFDs {
			return false
		}
		if p.inFlightFDs.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (p *Proc) releaseFD() {
	p.inFlightFDs.Add(-1)
}

func (p *Proc) isClosedOrDead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed || p.dead != nil
}

func (p *Proc) wrapFDBuffer(fd int, data []byte, charge int64) (*gusset.Buffer, error) {
	p.mu.Lock()
	if p.closed || p.dead != nil {
		p.mu.Unlock()
		_ = munmapFD(data)
		if fd >= 0 {
			_ = syscall.Close(fd)
			p.releaseFD()
		}
		p.releaseBudget(charge)
		if p.closed {
			return nil, gusset.ErrClosed
		}
		return nil, p.dead
	}
	p.nextBufID++
	bufID := p.nextBufID

	var once sync.Once
	freeFn := func() error {
		var err error
		once.Do(func() {
			p.mu.Lock()
			delete(p.liveBufs, bufID)
			p.mu.Unlock()
			if uerr := munmapFD(data); uerr != nil {
				err = uerr
			}
			if fd >= 0 {
				if cerr := syscall.Close(fd); cerr != nil && err == nil {
					err = cerr
				}
				p.releaseFD()
			}
			p.releaseBudget(charge)
		})
		return err
	}

	buf := ipcbridge.WrapBuffer(&ipcbridge.ExternalBuffer{
		Data:     data,
		FD:       fd,
		FreeFn:   freeFn,
		IsClosed: p.isClosedOrDead,
	}).(*gusset.Buffer)
	p.liveBufs[bufID] = buf
	p.mu.Unlock()
	return buf, nil
}

func (p *Proc) closeLiveBufs() {
	p.mu.Lock()
	if len(p.liveBufs) == 0 {
		p.mu.Unlock()
		return
	}
	bufs := make([]*gusset.Buffer, 0, len(p.liveBufs))
	for id, b := range p.liveBufs {
		bufs = append(bufs, b)
		delete(p.liveBufs, id)
	}
	p.mu.Unlock()
	for _, b := range bufs {
		_ = b.Free()
	}
}

// NewBuffer allocates a page-aligned (64-byte aligned, R16) fd-backed buffer
// mapped into this process and charged against WithBufferBudget.
func (p *Proc) NewBuffer(n int) (*gusset.Buffer, error) {
	if p == nil {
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
	var charge int64
	if p.bufBudget > 0 {
		if !p.reserveBudget(int64(n)) {
			return nil, gusset.ErrBufferBudget
		}
		charge = int64(n)
	}
	if !p.tryAcquireFD() {
		p.releaseBudget(charge)
		return nil, ErrTooManyFDs
	}
	fd, err := createShmFD(n, true)
	if err != nil {
		p.releaseFD()
		p.releaseBudget(charge)
		return nil, err
	}
	data, err := mmapFD(fd, n, true)
	if err != nil {
		_ = syscall.Close(fd)
		p.releaseFD()
		p.releaseBudget(charge)
		return nil, err
	}
	return p.wrapFDBuffer(fd, data, charge)
}

// Call submits in and waits for its result. Payloads up to 4096 B travel
// inline in compact binary frames; larger payloads up to MaxBufferBytes
// transfer via SCM_RIGHTS fd passing.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil {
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

// CallBuffer submits a *gusset.Buffer and returns the result as a *gusset.Buffer
// without copying large (> 4096 B) payloads onto the host Go heap.
func (p *Proc) CallBuffer(ctx context.Context, in *gusset.Buffer) (*gusset.Buffer, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	defer runtime.KeepAlive(in)
	ticket, err := p.submitAny(ctx, in)
	if err != nil {
		return nil, err
	}
	return p.WaitBuffer(ctx, ticket)
}

// Submit sends a job to the worker and returns its ticket. in is []byte (up to
// gusset.MaxBufferBytes), *gusset.Buffer, or nil.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	return p.submitAny(ctx, in)
}

func (p *Proc) submitAny(ctx context.Context, in any) (uint64, error) {
	id, _, err := p.submitCountedAny(ctx, in)
	return id, err
}

func (p *Proc) submit(ctx context.Context, in []byte) (uint64, error) {
	id, _, err := p.submitCounted(ctx, in)
	return id, err
}

func (p *Proc) submitCounted(ctx context.Context, in []byte) (id uint64, unsent bool, err error) {
	return p.submitCountedAny(ctx, in)
}

// submitCountedAny is submit that also reports whether the request was
// certainly not written to the worker (unsent == true).
func (p *Proc) submitCountedAny(ctx context.Context, in any) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}

	var (
		inlineBytes []byte
		sendFD      = -1
		fdLen       uint32
		ownFD       bool // true when we created a temporary sealed fd to close after send
	)
	switch v := in.(type) {
	case nil:
	case []byte:
		if len(v) > gusset.MaxBufferBytes {
			return 0, true, &gusset.Error{
				Code: gusset.ErrBadArg.Code,
				Msg:  fmt.Sprintf("input size %d exceeds maximum %d bytes", len(v), gusset.MaxBufferBytes),
			}
		}
		if len(v) <= maxInlineInput {
			inlineBytes = v
		} else {
			if !p.tryAcquireFD() {
				return 0, true, ErrTooManyFDs
			}
			fd, ferr := createPayloadFD(v)
			if ferr != nil {
				p.releaseFD()
				return 0, true, ferr
			}
			sendFD = fd
			fdLen = uint32(len(v))
			ownFD = true
		}
	case *gusset.Buffer:
		if v == nil {
			return 0, true, gusset.ErrNilBuffer
		}
		defer runtime.KeepAlive(v)
		data := v.Bytes()
		if data == nil {
			return 0, true, gusset.ErrClosed
		}
		if len(data) > gusset.MaxBufferBytes {
			return 0, true, &gusset.Error{
				Code: gusset.ErrBadArg.Code,
				Msg:  fmt.Sprintf("input size %d exceeds maximum %d bytes", len(data), gusset.MaxBufferBytes),
			}
		}
		if len(data) <= maxInlineInput {
			inlineBytes = data
		} else if ext := ipcbridge.UnwrapBuffer(v); ext != nil && ext.FD >= 0 {
			// Zero-copy host path: pass the buffer's existing memfd/temp fd directly.
			sendFD = ext.FD
			fdLen = uint32(len(data))
		} else {
			// In-process Rust or Go-heap *gusset.Buffer: write once into a sealed fd.
			if !p.tryAcquireFD() {
				return 0, true, ErrTooManyFDs
			}
			fd, ferr := createPayloadFD(data)
			if ferr != nil {
				p.releaseFD()
				return 0, true, ferr
			}
			sendFD = fd
			fdLen = uint32(len(data))
			ownFD = true
		}
	default:
		return 0, true, errors.New("gusset: input must be []byte or *Buffer")
	}

	cleanupOwnFD := func() {
		if ownFD && sendFD >= 0 {
			_ = syscall.Close(sendFD)
			sendFD = -1
			p.releaseFD()
		}
	}

	req := request{Op: opSubmit, In: inlineBytes}
	if sendFD >= 0 {
		req.HasFD = true
		req.FDLen = fdLen
	}
	if err := readContext(ctx, &req); err != nil {
		cleanupOwnFD()
		return 0, true, err
	}

	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		cleanupOwnFD()
		return 0, true, ctx.Err()
	case <-p.readerDone:
		cleanupOwnFD()
		return 0, true, p.refusal()
	}
	req.TimeoutNS = relativeTimeout(ctx)

	p.mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.mu.Unlock()
		<-p.sem
		cleanupOwnFD()
		return 0, true, err
	}
	p.next++
	req.ID = p.next
	p.tickets[req.ID] = &ticketState{}
	p.mu.Unlock()

	err = p.sendFD(ctx, &req, sendFD)
	cleanupOwnFD()
	if err != nil {
		p.mu.Lock()
		if t, ok := p.tickets[req.ID]; ok && t.res == nil {
			if t.waiter != nil {
				t.waiter <- result{fd: -1, err: err}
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
	return p.sendFD(ctx, req, -1)
}

func (p *Proc) sendFD(ctx context.Context, req *request, fd int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case p.writeMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.writeMu }()
	return p.writeLocked(ctx, req, fd)
}

var internalWriteDeadline = 24 * time.Hour

func (p *Proc) writeLocked(ctx context.Context, req *request, fd int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	arm := false
	if d, ok := ctx.Deadline(); ok {
		if err := p.tr.SetWriteDeadline(d); err != nil {
			return err
		}
		arm = true
	} else if ctx.Done() != nil {
		if err := p.tr.SetWriteDeadline(time.Now().Add(internalWriteDeadline)); err != nil {
			return err
		}
		arm = true
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if ctx.Done() != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				_ = p.tr.SetWriteDeadline(time.Unix(1, 0))
			case <-stop:
			}
		}()
	}
	err := p.tr.WriteRequest(req, fd)
	close(stop)
	wg.Wait()
	if arm {
		_ = p.tr.SetWriteDeadline(time.Time{})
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
	if p == nil {
		return
	}
	if p.tr != nil {
		p.stdinOnce.Do(func() { _ = p.tr.CloseWrite() })
		return
	}
	if p.stdin != nil {
		p.stdinOnce.Do(func() { _ = p.stdin.Close() })
	}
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

func (p *Proc) waitResult(ctx context.Context, ticket uint64) (result, error) {
	if p == nil {
		return result{fd: -1}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return result{fd: -1}, gusset.ErrNilContext
	}
	p.mu.Lock()
	t, ok := p.tickets[ticket]
	switch {
	case p.closed:
		p.mu.Unlock()
		return result{fd: -1}, gusset.ErrClosed
	case !ok && p.dead != nil:
		p.mu.Unlock()
		return result{fd: -1}, p.dead
	case !ok || t.abandoned:
		p.mu.Unlock()
		return result{fd: -1}, gusset.ErrUnknownTicket
	case t.waiter != nil:
		p.mu.Unlock()
		return result{fd: -1}, gusset.ErrTicketBusy
	case t.res != nil:
		res := *t.res
		delete(p.tickets, ticket)
		p.mu.Unlock()
		return res, nil
	}
	ch := make(chan result, 1)
	t.waiter = ch
	p.mu.Unlock()

	select {
	case r := <-ch:
		return r, nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	select {
	case r := <-ch:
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
		_ = p.send(cctx, &request{Op: opCancel, ID: ticket})
	}()
	return result{fd: -1}, ctx.Err()
}

// Wait waits for ticket's result. On ctx.Done it cancels the job
// best-effort, gives up the ticket and returns ctx.Err() at once.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	res, err := p.waitResult(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if res.err != nil {
		res.closeFD(p)
		return nil, res.err
	}
	if res.fd >= 0 {
		out, rerr := readAllFD(res.fd, int(res.fdLen))
		res.closeFD(p)
		return out, rerr
	}
	return res.out, nil
}

// WaitBuffer waits for ticket's result and returns it as a *gusset.Buffer.
// Large (> 4096 B) results are mmap'd read-only directly from the passed fd
// with zero Go heap copy of the payload.
func (p *Proc) WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error) {
	res, err := p.waitResult(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if res.err != nil {
		res.closeFD(p)
		return nil, res.err
	}
	if res.fd >= 0 {
		data, merr := mmapFD(res.fd, int(res.fdLen), false)
		if merr != nil {
			res.closeFD(p)
			return nil, merr
		}
		return p.wrapFDBuffer(res.fd, data, 0)
	}
	// Small inline result: wrap directly without an fd.
	return ipcbridge.WrapBuffer(&ipcbridge.ExternalBuffer{
		Data:     res.out,
		FD:       -1,
		IsClosed: p.isClosedOrDead,
	}).(*gusset.Buffer), nil
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return gusset.ErrClosed
	}
	t, ok := p.tickets[ticket]
	var toClose *result
	switch {
	case !ok || t.abandoned:
		p.mu.Unlock()
		return gusset.ErrUnknownTicket
	case t.waiter != nil:
		p.mu.Unlock()
		return gusset.ErrTicketBusy
	case t.res != nil:
		toClose = t.res
		delete(p.tickets, ticket)
	default:
		t.abandoned = true
	}
	p.mu.Unlock()
	toClose.closeFD(p)
	return nil
}

// Close ends the worker, releases every waiter with ErrClosed, closes all
// fd-backed buffers, and waits for the worker to exit.
func (p *Proc) Close() error {
	if p == nil {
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
	var toCloseFDs []*result
	for id, t := range p.tickets {
		if t.res != nil {
			if t.res.fd >= 0 {
				toCloseFDs = append(toCloseFDs, t.res)
			}
			delete(p.tickets, id)
			continue
		}
		if t.waiter != nil {
			t.waiter <- result{fd: -1, err: errProcClosed}
			t.waiter = nil
		}
		t.abandoned = true
	}
	p.mu.Unlock()
	defer close(p.closeDone)

	for _, r := range toCloseFDs {
		r.closeFD(p)
	}
	p.closeLiveBufs()

	timer := time.NewTimer(budget)
	defer timer.Stop()
	p.closeStdin()
	select {
	case <-p.readerDone:
	case <-timer.C:
		p.killTree()
		_ = p.tr.CloseRead()
		_ = p.tr.CloseControl()
		<-p.readerDone
		p.closeErr = fmt.Errorf("isolate: worker did not exit within %v of Close and was killed", budget)
	}
	p.closeLiveBufs()
	ipcbridge.RemoveWorker(p.workerID)
	return p.closeErr
}

func readContext(ctx context.Context, req *request) error {
	if sc, ok := ctx.Value(gusset.SpanContextKey).(gusset.TraceCarrier); ok && sc != nil {
		var trace [24]byte
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("gusset: trace carrier %T panicked: %v", sc, r)
				}
			}()
			tid, sid := sc.TraceID(), sc.SpanID()
			copy(trace[:16], tid[:])
			copy(trace[16:], sid[:])
			return nil
		}()
		if err != nil {
			return err
		}
		req.Trace = &trace
	}
	if v := ctx.Value(gusset.OpcodeContextKey); v != nil {
		op, ok := v.(uint32)
		if !ok {
			return fmt.Errorf("isolate: opcode context value must be uint32 (gusset.ContextWithOpcode), got %T", v)
		}
		req.Opcode = &op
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
