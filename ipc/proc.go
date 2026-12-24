package ipc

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
)

// defaultCloseBudget bounds Proc.Close before SIGKILLing the worker process
// group. Shorter than in-process Handle::CLOSE_JOIN_BUDGET (30s) because OS
// process termination immediately reclaims worker memory and GPU contexts.
const defaultCloseBudget = 5 * time.Second

// errProcClosed matches in-process gusset.ErrClosed text.
var errProcClosed error = &remoteError{msg: "gusset: handle closed", base: gusset.ErrClosed}

const (
	waitDelay        = 500 * time.Millisecond
	protocolDrain    = 200 * time.Millisecond
	queuedFrameProbe = 50 * time.Millisecond
	cancelSendBudget = time.Second
)

// StartOptions configures an individual *Proc started via StartWithOptions.
type StartOptions struct {
	// BufferBudget caps live host-allocated *Buffer bytes for this Proc.
	// Zero means unlimited.
	BufferBudget int64
	// CloseTimeout bounds Proc.Close before SIGKILLing the worker group.
	// Zero defaults to defaultCloseBudget (5s).
	CloseTimeout time.Duration
	// OnTelemetry is called whenever a Telemetry frame arrives on the control pipe.
	OnTelemetry func(Telemetry)
}

type result struct {
	out    []byte
	shmRef *shmRef
	err    error
}

type ticketState struct {
	res       *result
	waiter    chan result
	abandoned bool
	cancelled bool
	// tempBuf is an internal shm buffer created when bridging a *gusset.Buffer
	// input; freed once the ticket finishes, is abandoned, or the Proc closes.
	tempBuf *Buffer
}

// Proc is the out-of-process Handle: the Caller and BufferCaller contract
// served by a worker subprocess running Serve/ServeWithOptions.
type Proc struct {
	cmd    *exec.Cmd
	stdin  *os.File
	rd     *os.File // data/protocol pipe read end
	ctrlRd *os.File // dedicated control/telemetry pipe read end
	sem    chan struct{}

	shm     *shmPool
	ownShm  bool   // true when Proc owns shm and closes it on Close/exit
	wPrefix string // "w-<pid>-" prefix for cleaning worker-created shm files

	writeMu chan struct{}

	mu       sync.Mutex
	next     uint64
	tickets  map[uint64]*ticketState
	closed   bool
	poisoned bool
	dead     error
	waitErr  error

	frames atomic.Uint64

	telemetryMu sync.RWMutex
	telemetry   Telemetry
	onTelemetry func(Telemetry)

	readerDone  chan struct{}
	controlDone chan struct{}
	procExited  chan struct{}
	closeDone   chan struct{}
	closeErr    error
	closeBudget time.Duration

	retire      chan struct{}
	retireSent  bool
	retireCause string

	pgid int

	stall      time.Duration
	stallArmed bool

	stdinOnce sync.Once
}

// Start runs cmd as an isolated worker with default StartOptions.
func Start(ctx context.Context, cmd *exec.Cmd) (*Proc, error) {
	return StartWithOptions(ctx, cmd, StartOptions{})
}

// StartWithOptions runs cmd as an isolated worker with explicit options.
func StartWithOptions(ctx context.Context, cmd *exec.Cmd, opts StartOptions) (*Proc, error) {
	pool, err := newShmPool(opts.BufferBudget)
	if err != nil {
		return nil, err
	}
	p, err := start(ctx, cmd, nil, 0, opts.CloseTimeout, pool, true, opts.OnTelemetry)
	if err != nil {
		pool.close()
		return nil, err
	}
	return p, nil
}

func start(
	ctx context.Context,
	cmd *exec.Cmd,
	retire chan struct{},
	stall time.Duration,
	closeBudget time.Duration,
	shm *shmPool,
	ownShm bool,
	onTelemetry func(Telemetry),
) (*Proc, error) {
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if closeBudget <= 0 {
		closeBudget = defaultCloseBudget
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdin, ok := stdinPipe.(*os.File)
	if !ok {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("ipc: stdin pipe is %T, want *os.File", stdinPipe)
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	ctrlRd, ctrlWr, err := os.Pipe()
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
	if shm != nil {
		cmd.Env = replaceEnv(cmd.Env, EnvShmDir, shm.dir)
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, wr, ctrlWr)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	ownProcessGroup(cmd)
	err = cmd.Start()
	_ = wr.Close()
	_ = ctrlWr.Close()
	if err != nil {
		_ = rd.Close()
		_ = ctrlRd.Close()
		_ = stdin.Close()
		return nil, err
	}
	br := bufio.NewReader(rd)

	hello := make(chan error, 1)
	var h response
	go func() { hello <- readFrame(br, maxResponseFrame, &h) }()
	select {
	case err = <-hello:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && (h.Op != opHello || h.Version != protocolVersion) {
		err = fmt.Errorf("ipc: worker announced op %q version %d, want %q version %d", h.Op, h.Version, opHello, protocolVersion)
	}
	if err == nil && (h.PoolSize < 1 || h.PoolSize > gusset.MaxPoolSize) {
		err = fmt.Errorf("ipc: worker announced pool size %d outside [1, %d]", h.PoolSize, gusset.MaxPoolSize)
	}
	pgid := ownedGroup(cmd)
	if err != nil {
		killTree(cmd, pgid)
		_ = rd.Close()
		_ = ctrlRd.Close()
		_ = stdin.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("ipc: worker handshake: %w", err)
	}

	wPrefix := ""
	if cmd.Process != nil {
		wPrefix = fmt.Sprintf("w-%d-", cmd.Process.Pid)
	}

	p := &Proc{
		cmd:         cmd,
		stdin:       stdin,
		rd:          rd,
		ctrlRd:      ctrlRd,
		sem:         make(chan struct{}, h.PoolSize),
		shm:         shm,
		ownShm:      ownShm,
		wPrefix:     wPrefix,
		writeMu:     make(chan struct{}, 1),
		tickets:     make(map[uint64]*ticketState),
		onTelemetry: onTelemetry,
		readerDone:  make(chan struct{}),
		controlDone: make(chan struct{}),
		procExited:  make(chan struct{}),
		closeDone:   make(chan struct{}),
		closeBudget: closeBudget,
		retire:      retire,
		stall:       stall,
		pgid:        pgid,
	}
	go p.waitProc()
	go p.read(br)
	go p.readControl()
	return p, nil
}

// Telemetry returns the most recent memory telemetry snapshot received from the
// worker over the dedicated control pipe.
func (p *Proc) Telemetry() Telemetry {
	if p == nil {
		return Telemetry{}
	}
	p.telemetryMu.RLock()
	defer p.telemetryMu.RUnlock()
	return p.telemetry
}

// readControl reads periodic Telemetry frames from the dedicated control pipe
// without ever contending with the data pipe reader.
func (p *Proc) readControl() {
	defer close(p.controlDone)
	defer func() { _ = p.ctrlRd.Close() }()
	br := bufio.NewReader(p.ctrlRd)
	for {
		var t Telemetry
		if err := readFrame(br, maxControlFrame, &t); err != nil {
			return
		}
		if t.Op != "" && t.Op != opTelemetry {
			continue
		}
		p.telemetryMu.Lock()
		p.telemetry = t
		p.telemetryMu.Unlock()
		if p.onTelemetry != nil {
			p.onTelemetry(t)
		}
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
			p.cleanupWorkerShm()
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
		<-p.readerDone
		p.cleanupWorkerShm()
		return
	}
}

func (p *Proc) cleanupWorkerShm() {
	if p.shm != nil && p.wPrefix != "" {
		p.shm.cleanupWorkerFiles(p.wPrefix)
	}
}

func (p *Proc) read(initial *bufio.Reader) {
	src := &streamSrc{r: p.rd}
	br := detachBufio(initial, src)
	var cause error
	probed := false
	for {
		var resp response
		err := readFrame(br, maxResponseFrame, &resp)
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
		if !p.deliver(resp) {
			cause = fmt.Errorf("ipc: worker answered unknown id %d", resp.ID)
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

	var toFree []*Buffer
	p.mu.Lock()
	waitErr := p.waitErr
	if !p.closed {
		p.dead = workerExitError(cause, waitErr)
	}
	for id, t := range p.tickets {
		if t.tempBuf != nil {
			toFree = append(toFree, t.tempBuf)
			t.tempBuf = nil
		}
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
		if t.res != nil && t.res.shmRef != nil && p.shm != nil {
			_ = os.Remove(p.shm.dir + "/" + t.res.shmRef.File)
		}
		delete(p.tickets, id)
	}
	p.mu.Unlock()
	for _, b := range toFree {
		_ = b.Free()
	}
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
	if !p.exited() {
		p.killTree()
	}
}

// ownProcessGroup places the worker in its own process group (Setpgid).
// Pdeathsig is never used: it fires on creating-thread exit on Linux and does
// not exist on macOS (docs/ipc.md).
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
	var tempToFree *Buffer
	p.mu.Lock()
	t, ok := p.tickets[resp.ID]
	if !ok || t.res != nil {
		p.mu.Unlock()
		return false
	}
	<-p.sem
	if t.tempBuf != nil {
		tempToFree = t.tempBuf
		t.tempBuf = nil
	}
	res := result{out: resp.Out, shmRef: resp.Shm}
	if resp.Err != nil {
		res.err = resp.Err.decode()
		if errors.Is(res.err, gusset.ErrPanic) || errors.Is(res.err, gusset.ErrPoisoned) {
			p.poisoned = true
			p.notifyRetireLocked("engine poison")
		}
	}
	var dropShm *shmRef
	switch {
	case t.abandoned:
		dropShm = res.shmRef
		delete(p.tickets, resp.ID)
	case t.waiter != nil:
		t.waiter <- res
		delete(p.tickets, resp.ID)
	default:
		t.res = &res
	}
	p.mu.Unlock()
	if tempToFree != nil {
		_ = tempToFree.Free()
	}
	if dropShm != nil && p.shm != nil && validateShmName(dropShm.File) == nil {
		_ = os.Remove(p.shm.dir + "/" + dropShm.File)
	}
	return true
}

// NewBuffer allocates a host-owned shared-memory *Buffer of size n.
func (p *Proc) NewBuffer(n int) (*Buffer, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if err := p.refusal(); err != nil {
		return nil, err
	}
	if p.shm == nil {
		return nil, errors.New("ipc: shared-memory pool is not configured")
	}
	return p.shm.allocBuffer(n)
}

// Call submits in (<= 4 KiB) and waits for its result.
func (p *Proc) Call(ctx context.Context, in []byte) ([]byte, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	ticket, err := p.submitBytes(ctx, in)
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx, ticket)
}

// CallBuffer submits a shared-memory *Buffer and returns the response as a
// shared-memory *Buffer (zero base64 JSON copying for large payloads).
func (p *Proc) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	if p == nil {
		return nil, gusset.ErrNilHandle
	}
	if ctx == nil {
		return nil, gusset.ErrNilContext
	}
	if in == nil {
		return nil, gusset.ErrNilBuffer
	}
	ticket, err := p.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	out, err := p.WaitBuffer(ctx, ticket)
	runtime.KeepAlive(in)
	return out, err
}

// Submit sends a job to the worker and returns its ticket.
// in may be []byte (<= 4096 bytes), nil, *ipc.Buffer, or *gusset.Buffer.
func (p *Proc) Submit(ctx context.Context, in any) (uint64, error) {
	if p == nil {
		return 0, gusset.ErrNilHandle
	}
	if ctx == nil {
		return 0, gusset.ErrNilContext
	}
	id, _, err := p.submitAnyCounted(ctx, in)
	return id, err
}

func (p *Proc) submitBytes(ctx context.Context, in []byte) (uint64, error) {
	id, _, err := p.submitAnyCounted(ctx, in)
	return id, err
}

func (p *Proc) submitAnyCounted(ctx context.Context, in any) (id uint64, unsent bool, err error) {
	if err := p.refusal(); err != nil {
		return 0, true, err
	}
	var (
		inline  []byte
		ref     *shmRef
		tempBuf *Buffer
	)
	switch v := in.(type) {
	case nil:
	case []byte:
		if len(v) > maxInlineInput {
			return 0, true, gusset.ErrInputTooLarge
		}
		inline = v
	case *Buffer:
		if v == nil {
			return 0, true, gusset.ErrNilBuffer
		}
		v.mu.Lock()
		if v.freed.Load() {
			v.mu.Unlock()
			return 0, true, gusset.ErrNilBuffer
		}
		if v.file != "" && p.shm != nil && v.pool == p.shm {
			ref = &shmRef{File: v.file, Len: len(v.data)}
			v.mu.Unlock()
		} else {
			data := v.data
			v.mu.Unlock()
			if len(data) <= maxInlineInput {
				inline = data
			} else if p.shm != nil {
				tb, aerr := p.shm.adoptBytes(data)
				if aerr != nil {
					return 0, true, aerr
				}
				tempBuf = tb
				ref = &shmRef{File: tb.file, Len: len(data)}
			} else {
				return 0, true, gusset.ErrInputTooLarge
			}
		}
	case *gusset.SealedBuffer:
		if v == nil {
			return 0, true, gusset.ErrNilBuffer
		}
		seen := false
		rerr := v.Read(func(data []byte) error {
			if data == nil {
				return nil
			}
			seen = true
			if len(data) <= maxInlineInput {
				inline = append([]byte(nil), data...)
				return nil
			}
			if p.shm == nil {
				return gusset.ErrInputTooLarge
			}
			tb, aerr := p.shm.adoptBytes(data)
			if aerr != nil {
				return aerr
			}
			tempBuf = tb
			ref = &shmRef{File: tb.file, Len: len(data)}
			return nil
		})
		if !seen {
			// Freed, closed or empty: refused as before.
			return 0, true, gusset.ErrNilBuffer
		}
		if rerr != nil {
			return 0, true, rerr
		}
	default:
		return 0, true, errors.New("gusset: input must be []byte or *Buffer")
	}

	req := request{Op: opSubmit, In: inline, Shm: ref}
	if err := readContext(ctx, &req); err != nil {
		if tempBuf != nil {
			_ = tempBuf.Free()
		}
		return 0, true, err
	}

	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		if tempBuf != nil {
			_ = tempBuf.Free()
		}
		return 0, true, ctx.Err()
	case <-p.readerDone:
		if tempBuf != nil {
			_ = tempBuf.Free()
		}
		return 0, true, p.refusal()
	}
	req.TimeoutNS = relativeTimeout(ctx)

	p.mu.Lock()
	if err := p.refusalLocked(); err != nil {
		p.mu.Unlock()
		<-p.sem
		if tempBuf != nil {
			_ = tempBuf.Free()
		}
		return 0, true, err
	}
	p.next++
	req.ID = p.next
	p.tickets[req.ID] = &ticketState{tempBuf: tempBuf}
	p.mu.Unlock()

	if err := p.send(ctx, &req); err != nil {
		var toFree *Buffer
		p.mu.Lock()
		if t, ok := p.tickets[req.ID]; ok && t.res == nil {
			if t.tempBuf != nil {
				toFree = t.tempBuf
				t.tempBuf = nil
			}
			if t.waiter != nil {
				t.waiter <- result{err: err}
				t.waiter = nil
			}
			delete(p.tickets, req.ID)
			<-p.sem
		}
		p.mu.Unlock()
		if toFree != nil {
			_ = toFree.Free()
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
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if ctx.Done() != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				_ = p.stdin.SetWriteDeadline(time.Unix(1, 0))
			case <-stop:
			}
		}()
	}
	err := writeFrame(p.stdin, req, maxRequestFrame)
	close(stop)
	wg.Wait()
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

func (p *Proc) triggerRetire(cause string) {
	p.mu.Lock()
	p.notifyRetireLocked(cause)
	p.mu.Unlock()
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
	return !p.closed && !p.poisoned && p.dead == nil && !p.exited() && !p.retireSent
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

func (p *Proc) waitRaw(ctx context.Context, ticket uint64) (result, error) {
	if p == nil {
		return result{}, gusset.ErrNilHandle
	}
	if ctx == nil {
		return result{}, gusset.ErrNilContext
	}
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
	return result{}, ctx.Err()
}

// Wait waits for ticket's result and returns its bytes.
func (p *Proc) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	r, err := p.waitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.shmRef != nil {
		if p.shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return p.shm.readWorkerShmBytes(r.shmRef)
	}
	return r.out, nil
}

// WaitBuffer waits for ticket's result and returns it as a *Buffer (mapped
// directly from shared memory when large, or Go-heap backed when small).
func (p *Proc) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	r, err := p.waitRaw(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.shmRef != nil {
		if p.shm == nil {
			return nil, errors.New("ipc: received shm response without shm pool")
		}
		return p.shm.openWorkerShm(r.shmRef)
	}
	return newHeapBuffer(r.out), nil
}

// Discard gives up ticket's result without cancelling the work.
func (p *Proc) Discard(ticket uint64) error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	var dropShm *shmRef
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return gusset.ErrClosed
	}
	t, ok := p.tickets[ticket]
	switch {
	case !ok || t.abandoned:
		p.mu.Unlock()
		return gusset.ErrUnknownTicket
	case t.waiter != nil:
		p.mu.Unlock()
		return gusset.ErrTicketBusy
	case t.res != nil:
		dropShm = t.res.shmRef
		delete(p.tickets, ticket)
	default:
		t.abandoned = true
	}
	p.mu.Unlock()
	if dropShm != nil && p.shm != nil && validateShmName(dropShm.File) == nil {
		_ = os.Remove(p.shm.dir + "/" + dropShm.File)
	}
	return nil
}

// Close ends the worker using the configured CloseTimeout (default 5s). If the
// worker does not exit within the budget, its process group is SIGKILLed.
func (p *Proc) Close() error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	return p.CloseWithTimeout(p.closeBudget)
}

// CloseWithTimeout ends the worker, SIGKILLing its process group if it has not
// exited within budget.
func (p *Proc) CloseWithTimeout(budget time.Duration) error {
	if p == nil {
		return gusset.ErrNilHandle
	}
	if budget <= 0 {
		budget = defaultCloseBudget
	}
	var toFree []*Buffer
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.closeDone
		return p.closeErr
	}
	p.closed = true
	for id, t := range p.tickets {
		if t.tempBuf != nil {
			toFree = append(toFree, t.tempBuf)
			t.tempBuf = nil
		}
		if t.res != nil {
			if t.res.shmRef != nil && p.shm != nil && validateShmName(t.res.shmRef.File) == nil {
				_ = os.Remove(p.shm.dir + "/" + t.res.shmRef.File)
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
	for _, b := range toFree {
		_ = b.Free()
	}
	defer close(p.closeDone)

	timer := time.NewTimer(budget)
	defer timer.Stop()
	p.closeStdin()
	select {
	case <-p.readerDone:
	case <-timer.C:
		p.killTree()
		_ = p.rd.Close()
		_ = p.ctrlRd.Close()
		<-p.readerDone
		p.closeErr = fmt.Errorf("ipc: worker did not exit within %v of Close and was killed", budget)
	}
	_ = p.ctrlRd.Close()
	<-p.controlDone
	if p.ownShm && p.shm != nil {
		p.shm.close()
	} else {
		p.cleanupWorkerShm()
	}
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
			return fmt.Errorf("ipc: opcode context value must be uint32 (gusset.ContextWithOpcode), got %T", v)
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
