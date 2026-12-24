package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/bharathvbcr/gusset"
)

var (
	contextDeadlineExceeded = context.DeadlineExceeded
	contextCanceled         = context.Canceled
)

// Caller is the byte-oriented Handle contract both modes keep: *gusset.Handle
// in process, *Proc out of process. The Buffer methods (NewBuffer,
// CallBuffer, WaitBuffer) are not in it: a *gusset.Buffer is Rust memory
// mapped into this process, and the out-of-process equivalent is the shared
// memory segment iceoryx2 would provide.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

// bufferAllocator and bufferWaiter are optional interfaces implemented by
// *gusset.Handle (and wrappers embedding it). Serve uses them to promote
// []byte inputs larger than inProcInlineLimit (4096 B) into Rust-owned Buffers
// and to stream large results out of Rust Buffers without an extra Go copy.
type bufferAllocator interface {
	NewBuffer(n int) (*gusset.Buffer, error)
}

type bufferWaiter interface {
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error)
}

var (
	_ Caller = (*gusset.Handle)(nil)
	_ Caller = (*Proc)(nil)
	_ Caller = (*Supervisor)(nil)
)

// Serve is the worker half. It announces poolSize, then runs each submit
// frame read from r on h and writes its result to w, in completion order. It
// returns when r ends — the host closed the pipe or exited — after cancelling
// and answering everything still in flight, or on the first malformed frame.
// The caller still owns h and closes it.
//
// When Start passed dedicated control pipes (EnvControlInFD / EnvControlOutFD),
// Serve automatically runs a side-channel control loop that answers supervisor
// heartbeat pings with current gusset.Stats() and stuck-cancel telemetry so
// large data writes never starve liveness checks.
//
// poolSize must be h's pool size: the host bounds its in-flight submissions
// by it, so the worker's own semaphore never queues (R11).
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("isolate: pool size %d outside [1, %d]", poolSize, gusset.MaxPoolSize)
	}
	var wmu sync.Mutex
	send := func(resp *response) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeResponse(w, resp, maxResponseFrame)
	}
	if err := send(&response{Op: opHello, Version: protocolVersion, PoolSize: poolSize}); err != nil {
		return err
	}

	var (
		mu          sync.Mutex
		cancels     = make(map[uint64]context.CancelFunc)
		cancelledAt = make(map[uint64]time.Time)
		detachedAt  = make(map[uint64]time.Time)
		wg          sync.WaitGroup
		sendErr     error
	)

	// Start the dedicated control-pipe loop when Start provided one.
	var ctrlDone chan struct{}
	var closeCtrl func()
	if ctrlIn, ctrlOut, ok, cerr := ControlPipes(); cerr == nil && ok {
		ctrlDone = make(chan struct{})
		var ctrlOnce sync.Once
		closeCtrl = func() {
			ctrlOnce.Do(func() {
				_ = ctrlIn.Close()
				_ = ctrlOut.Close()
			})
		}
		go func() {
			defer close(ctrlDone)
			defer closeCtrl()
			cbr := bufio.NewReader(ctrlIn)
			for {
				ping, perr := readControlPing(cbr)
				if perr != nil {
					return
				}
				var oldestNS uint64
				now := time.Now()
				mu.Lock()
				for _, ts := range cancelledAt {
					if d := now.Sub(ts); d > 0 && uint64(d.Nanoseconds()) > oldestNS {
						oldestNS = uint64(d.Nanoseconds())
					}
				}
				for _, ts := range detachedAt {
					if d := now.Sub(ts); d > 0 && uint64(d.Nanoseconds()) > oldestNS {
						oldestNS = uint64(d.Nanoseconds())
					}
				}
				mu.Unlock()
				st := gusset.Stats()
				pong := ctrlPong{
					Seq:               ping.Seq,
					LiveBytes:         st.LiveBytes,
					PeakBytes:         st.PeakBytes,
					AllocCount:        st.AllocCount,
					OldestCancelledNS: oldestNS,
				}
				if werr := writeControlPong(ctrlOut, pong); werr != nil {
					return
				}
			}
		}()
	}

	stop := func() {
		if closeCtrl != nil {
			closeCtrl()
		}
		mu.Lock()
		for _, cancel := range cancels {
			cancel()
		}
		mu.Unlock()
		wg.Wait()
		if ctrlDone != nil {
			<-ctrlDone
		}
	}

	maxInput := maxInlineInput
	if v := os.Getenv(envMaxInputBytes); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= gusset.MaxBufferBytes {
			maxInput = n
		}
	}
	br := bufio.NewReader(r)
	for {
		var req request
		if err := readRequest(br, maxRequestFrame, &req); err != nil {
			stop()
			if errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch req.Op {
		case opSubmit:
			if req.ID == 0 {
				stop()
				return errors.New("isolate: submit id 0 is invalid")
			}
			if len(req.In) > maxInput {
				stop()
				return fmt.Errorf("isolate: inline input of %d bytes exceeds the %d-byte limit", len(req.In), maxInput)
			}
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				stop()
				return fmt.Errorf("isolate: duplicate in-flight id %d", req.ID)
			}
			if len(cancels) >= poolSize {
				mu.Unlock()
				stop()
				return fmt.Errorf("isolate: in-flight submits exceed pool size %d", poolSize)
			}
			ctx, cancel := requestContext(req)
			cancels[req.ID] = cancel
			mu.Unlock()
			id := req.ID
			in := req.In
			wg.Go(func() {
				err := runAndSend(ctx, h, id, in, send, func(detached bool) {
					mu.Lock()
					delete(cancels, id)
					delete(cancelledAt, id)
					if detached {
						detachedAt[id] = time.Now()
					}
					mu.Unlock()
					cancel()
				})
				if err != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, err)
					mu.Unlock()
				}
			})
		case opCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
				if _, already := cancelledAt[req.ID]; !already {
					cancelledAt[req.ID] = time.Now()
				}
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("isolate: unknown op %q", req.Op)
		}
	}
}

// runAndSend runs one job through Submit and Wait (or WaitBuffer when h
// supports it, avoiding an extra Go heap copy on the worker side), promotes
// inputs larger than inProcInlineLimit into a *gusset.Buffer when h supports
// NewBuffer, runs cleanup once the job completes, and sends the response frame.
func isWaitDetach(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*gusset.Error](err); ok {
		return false
	}
	return errors.Is(err, contextDeadlineExceeded) || errors.Is(err, contextCanceled)
}

func runAndSend(ctx context.Context, h Caller, id uint64, in []byte, send func(*response) error, cleanup func(detached bool)) error {
	var submitArg any = in
	if len(in) > inProcInlineLimit {
		if ba, ok := h.(bufferAllocator); ok {
			buf, err := ba.NewBuffer(len(in))
			if err != nil {
				cleanup(false)
				return send(&response{ID: id, Err: encodeError(err)})
			}
			defer func() { _ = buf.Free() }()
			if werr := buf.Write(func(dst []byte) error {
				copy(dst, in)
				return nil
			}); werr != nil {
				cleanup(false)
				return send(&response{ID: id, Err: encodeError(werr)})
			}
			submitArg = buf
		}
	}
	ticket, err := h.Submit(ctx, submitArg)
	if err != nil {
		cleanup(false)
		return send(&response{ID: id, Err: encodeError(err)})
	}
	if bw, ok := h.(bufferWaiter); ok {
		outBuf, werr := bw.WaitBuffer(ctx, ticket)
		cleanup(isWaitDetach(werr))
		if werr != nil {
			return send(&response{ID: id, Err: encodeError(werr)})
		}
		if outBuf != nil {
			defer func() { _ = outBuf.Free() }()
			return outBuf.Read(func(out []byte) error {
				return send(&response{ID: id, Out: out})
			})
		}
		return send(&response{ID: id})
	}
	out, werr := h.Wait(ctx, ticket)
	cleanup(isWaitDetach(werr))
	return send(&response{ID: id, Out: out, Err: encodeError(werr)})
}

// wireTrace is a TraceFlagsCarrier rebuilt from a request's trace fields.
type wireTrace struct {
	ids   [24]byte
	flags byte
}

func (t wireTrace) TraceID() (id [16]byte) { copy(id[:], t.ids[:16]); return id }
func (t wireTrace) SpanID() (id [8]byte)   { copy(id[:], t.ids[16:]); return id }
func (t wireTrace) TraceFlags() byte       { return t.flags }

func requestContext(req request) (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if req.Opcode != nil {
		ctx = gusset.ContextWithOpcode(ctx, *req.Opcode)
	}
	if req.Trace != nil {
		ctx = context.WithValue(ctx, gusset.SpanContextKey, wireTrace{ids: *req.Trace, flags: req.TraceFlags})
	}
	if req.TimeoutNS > 0 {
		return context.WithTimeout(ctx, time.Duration(min(req.TimeoutNS, uint64(1<<63-1))))
	}
	return context.WithCancel(ctx)
}
