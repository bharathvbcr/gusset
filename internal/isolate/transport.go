package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// ErrControlUnsupported is returned by Transport.Ping when the transport has
// no dedicated control channel.
var ErrControlUnsupported = errors.New("isolate: transport has no control channel")

// Transport abstracts frame I/O and control-channel heartbeats between a host
// Proc and a worker process. Separating Transport from Proc lets Proc and
// Supervisor own ticket tracking, permit accounting, restart budgets, and
// memory limits while pipeTransport handles POSIX pipe framing today and a
// future iceoryx2-go shared-memory carrier can drop in beside it.
type Transport interface {
	// Send writes one request frame, honouring ctx cancellation and deadlines.
	Send(ctx context.Context, req *request) error

	// Recv reads the next response frame into resp. It returns io.EOF on a
	// clean end of stream.
	Recv(resp *response) error

	// UnblockRecv interrupts a blocked Recv after the worker has exited (e.g.
	// when a grandchild still holds the protocol pipe write end). Recv then
	// drains already-queued bytes using queuedFrameProbe before returning.
	UnblockRecv() error

	// Ping exchanges one control heartbeat frame on the dedicated control
	// channel, returning the worker's AllocStats and stuck-cancel age. A ctx
	// that ends mid-exchange leaves the channel out of step, so it ends the
	// channel too: give ctx the liveness bound, never a caller's patience.
	Ping(ctx context.Context, seq uint64) (ctrlPong, error)

	// HasControl reports whether this transport has a dedicated control channel.
	HasControl() bool

	// CloseSend closes the host-to-worker request stream idempotently.
	CloseSend() error

	// CloseControl closes the control channel descriptors idempotently so the
	// worker's control loop observes EOF promptly on shutdown.
	CloseControl() error

	// Close closes all underlying transport descriptors idempotently.
	Close() error
}

// pipeTransport implements Transport over POSIX pipes: stdin for requests, the
// protocol pipe for responses, and an optional dedicated control pipe pair for
// heartbeats and AllocStats.
type pipeTransport struct {
	stdin  *os.File
	rd     *os.File
	ctrlWr *os.File
	ctrlRd *os.File

	// writeMu serializes frames on stdin. A channel, not a mutex, so a send
	// whose context ends can return without waiting out a writer already
	// blocked in the pipe (I3). wbuf is guarded by writeMu.
	writeMu chan struct{}
	wbuf    [4 + 47 + smallWriteBuf]byte

	// recv state (owned exclusively by the single Proc.read goroutine).
	src    *streamSrc
	br     *bufio.Reader
	probed bool
	rhdr   [14]byte

	// ctrlMu serializes Ping exchanges on the control pipe pair.
	ctrlMu   sync.Mutex
	ctrlSrc  *streamSrc
	ctrlBr   *bufio.Reader
	ctrlDead bool

	stdinOnce sync.Once
	ctrlOnce  sync.Once
	closeOnce sync.Once
}

func newPipeTransport(stdin, rd *os.File, initial *bufio.Reader, ctrlWr, ctrlRd *os.File) *pipeTransport {
	src := &streamSrc{r: rd}
	var br *bufio.Reader
	if initial != nil {
		br = detachBufio(initial, src)
	} else if rd != nil {
		br = bufio.NewReader(src)
	}
	pt := &pipeTransport{
		stdin:   stdin,
		rd:      rd,
		ctrlWr:  ctrlWr,
		ctrlRd:  ctrlRd,
		writeMu: make(chan struct{}, 1),
		src:     src,
		br:      br,
	}
	if ctrlRd != nil {
		pt.ctrlSrc = &streamSrc{r: ctrlRd}
		pt.ctrlBr = bufio.NewReader(pt.ctrlSrc)
	}
	return pt
}

func (t *pipeTransport) HasControl() bool {
	return t != nil && t.ctrlWr != nil && t.ctrlRd != nil
}

func (t *pipeTransport) Send(ctx context.Context, req *request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case t.writeMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.writeMu }()
	return t.writeLocked(ctx, req)
}

func (t *pipeTransport) writeLocked(ctx context.Context, req *request) error {
	if err := ctx.Err(); err != nil {
		// The lock was acquired after the context ended, and nothing was written.
		return err
	}
	// A deadline only interrupts a write that is already in the poller. Arm
	// one before Write, and let cancellation move it into the past.
	arm := false
	if d, ok := ctx.Deadline(); ok {
		if err := t.stdin.SetWriteDeadline(d); err != nil {
			return err
		}
		arm = true
	} else if ctx.Done() != nil {
		if err := t.stdin.SetWriteDeadline(time.Now().Add(internalWriteDeadline)); err != nil {
			return err
		}
		arm = true
	}
	var err error
	if ctx.Done() != nil {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				_ = t.stdin.SetWriteDeadline(time.Unix(1, 0))
			case <-stop:
			}
		}()
		err = writeRequestBuf(t.stdin, req, maxRequestFrame, t.wbuf[:])
		close(stop)
		wg.Wait()
	} else {
		err = writeRequestBuf(t.stdin, req, maxRequestFrame, t.wbuf[:])
	}
	if arm {
		_ = t.stdin.SetWriteDeadline(time.Time{})
	}
	return err
}

func (t *pipeTransport) Recv(resp *response) error {
	for {
		err := readResponseBuf(t.br, maxResponseFrame, resp, &t.rhdr)
		if err != nil && !t.probed && errors.Is(err, os.ErrDeadlineExceeded) {
			t.probed = true
			var incomplete *frameError
			errors.As(err, &incomplete)
			t.br = detachBufio(t.br, t.src)
			if incomplete != nil && len(incomplete.consumed) > 0 {
				kept := make([]byte, len(incomplete.consumed)+len(t.src.pending))
				copy(kept, incomplete.consumed)
				copy(kept[len(incomplete.consumed):], t.src.pending)
				t.src.pending = kept
			}
			_ = t.rd.SetReadDeadline(time.Now().Add(queuedFrameProbe))
			continue
		}
		if err == nil && t.probed {
			// The probe is a gap limit, not a total: a frame just landed, so
			// the next one gets a whole window.
			_ = t.rd.SetReadDeadline(time.Now().Add(queuedFrameProbe))
		}
		return err
	}
}

func (t *pipeTransport) UnblockRecv() error {
	if t.rd == nil {
		return nil
	}
	if err := t.rd.SetReadDeadline(time.Now()); err != nil {
		// A fd that cannot take a deadline still has to wake the reader.
		_ = t.rd.Close()
		return err
	}
	return nil
}

func (t *pipeTransport) Ping(ctx context.Context, seq uint64) (ctrlPong, error) {
	if !t.HasControl() {
		return ctrlPong{}, ErrControlUnsupported
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if t.ctrlDead {
		return ctrlPong{}, io.EOF
	}
	if err := ctx.Err(); err != nil {
		return ctrlPong{}, err
	}

	if d, ok := ctx.Deadline(); ok {
		_ = t.ctrlWr.SetWriteDeadline(d)
		_ = t.ctrlRd.SetReadDeadline(d)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if ctx.Done() != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				_ = t.ctrlWr.SetWriteDeadline(time.Unix(1, 0))
				_ = t.ctrlRd.SetReadDeadline(time.Unix(1, 0))
			case <-stop:
			}
		}()
	}

	err := writeControlPing(t.ctrlWr, ctrlPing{Seq: seq})
	var pong ctrlPong
	if err == nil {
		pong, err = readControlPong(t.ctrlBr)
	}
	close(stop)
	wg.Wait()
	if ctx.Done() != nil {
		_ = t.ctrlWr.SetWriteDeadline(time.Time{})
		_ = t.ctrlRd.SetReadDeadline(time.Time{})
	}
	if err != nil {
		t.ctrlDead = true
		if ctx.Err() != nil {
			return ctrlPong{}, ctx.Err()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return ctrlPong{}, context.DeadlineExceeded
		}
		return ctrlPong{}, err
	}
	if pong.Seq != seq {
		t.ctrlDead = true
		return ctrlPong{}, fmt.Errorf("isolate: control pong seq %d, want %d", pong.Seq, seq)
	}
	return pong, nil
}

func (t *pipeTransport) CloseSend() error {
	if t == nil || t.stdin == nil {
		return nil
	}
	var err error
	t.stdinOnce.Do(func() { err = t.stdin.Close() })
	return err
}

func (t *pipeTransport) CloseControl() error {
	if t == nil {
		return nil
	}
	t.ctrlOnce.Do(func() {
		if t.ctrlWr != nil {
			_ = t.ctrlWr.Close()
		}
		if t.ctrlRd != nil {
			_ = t.ctrlRd.Close()
		}
	})
	return nil
}

func (t *pipeTransport) Close() error {
	if t == nil {
		return nil
	}
	_ = t.CloseSend()
	_ = t.CloseControl()
	t.closeOnce.Do(func() {
		if t.rd != nil {
			_ = t.rd.Close()
		}
	})
	return nil
}

// streamSrc is the protocol pipe plus bytes peeled out of a bufio.Reader
// before that reader is thrown away. A new bufio.Reader does not inherit the
// sticky deadline.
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

// detachBufio copies br's unread bytes onto src and returns a reader with no
// sticky error. Peek does not consume, so the copy is the only record of them.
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
