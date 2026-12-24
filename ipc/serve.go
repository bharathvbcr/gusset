package ipc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

// EnvProtocolFD names the environment variable Start sets for the worker's
// response pipe descriptor. Stdout stays the engine's own.
const EnvProtocolFD = "GUSSET_IPC_PROTOCOL_FD"

// EnvControlFD names the environment variable Start sets for the worker's
// dedicated control/telemetry pipe descriptor. Control frames never share the
// blocking data pipe.
const EnvControlFD = "GUSSET_IPC_CONTROL_FD"

// defaultTelemetryInterval is how often ServeWithOptions emits Telemetry frames
// on the dedicated control pipe when Telemetry is configured and no interval is
// specified.
const defaultTelemetryInterval = 200 * time.Millisecond

// Caller is the byte-oriented Handle contract shared by in-process
// *gusset.Handle, out-of-process *Proc, and supervised *Supervisor.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

// BufferCaller is the shared-memory Buffer contract implemented by *Proc and
// *Supervisor for zero-copy large tensor payloads.
type BufferCaller interface {
	Caller
	NewBuffer(n int) (*Buffer, error)
	CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error)
}

// gussetBufferHandle is the subset of *gusset.Handle used by Serve to transfer
// large shared-memory payloads into the worker's in-process Rust engine without
// hitting the 4 KiB inline limit (R16).
type gussetBufferHandle interface {
	NewStagingBuffer(n int) (*gusset.StagingBuffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.SealedBuffer, error)
}

var (
	_ Caller       = (*gusset.Handle)(nil)
	_ Caller       = (*Proc)(nil)
	_ Caller       = (*Supervisor)(nil)
	_ BufferCaller = (*Proc)(nil)
	_ BufferCaller = (*Supervisor)(nil)
)

// ProtocolOut returns the worker's response pipe opened from EnvProtocolFD
// with CLOEXEC set so grandchild execs cannot hold the pipe open.
func ProtocolOut() (*os.File, error) {
	v := os.Getenv(EnvProtocolFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("ipc: %s=%q is not a protocol descriptor; was this process started by ipc.Start?", EnvProtocolFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-ipc-protocol")
	syscall.CloseOnExec(fd)
	return f, nil
}

// ControlOut returns the worker's dedicated control/telemetry pipe opened from
// EnvControlFD with CLOEXEC set. Returns (nil, nil) if EnvControlFD is unset.
func ControlOut() (*os.File, error) {
	v := os.Getenv(EnvControlFD)
	if v == "" {
		return nil, nil
	}
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("ipc: %s=%q is not a control descriptor", EnvControlFD, v)
	}
	f := os.NewFile(uintptr(fd), "gusset-ipc-control")
	syscall.CloseOnExec(fd)
	return f, nil
}

// ServeOptions configures optional worker features for ServeWithOptions.
type ServeOptions struct {
	// ControlOut is the dedicated control pipe for periodic Telemetry frames.
	// If nil, no telemetry frames are written.
	ControlOut io.Writer
	// Telemetry collects a point-in-time memory snapshot for this worker.
	// When nil and ControlOut is non-nil, gusset.Stats() is reported.
	Telemetry func() Telemetry
	// TelemetryInterval is how often Telemetry is written to ControlOut.
	// Zero defaults to defaultTelemetryInterval (200ms).
	TelemetryInterval time.Duration
	// ShmDir is the host-owned directory for shared-memory segments.
	// Empty defaults to os.Getenv(EnvShmDir).
	ShmDir string
	// Generation tags emitted Telemetry frames with this worker's generation.
	Generation uint64
}

// Serve runs the worker loop with default options (reading EnvShmDir and
// EnvControlFD automatically when present).
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	ctrl, err := ControlOut()
	if err != nil {
		return err
	}
	if ctrl != nil {
		defer func() { _ = ctrl.Close() }()
	}
	return ServeWithOptions(r, w, h, poolSize, ServeOptions{
		ControlOut: ctrl,
		ShmDir:     ShmDir(),
	})
}

// ServeWithOptions runs the worker loop. It announces poolSize, dispatches
// requests concurrently on h, transfers large payloads via ShmDir, and streams
// periodic Telemetry frames on ControlOut independently of the data pipe w.
func ServeWithOptions(r io.Reader, w io.Writer, h Caller, poolSize int, opts ServeOptions) error {
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("ipc: pool size %d outside [1, %d]", poolSize, gusset.MaxPoolSize)
	}
	shmDir := opts.ShmDir
	if shmDir == "" {
		shmDir = ShmDir()
	}

	var wmu sync.Mutex
	send := func(resp *response) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeFrame(w, resp, maxResponseFrame)
	}
	if err := send(&response{Op: opHello, Version: protocolVersion, PoolSize: poolSize}); err != nil {
		return err
	}

	// Start dedicated control-channel telemetry loop if ControlOut is wired.
	var (
		telemetryStop chan struct{}
		telemetryDone chan struct{}
	)
	if opts.ControlOut != nil {
		interval := opts.TelemetryInterval
		if interval <= 0 {
			interval = defaultTelemetryInterval
		}
		collect := opts.Telemetry
		if collect == nil {
			collect = func() Telemetry {
				st := gusset.Stats()
				return Telemetry{
					HostHeapLiveBytes: st.LiveBytes,
					HostHeapPeakBytes: st.PeakBytes,
				}
			}
		}
		telemetryStop = make(chan struct{})
		telemetryDone = make(chan struct{})
		go func() {
			defer close(telemetryDone)
			emit := func() bool {
				t := collect()
				t.Op = opTelemetry
				if t.Generation == 0 {
					t.Generation = opts.Generation
				}
				if t.TimestampUnixNano == 0 {
					t.TimestampUnixNano = time.Now().UnixNano()
				}
				return writeFrame(opts.ControlOut, &t, maxControlFrame) == nil
			}
			if !emit() {
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-telemetryStop:
					return
				case <-ticker.C:
					if !emit() {
						return
					}
				}
			}
		}()
	}

	var (
		mu      sync.Mutex
		cancels = make(map[uint64]context.CancelFunc)
		wg      sync.WaitGroup
		sendErr error
		shmSeq  atomic.Uint64
		pid     = os.Getpid()
	)
	stop := func() {
		if telemetryStop != nil {
			close(telemetryStop)
			<-telemetryDone
			telemetryStop = nil
		}
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		wg.Wait()
	}

	br := bufio.NewReader(r)
	for {
		var req request
		if err := readFrame(br, maxRequestFrame, &req); err != nil {
			stop()
			if errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch req.Op {
		case opSubmit:
			ctx, cancel := requestContext(req)
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				cancel()
				stop()
				return fmt.Errorf("ipc: duplicate in-flight id %d", req.ID)
			}
			cancels[req.ID] = cancel
			mu.Unlock()
			reqCopy := req
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := runRequest(ctx, h, shmDir, &reqCopy)
				mu.Lock()
				delete(cancels, reqCopy.ID)
				mu.Unlock()
				cancel()

				resp := response{ID: reqCopy.ID, Err: encodeError(err)}
				if err == nil {
					if len(out) > maxInlineInput && shmDir != "" {
						ref, serr := workerWriteShm(shmDir, pid, shmSeq.Add(1), out)
						if serr != nil {
							resp.Err = encodeError(serr)
						} else {
							resp.Shm = ref
						}
					} else {
						resp.Out = out
					}
				}
				if werr := send(&resp); werr != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, werr)
					mu.Unlock()
				}
			}()
		case opCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("ipc: unknown op %q", req.Op)
		}
	}
}

func runRequest(ctx context.Context, h Caller, shmDir string, req *request) ([]byte, error) {
	payload := req.In
	if req.Shm != nil {
		var err error
		payload, err = workerReadShm(shmDir, req.Shm)
		if err != nil {
			return nil, err
		}
	}
	if len(payload) > maxInlineInput {
		if bh, ok := h.(gussetBufferHandle); ok {
			staging, err := bh.NewStagingBuffer(len(payload))
			if err != nil {
				return nil, err
			}
			if err := staging.Write(func(dst []byte) error {
				if len(dst) < len(payload) {
					return errors.New("ipc: worker buffer view is short")
				}
				copy(dst, payload)
				return nil
			}); err != nil {
				_ = staging.Free()
				return nil, err
			}
			buf, err := staging.Seal()
			if err != nil {
				_ = staging.Free()
				return nil, err
			}
			defer func() { _ = buf.Free() }()
			ticket, err := h.Submit(ctx, buf)
			if err != nil {
				return nil, err
			}
			outBuf, err := bh.WaitBuffer(ctx, ticket)
			runtime.KeepAlive(buf)
			if err != nil {
				return nil, err
			}
			defer func() { _ = outBuf.Free() }()
			var out []byte
			if err := outBuf.Read(func(view []byte) error {
				out = make([]byte, len(view))
				copy(out, view)
				return nil
			}); err != nil {
				return nil, err
			}
			return out, nil
		}
	}
	ticket, err := h.Submit(ctx, payload)
	if err != nil {
		return nil, err
	}
	return h.Wait(ctx, ticket)
}

type wireTrace [24]byte

func (t wireTrace) TraceID() (id [16]byte) { copy(id[:], t[:16]); return id }
func (t wireTrace) SpanID() (id [8]byte)   { copy(id[:], t[16:]); return id }

func requestContext(req request) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Opcode != nil {
		ctx = gusset.ContextWithOpcode(ctx, *req.Opcode)
	}
	if req.Trace != nil {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace(*req.Trace))
	}
	if req.TimeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(req.TimeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}
