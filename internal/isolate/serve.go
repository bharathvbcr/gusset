package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
	"github.com/bharathvbcr/gusset/internal/shm"
)

var (
	contextDeadlineExceeded = context.DeadlineExceeded
	contextCanceled         = context.Canceled
)

// EnvControlFD names the environment variable Start sets for the worker: the
// descriptor number of the AF_UNIX control socket used for out-of-band
// heartbeats, AllocStats snapshots, and SCM_RIGHTS shared-memory attachment.
const EnvControlFD = "GUSSET_ISOLATE_CONTROL_FD"

// Caller is the byte-oriented Handle contract both modes keep: *gusset.Handle
// in process, *Proc out of process, and *Supervisor.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

// bufferCaller is the optional zero-copy buffer interface implemented by
// *gusset.Handle, *Proc, and *Supervisor.
type bufferCaller interface {
	NewBuffer(n int) (*gusset.Buffer, error)
	CallBuffer(ctx context.Context, in *gusset.Buffer) (*gusset.Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error)
}

// EngineProber may be implemented by a Caller passed to Serve to customize
// the heartbeat engine liveness probe.
type EngineProber interface {
	Probe(ctx context.Context) error
}

// handleUnwrapper may be implemented by wrappers around *gusset.Handle so
// Serve can inspect stranded Rust permits during heartbeat liveness checks.
type handleUnwrapper interface {
	UnwrapHandle() *gusset.Handle
}

var (
	_ Caller       = (*gusset.Handle)(nil)
	_ Caller       = (*Proc)(nil)
	_ Caller       = (*Supervisor)(nil)
	_ bufferCaller = (*gusset.Handle)(nil)
	_ bufferCaller = (*Proc)(nil)
	_ bufferCaller = (*Supervisor)(nil)
)

// openControlConn opens the worker end of the AF_UNIX control socketpair when
// EnvControlFD is set, or returns (nil, nil) when running without a control
// channel (e.g. direct unit tests of Serve).
func openControlConn() (*net.UnixConn, error) {
	v := os.Getenv(EnvControlFD)
	if v == "" {
		return nil, nil
	}
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlFD, v)
	}
	return shm.WrapUnixFD(fd, "gusset-control-worker")
}

const maxWorkerIdleOutSegs = 8

type workerControl struct {
	conn     *net.UnixConn
	writeMu  sync.Mutex
	done     chan struct{}
	closeOne sync.Once

	mu         sync.Mutex
	hostSegs   map[uint64]*shm.Segment
	outSegs    map[uint64]*shm.Segment
	outIdle    []uint64
	nextOutID  uint64
	attachWait map[uint64]chan struct{}
	closed     bool

	lastLive atomic.Uint64
	lastPeak atomic.Uint64
}

func newWorkerControl(conn *net.UnixConn) *workerControl {
	return &workerControl{
		conn:       conn,
		done:       make(chan struct{}),
		hostSegs:   make(map[uint64]*shm.Segment),
		outSegs:    make(map[uint64]*shm.Segment),
		nextOutID:  (1 << 63) | 1,
		attachWait: make(map[uint64]chan struct{}),
	}
}

func (wc *workerControl) sendCtrl(f ctrlFrame, fd int) error {
	b := encodeCtrl(f)
	wc.writeMu.Lock()
	err := shm.SendMsg(wc.conn, b[:], fd)
	wc.writeMu.Unlock()
	return err
}

func (wc *workerControl) getHostSeg(id uint64) (*shm.Segment, bool) {
	wc.mu.Lock()
	seg, ok := wc.hostSegs[id]
	wc.mu.Unlock()
	return seg, ok
}

func (wc *workerControl) acquireOutSeg(size int) (uint64, *shm.Segment, error) {
	wc.mu.Lock()
	if wc.closed {
		wc.mu.Unlock()
		return 0, nil, gusset.ErrClosed
	}
	// Reuse a cached output segment of compatible size to avoid per-call
	// memfd/mmap/page-fault overhead.
	bestIdx := -1
	bestCap := 0
	for i, id := range wc.outIdle {
		seg := wc.outSegs[id]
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
		id := wc.outIdle[bestIdx]
		wc.outIdle[bestIdx] = wc.outIdle[len(wc.outIdle)-1]
		wc.outIdle = wc.outIdle[:len(wc.outIdle)-1]
		seg := wc.outSegs[id]
		wc.mu.Unlock()
		return id, seg, nil
	}
	id := wc.nextOutID
	wc.nextOutID++
	waitCh := make(chan struct{})
	wc.attachWait[id] = waitCh
	wc.mu.Unlock()

	fd, seg, err := shm.Create(size)
	if err != nil {
		wc.mu.Lock()
		delete(wc.attachWait, id)
		wc.mu.Unlock()
		return 0, nil, err
	}
	wc.mu.Lock()
	if wc.closed {
		delete(wc.attachWait, id)
		wc.mu.Unlock()
		_ = os.NewFile(uintptr(fd), "shm-tmp").Close()
		_ = seg.UnmapImmediate()
		return 0, nil, gusset.ErrClosed
	}
	wc.outSegs[id] = seg
	wc.mu.Unlock()

	sendErr := wc.sendCtrl(ctrlFrame{
		Op:   ctrlOpShmAttach,
		Arg1: id,
		Arg2: uint64(seg.Cap()),
	}, fd)
	_ = os.NewFile(uintptr(fd), "shm-sent").Close()
	if sendErr != nil {
		wc.mu.Lock()
		delete(wc.attachWait, id)
		delete(wc.outSegs, id)
		wc.mu.Unlock()
		_ = seg.UnmapImmediate()
		return 0, nil, sendErr
	}

	select {
	case <-waitCh:
		return id, seg, nil
	case <-wc.done:
		return 0, nil, gusset.ErrClosed
	}
}

func (wc *workerControl) releaseOutSeg(id uint64) {
	wc.mu.Lock()
	if wc.closed {
		wc.mu.Unlock()
		return
	}
	if _, ok := wc.outSegs[id]; !ok {
		wc.mu.Unlock()
		return
	}
	if len(wc.outIdle) < maxWorkerIdleOutSegs {
		wc.outIdle = append(wc.outIdle, id)
	}
	wc.mu.Unlock()
}

func (wc *workerControl) reportStatsIfChanged() {
	if wc == nil {
		return
	}
	st := ffi.GetAllocStats()
	prevLive := wc.lastLive.Load()
	prevPeak := wc.lastPeak.Load()
	if st.LiveBytes == prevLive && st.PeakBytes == prevPeak {
		return
	}
	wc.lastLive.Store(st.LiveBytes)
	wc.lastPeak.Store(st.PeakBytes)
	_ = wc.sendCtrl(ctrlFrame{
		Op:   ctrlOpStats,
		Arg1: st.LiveBytes,
		Arg2: st.PeakBytes,
		Arg3: st.AllocCount,
	}, -1)
}

func (wc *workerControl) close() {
	wc.closeOne.Do(func() {
		wc.mu.Lock()
		wc.closed = true
		for id, ch := range wc.attachWait {
			close(ch)
			delete(wc.attachWait, id)
		}
		for id, seg := range wc.hostSegs {
			_ = seg.UnmapImmediate()
			delete(wc.hostSegs, id)
		}
		for id, seg := range wc.outSegs {
			_ = seg.UnmapImmediate()
			delete(wc.outSegs, id)
		}
		wc.outIdle = nil
		wc.mu.Unlock()
		_ = wc.conn.Close()
		close(wc.done)
	})
}

func unwrapInFlight(h Caller) (int, bool) {
	if u, ok := h.(handleUnwrapper); ok {
		return shm.HandleInFlight(u.UnwrapHandle())
	}
	return shm.HandleInFlight(h)
}

func (wc *workerControl) loop(h Caller, poolSize int, activeJobs *atomic.Int32) {
	defer wc.close()

	var (
		strandedMu    sync.Mutex
		strandedSince time.Time
	)

	// Periodic lightweight stats check so allocations made between jobs
	// become visible to host Stats()/AdviseMemoryLimit promptly.
	statsDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				wc.reportStatsIfChanged()
			case <-statsDone:
				return
			}
		}
	}()
	defer close(statsDone)

	var buf [ctrlHeaderSize]byte
	for {
		fd, err := shm.RecvMsg(wc.conn, buf[:])
		if err != nil {
			return
		}
		f := decodeCtrl(buf)
		switch f.Op {
		case ctrlOpShmAttach:
			if fd < 0 {
				return
			}
			seg, aerr := shm.Attach(fd, int(f.Arg2))
			if aerr != nil {
				return
			}
			wc.mu.Lock()
			if wc.closed {
				wc.mu.Unlock()
				_ = seg.UnmapImmediate()
				return
			}
			wc.hostSegs[f.Arg1] = seg
			wc.mu.Unlock()
			if serr := wc.sendCtrl(ctrlFrame{Op: ctrlOpShmAttachOK, Arg1: f.Arg1}, -1); serr != nil {
				return
			}

		case ctrlOpShmAttachOK:
			wc.mu.Lock()
			if ch, ok := wc.attachWait[f.Arg1]; ok {
				close(ch)
				delete(wc.attachWait, f.Arg1)
			}
			wc.mu.Unlock()

		case ctrlOpShmRelease:
			wc.releaseOutSeg(f.Arg1)

		case ctrlOpShmUnmap:
			wc.mu.Lock()
			seg, ok := wc.hostSegs[f.Arg1]
			delete(wc.hostSegs, f.Arg1)
			wc.mu.Unlock()
			if ok && seg != nil {
				_ = seg.UnmapImmediate()
			}
			if serr := wc.sendCtrl(ctrlFrame{Op: ctrlOpShmUnmapOK, Arg1: f.Arg1}, -1); serr != nil {
				return
			}

		case ctrlOpPing:
			// Run engine probe in its own goroutine so a wedged engine never
			// blocks SHM attach/unmap messages on the control loop.
			ping := f
			go func() {
				probeBudget := time.Duration(ping.Arg1)
				if probeBudget <= 0 {
					probeBudget = 500 * time.Millisecond
				}
				var flags uint8

				// 1. Detect a wedged Rust thread even when idle permits exist:
				// if gusset.Handle holds more permits than Serve has active
				// jobs, at least one cancelled job is still stuck inside Rust.
				inFlight, hasHandle := unwrapInFlight(h)
				active := int(activeJobs.Load())
				strandedMu.Lock()
				if hasHandle && inFlight > active {
					if strandedSince.IsZero() {
						strandedSince = time.Now()
					} else if time.Since(strandedSince) >= probeBudget {
						flags |= ctrlFlagUnhealthy
					}
				} else {
					strandedSince = time.Time{}
				}
				strandedMu.Unlock()

				// 2. Active engine probe wired to heartbeat responses.
				if flags&ctrlFlagUnhealthy == 0 {
					pctx, pcancel := context.WithTimeout(context.Background(), probeBudget)
					if prober, ok := h.(EngineProber); ok {
						if err := prober.Probe(pctx); err != nil {
							flags |= ctrlFlagUnhealthy
						}
					} else if active < poolSize {
						// Submit a 0-byte probe to verify a Rust worker thread
						// responds. Application errors still prove liveness;
						// only timeouts, cancellation, or poison fail.
						if _, err := h.Call(pctx, nil); err != nil {
							if errors.Is(err, context.DeadlineExceeded) ||
								errors.Is(err, context.Canceled) ||
								errors.Is(err, gusset.ErrPoisoned) ||
								errors.Is(err, gusset.ErrPanic) {
								flags |= ctrlFlagUnhealthy
							}
						}
					}
					pcancel()
				}

				st := ffi.GetAllocStats()
				wc.lastLive.Store(st.LiveBytes)
				wc.lastPeak.Store(st.PeakBytes)
				_ = wc.sendCtrl(ctrlFrame{
					Op:    ctrlOpPong,
					Flags: flags,
					Seq:   ping.Seq,
					Arg1:  st.LiveBytes,
					Arg2:  st.PeakBytes,
					Arg3:  st.AllocCount,
				}, -1)
			}()
		}
	}
}

// Serve is the worker half. It announces protocolVersion and poolSize, then runs
// each submit frame read from r on h and writes its result to w, in completion
// order. When EnvControlFD is set, it also serves out-of-band heartbeats,
// AllocStats snapshots, and POSIX shared-memory segment attachment on the
// dedicated control socket without blocking behind data-pipe writes.
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("isolate: pool size %d outside [1, %d]", poolSize, gusset.MaxPoolSize)
	}

	ctrlConn, err := openControlConn()
	if err != nil {
		return err
	}
	var wc *workerControl
	var activeJobs atomic.Int32
	if ctrlConn != nil {
		wc = newWorkerControl(ctrlConn)
		go wc.loop(h, poolSize, &activeJobs)
		defer wc.close()
	}

	var wmu sync.Mutex
	send := func(resp *response) error {
		wmu.Lock()
		err := writeResponse(w, resp)
		wmu.Unlock()
		return err
	}
	if err := send(&response{Op: opBinHello, Version: protocolVersion, PoolSize: poolSize}); err != nil {
		return err
	}

	var (
		mu      sync.Mutex
		cancels = make(map[uint64]context.CancelFunc)
		wg      sync.WaitGroup
		sendErr error
	)
	stop := func() {
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		wg.Wait()
	}

	bc, hasBufCaller := h.(bufferCaller)
	br := bufio.NewReader(r)
	for {
		var req request
		if err := readRequest(br, &req); err != nil {
			stop()
			if errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch req.Op {
		case opBinSubmit:
			ctx, cancel := requestContext(&req)
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				cancel()
				stop()
				return fmt.Errorf("isolate: duplicate in-flight id %d", req.ID)
			}
			cancels[req.ID] = cancel
			mu.Unlock()
			activeJobs.Add(1)
			reqCopy := req
			wg.Go(func() {
				resp := executeJob(ctx, h, bc, hasBufCaller, wc, &reqCopy)
				activeJobs.Add(-1)
				mu.Lock()
				delete(cancels, reqCopy.ID)
				mu.Unlock()
				cancel()
				if wc != nil {
					wc.reportStatsIfChanged()
				}
				if err := send(&resp); err != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, err)
					mu.Unlock()
				}
			})
		case opBinCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("isolate: unknown op %d", req.Op)
		}
	}
}

func executeJob(ctx context.Context, h Caller, bc bufferCaller, hasBufCaller bool, wc *workerControl, req *request) response {
	resp := response{Op: opBinResult, ID: req.ID}

	var inBytes []byte
	if req.Flags&reqFlagShmPayload != 0 {
		if wc == nil {
			resp.Err = encodeError(errors.New("isolate: shared-memory request without control channel"))
			return resp
		}
		seg, ok := wc.getHostSeg(req.ShmID)
		if !ok || int(req.PayloadLen) > seg.Cap() {
			resp.Err = encodeError(fmt.Errorf("isolate: unknown or undersized shm segment %d", req.ShmID))
			return resp
		}
		inBytes = seg.Data()[:req.PayloadLen]
	} else {
		inBytes = req.In
	}

	// Execute on the worker's *gusset.Handle using zero-copy Buffer paths when
	// input or output exceeds the 4 KiB inline threshold or caller wants SHM.
	if hasBufCaller && (len(inBytes) > maxInlineInput || wc != nil) {
		var (
			ticket uint64
			err    error
			inBuf  *gusset.Buffer
		)
		if len(inBytes) > maxInlineInput {
			inBuf, err = bc.NewBuffer(len(inBytes))
			if err != nil {
				resp.Err = encodeError(err)
				return resp
			}
			copy(inBuf.Bytes(), inBytes)
			ticket, err = h.Submit(ctx, inBuf)
			if err != nil {
				_ = inBuf.Free()
				resp.Err = encodeError(err)
				return resp
			}
		} else {
			ticket, err = h.Submit(ctx, inBytes)
			if err != nil {
				resp.Err = encodeError(err)
				return resp
			}
		}

		outBuf, err := bc.WaitBuffer(ctx, ticket)
		if inBuf != nil {
			_ = inBuf.Free()
		}
		if err != nil {
			resp.Err = encodeError(err)
			return resp
		}
		outBytes := outBuf.Bytes()
		// Return via SHM when result > 4 KiB (and control channel is active).
		if wc != nil && len(outBytes) > maxInlineInput {
			shmID, outSeg, aerr := wc.acquireOutSeg(len(outBytes))
			if aerr != nil {
				_ = outBuf.Free()
				resp.Err = encodeError(aerr)
				return resp
			}
			copy(outSeg.Data()[:len(outBytes)], outBytes)
			_ = outBuf.Free()
			resp.Flags = respFlagShmPayload
			resp.ShmID = shmID
			resp.PayloadLen = uint32(len(outBytes))
			return resp
		}
		// Small result (<= 4 KiB): return inline in binary frame.
		if len(outBytes) > 0 {
			cp := make([]byte, len(outBytes))
			copy(cp, outBytes)
			resp.Out = cp
		}
		_ = outBuf.Free()
		return resp
	}

	out, err := run(ctx, h, inBytes)
	if err != nil {
		resp.Err = encodeError(err)
		return resp
	}
	resp.Out = out
	return resp
}

// run is Call through Submit and Wait, so a cancel frame reaches a job that is
// already running: Wait with a cancelled context cancels it in Rust.
func run(ctx context.Context, h Caller, in []byte) ([]byte, error) {
	ticket, err := h.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return h.Wait(ctx, ticket)
}

// wireTrace is a TraceFlagsCarrier rebuilt from a request's trace fields.
type wireTrace struct {
	ids   [24]byte
	flags byte
}

func (t wireTrace) TraceID() (id [16]byte) { copy(id[:], t.ids[:16]); return id }
func (t wireTrace) SpanID() (id [8]byte)   { copy(id[:], t.ids[16:]); return id }
func (t wireTrace) TraceFlags() byte       { return t.flags }

func requestContext(req *request) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Flags&reqFlagHasOpcode != 0 {
		ctx = gusset.ContextWithOpcode(ctx, req.Opcode)
	}
	if req.Flags&reqFlagHasTrace != 0 {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace{ids: req.Trace, flags: req.TraceFlags})
	}
	if req.TimeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(req.TimeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}
