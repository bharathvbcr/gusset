package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

var (
	contextDeadlineExceeded = context.DeadlineExceeded
	contextCanceled         = context.Canceled
)

// Caller is the byte-oriented Handle contract both modes keep: *gusset.Handle
// in process, *Proc out of process.
type Caller interface {
	Call(ctx context.Context, in []byte) ([]byte, error)
	Submit(ctx context.Context, in any) (uint64, error)
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	Discard(ticket uint64) error
	Close() error
}

// bufferCaller is implemented by *gusset.Handle (and wrappers embedding it,
// such as faulty in tests) so Serve can keep large (> 4096 B) inputs and
// outputs in Rust-owned Buffers without copying them onto the worker Go heap.
type bufferCaller interface {
	NewBuffer(n int) (*gusset.Buffer, error)
	WaitBuffer(ctx context.Context, ticket uint64) (*gusset.Buffer, error)
}

var (
	_ Caller = (*gusset.Handle)(nil)
	_ Caller = (*Proc)(nil)
	_ Caller = (*Supervisor)(nil)
)

// Serve is the worker half. It announces poolSize, validates the companion
// AF_UNIX control socket (when EnvControlFD is set), then runs each submit
// frame read from r on h and writes its result to w, in completion order. It
// returns when r ends — the host closed the pipe or exited — after cancelling
// and answering everything still in flight, or on the first malformed frame.
// The caller still owns h and closes it.
//
// poolSize must be h's pool size: the host bounds its in-flight submissions
// by it, so the worker's own semaphore never queues (R11).
func Serve(r io.Reader, w io.Writer, h Caller, poolSize int) error {
	if poolSize < 1 || poolSize > gusset.MaxPoolSize {
		return fmt.Errorf("isolate: pool size %d outside [1, %d]", poolSize, gusset.MaxPoolSize)
	}

	var (
		ctrl        *net.UnixConn
		ctrlWriteMu sync.Mutex
		inbox       *fdMailbox
		ctrlDone    chan struct{}
	)
	if os.Getenv(EnvControlFD) != "" {
		var err error
		ctrl, err = ControlConn()
		if err != nil {
			return err
		}
		inbox = newFDMailbox(max(poolSize*4, defaultMaxInFlightFDs))
		ctrlDone = make(chan struct{})
		// Send control hello carrying protocolVersion and initial AllocStats.
		st := gusset.Stats()
		if err := sendControlMsg(ctrl, ctrlMsg{
			Type: ctrlHello,
			Arg1: protocolVersion,
			Arg2: st.LiveBytes,
		}, -1); err != nil {
			_ = ctrl.Close()
			inbox.Close()
			return fmt.Errorf("isolate: control hello: %w", err)
		}
		// Control read loop answers heartbeat pings with AllocStats snapshots
		// under ctrlWriteMu, never contending for the data-pipe wmu lock, and
		// deposits incoming SCM_RIGHTS input fds into inbox.
		go func() {
			defer func() {
				inbox.Close()
				close(ctrlDone)
			}()
			for {
				msg, fd, err := recvControlMsg(ctrl)
				if err != nil {
					return
				}
				switch msg.Type {
				case ctrlPing:
					if fd >= 0 {
						_ = syscall.Close(fd)
					}
					st := gusset.Stats()
					ctrlWriteMu.Lock()
					perr := sendControlMsg(ctrl, ctrlMsg{
						Type: ctrlPong,
						ID:   msg.ID,
						Arg1: st.LiveBytes,
						Arg2: st.PeakBytes,
						Arg3: st.AllocCount,
					}, -1)
					ctrlWriteMu.Unlock()
					if perr != nil {
						return
					}
				case ctrlInputFD:
					if fd < 0 {
						return
					}
					if err := inbox.Put(msg.ID, fd, uint32(msg.Arg1)); err != nil {
						return
					}
				default:
					if fd >= 0 {
						_ = syscall.Close(fd)
					}
					return
				}
			}
		}()
	}

	var wmu sync.Mutex
	send := func(resp *response) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeFrame(w, resp, maxResponseFrame)
	}
	if err := send(&response{Op: opHello, Version: protocolVersion, PoolSize: poolSize}); err != nil {
		if ctrl != nil {
			_ = ctrl.Close()
			<-ctrlDone
		}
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
		if ctrl != nil {
			_ = ctrl.Close()
			<-ctrlDone
		}
	}

	sendFDResult := func(id uint64, outBytes []byte) error {
		outFD, err := createPayloadFD(outBytes)
		if err != nil {
			return err
		}
		ctrlWriteMu.Lock()
		cerr := sendControlMsg(ctrl, ctrlMsg{
			Type: ctrlOutputFD,
			ID:   id,
			Arg1: uint64(len(outBytes)),
		}, outFD)
		ctrlWriteMu.Unlock()
		_ = syscall.Close(outFD)
		if cerr != nil {
			return cerr
		}
		return send(&response{ID: id, HasFD: true, FDLen: uint32(len(outBytes))})
	}

	bh, hasBufCaller := h.(bufferCaller)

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
			inFD := -1
			if req.HasFD {
				if inbox == nil {
					stop()
					return errors.New("isolate: received fd-backed request without control socket")
				}
				item, err := inbox.Take(req.ID)
				if err != nil {
					stop()
					return err
				}
				if item.length != req.FDLen {
					_ = syscall.Close(item.fd)
					stop()
					return fmt.Errorf("isolate: request fd length mismatch (%d != %d)", item.length, req.FDLen)
				}
				inFD = item.fd
			}
			ctx, cancel := requestContext(req)
			mu.Lock()
			if _, dup := cancels[req.ID]; dup {
				mu.Unlock()
				if inFD >= 0 {
					_ = syscall.Close(inFD)
				}
				cancel()
				stop()
				return fmt.Errorf("isolate: duplicate in-flight id %d", req.ID)
			}
			cancels[req.ID] = cancel
			mu.Unlock()
			wg.Add(1)
			go func(req request, inFD int) {
				defer wg.Done()
				var serr error
				if hasBufCaller {
					outBuf, err := runBuffer(ctx, h, bh, req.In, inFD, int(req.FDLen))
					mu.Lock()
					delete(cancels, req.ID)
					mu.Unlock()
					cancel()
					if err != nil {
						serr = send(&response{ID: req.ID, Err: encodeError(err)})
					} else if outBuf == nil {
						serr = send(&response{ID: req.ID})
					} else {
						outBytes := outBuf.Bytes()
						if len(outBytes) > maxInlineInput && ctrl != nil {
							serr = sendFDResult(req.ID, outBytes)
							_ = outBuf.Free()
						} else {
							serr = send(&response{ID: req.ID, Out: outBytes})
							_ = outBuf.Free()
						}
					}
				} else {
					in := req.In
					var readErr error
					if inFD >= 0 {
						in, readErr = readAllFD(inFD, int(req.FDLen))
						_ = syscall.Close(inFD)
					}
					var out []byte
					var err error
					if readErr != nil {
						err = readErr
					} else {
						out, err = run(ctx, h, in)
					}
					mu.Lock()
					delete(cancels, req.ID)
					mu.Unlock()
					cancel()
					if err != nil {
						serr = send(&response{ID: req.ID, Err: encodeError(err)})
					} else if len(out) > maxInlineInput && ctrl != nil {
						serr = sendFDResult(req.ID, out)
					} else {
						serr = send(&response{ID: req.ID, Out: out})
					}
				}
				if serr != nil {
					mu.Lock()
					sendErr = errors.Join(sendErr, serr)
					mu.Unlock()
				}
			}(req, inFD)
		case opCancel:
			mu.Lock()
			if cancel, ok := cancels[req.ID]; ok {
				cancel()
			}
			mu.Unlock()
		default:
			stop()
			return fmt.Errorf("isolate: unknown op %q", req.Op)
		}
	}
}

// runBuffer executes a job on a bufferCaller (*gusset.Handle), keeping large
// (> 4096 B) inputs and outputs in Rust-owned Buffers so the worker Go heap
// does not copy them. Always closes inFD when inFD >= 0.
func runBuffer(ctx context.Context, h Caller, bh bufferCaller, inlineIn []byte, inFD int, fdLen int) (*gusset.Buffer, error) {
	var inBuf *gusset.Buffer
	var ticket uint64
	var err error
	if inFD >= 0 {
		inBuf, err = bh.NewBuffer(fdLen)
		if err != nil {
			_ = syscall.Close(inFD)
			return nil, err
		}
		if rerr := readIntoSliceFD(inFD, inBuf.Bytes()); rerr != nil {
			_ = syscall.Close(inFD)
			_ = inBuf.Free()
			return nil, rerr
		}
		_ = syscall.Close(inFD)
		ticket, err = h.Submit(ctx, inBuf)
		if err != nil {
			_ = inBuf.Free()
			return nil, err
		}
	} else {
		ticket, err = h.Submit(ctx, inlineIn)
		if err != nil {
			return nil, err
		}
	}
	outBuf, err := bh.WaitBuffer(ctx, ticket)
	if inBuf != nil {
		_ = inBuf.Free()
	}
	return outBuf, err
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

// wireTrace is a TraceCarrier rebuilt from a request's trace field.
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
