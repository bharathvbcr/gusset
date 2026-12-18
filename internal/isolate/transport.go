//go:build unix

package isolate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

// transport is the internal IPC transport boundary behind Proc.
// Isolating the binary-pipe + AF_UNIX SCM_RIGHTS bridge behind this interface
// allows gusset-ipc to swap in eclipse-iceoryx/iceoryx2-go without changing
// Proc or Supervisor APIs (docs/ipc.md).
type transport interface {
	// WriteRequest writes one request frame. When fd >= 0, fd is passed over
	// the control socket via SCM_RIGHTS before the pipe frame is written.
	WriteRequest(req *request, fd int) error
	SetWriteDeadline(t time.Time) error
	CloseWrite() error

	// ReadResponse reads one response frame, claiming any attached SCM_RIGHTS
	// descriptor when resp.HasFD is true. Returns fd == -1 for inline frames.
	ReadResponse(resp *response) (fd int, err error)
	SetReadDeadline(t time.Time) error
	ResetReader(incomplete []byte)
	CloseRead() error

	// Ping sends an out-of-band heartbeat over the control channel and returns
	// the worker's AllocStats snapshot.
	Ping(ctx context.Context) (gusset.AllocStats, error)

	// ControlDone is closed when the control socket read loop terminates.
	ControlDone() <-chan struct{}

	// CloseControl shuts down the control channel and closes unclaimed fds.
	CloseControl() error
}

// pipeFDTransport implements transport using binary-framed pipes for inline
// payloads (<= 4096 B) and an AF_UNIX SOCK_STREAM socketpair for SCM_RIGHTS
// fd passing (> 4096 B) and out-of-band heartbeats/AllocStats.
type pipeFDTransport struct {
	stdin     *os.File
	rd        *os.File
	src       *streamSrc
	br        *bufio.Reader
	stdinOnce sync.Once

	ctrl        *net.UnixConn
	ctrlWriteMu sync.Mutex
	ctrlOnce    sync.Once
	ctrlDone    chan struct{}

	inbox *fdMailbox

	pingSeq atomic.Uint64
	pingMu  sync.Mutex
	pings   map[uint64]chan gusset.AllocStats

	onStats func(gusset.AllocStats)
}

func newPipeFDTransport(
	stdin *os.File,
	rd *os.File,
	initial *bufio.Reader,
	ctrl *net.UnixConn,
	maxInFlight int,
	onStats func(gusset.AllocStats),
) *pipeFDTransport {
	src := &streamSrc{r: rd}
	br := detachBufio(initial, src)
	t := &pipeFDTransport{
		stdin:    stdin,
		rd:       rd,
		src:      src,
		br:       br,
		ctrl:     ctrl,
		ctrlDone: make(chan struct{}),
		inbox:    newFDMailbox(maxInFlight),
		pings:    make(map[uint64]chan gusset.AllocStats),
		onStats:  onStats,
	}
	if ctrl != nil {
		go t.readControlLoop()
	} else {
		close(t.ctrlDone)
	}
	return t
}

func (t *pipeFDTransport) readControlLoop() {
	defer func() {
		t.inbox.Close()
		t.pingMu.Lock()
		for seq, ch := range t.pings {
			close(ch)
			delete(t.pings, seq)
		}
		t.pingMu.Unlock()
		close(t.ctrlDone)
	}()

	for {
		msg, fd, err := recvControlMsg(t.ctrl)
		if err != nil {
			return
		}
		switch msg.Type {
		case ctrlPong:
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			st := gusset.AllocStats{
				LiveBytes:  msg.Arg1,
				PeakBytes:  msg.Arg2,
				AllocCount: msg.Arg3,
			}
			if t.onStats != nil {
				t.onStats(st)
			}
			t.pingMu.Lock()
			if ch, ok := t.pings[msg.ID]; ok {
				delete(t.pings, msg.ID)
				ch <- st
			}
			t.pingMu.Unlock()
		case ctrlOutputFD:
			if fd < 0 {
				return
			}
			if err := t.inbox.Put(msg.ID, fd, uint32(msg.Arg1)); err != nil {
				return
			}
		default:
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			return
		}
	}
}

func (t *pipeFDTransport) WriteRequest(req *request, fd int) error {
	if fd >= 0 {
		if t.ctrl == nil {
			return errors.New("isolate: control socket unavailable for fd transfer")
		}
		t.ctrlWriteMu.Lock()
		err := sendControlMsg(t.ctrl, ctrlMsg{
			Type: ctrlInputFD,
			ID:   req.ID,
			Arg1: uint64(req.FDLen),
		}, fd)
		t.ctrlWriteMu.Unlock()
		if err != nil {
			return err
		}
	}
	return writeFrame(t.stdin, req, maxRequestFrame)
}

func (t *pipeFDTransport) SetWriteDeadline(tm time.Time) error {
	return t.stdin.SetWriteDeadline(tm)
}

func (t *pipeFDTransport) CloseWrite() error {
	var err error
	if t.stdin != nil {
		t.stdinOnce.Do(func() { err = t.stdin.Close() })
	}
	return err
}

func (t *pipeFDTransport) ReadResponse(resp *response) (int, error) {
	if err := readFrame(t.br, maxResponseFrame, resp); err != nil {
		return -1, err
	}
	if !resp.HasFD {
		return -1, nil
	}
	item, err := t.inbox.Take(resp.ID)
	if err != nil {
		return -1, err
	}
	if item.length != resp.FDLen {
		_ = syscall.Close(item.fd)
		return -1, fmt.Errorf("isolate: response fd length mismatch (%d != %d)", item.length, resp.FDLen)
	}
	return item.fd, nil
}

func (t *pipeFDTransport) SetReadDeadline(tm time.Time) error {
	return t.rd.SetReadDeadline(tm)
}

func (t *pipeFDTransport) ResetReader(incomplete []byte) {
	t.br = detachBufio(t.br, t.src)
	if len(incomplete) > 0 {
		kept := make([]byte, len(incomplete)+len(t.src.pending))
		copy(kept, incomplete)
		copy(kept[len(incomplete):], t.src.pending)
		t.src.pending = kept
	}
}

func (t *pipeFDTransport) CloseRead() error {
	return t.rd.Close()
}

func (t *pipeFDTransport) Ping(ctx context.Context) (gusset.AllocStats, error) {
	if t.ctrl == nil {
		return gusset.AllocStats{}, errors.New("isolate: control socket unavailable")
	}
	seq := t.pingSeq.Add(1)
	ch := make(chan gusset.AllocStats, 1)

	t.pingMu.Lock()
	select {
	case <-t.ctrlDone:
		t.pingMu.Unlock()
		return gusset.AllocStats{}, errors.New("isolate: control channel closed")
	default:
	}
	t.pings[seq] = ch
	t.pingMu.Unlock()

	t.ctrlWriteMu.Lock()
	if d, ok := ctx.Deadline(); ok {
		_ = t.ctrl.SetWriteDeadline(d)
	}
	err := sendControlMsg(t.ctrl, ctrlMsg{Type: ctrlPing, ID: seq}, -1)
	if _, ok := ctx.Deadline(); ok {
		_ = t.ctrl.SetWriteDeadline(time.Time{})
	}
	t.ctrlWriteMu.Unlock()
	if err != nil {
		t.pingMu.Lock()
		delete(t.pings, seq)
		t.pingMu.Unlock()
		return gusset.AllocStats{}, err
	}

	select {
	case st, ok := <-ch:
		if !ok {
			return gusset.AllocStats{}, errors.New("isolate: control channel closed")
		}
		return st, nil
	case <-ctx.Done():
		t.pingMu.Lock()
		delete(t.pings, seq)
		t.pingMu.Unlock()
		return gusset.AllocStats{}, ctx.Err()
	case <-t.ctrlDone:
		t.pingMu.Lock()
		delete(t.pings, seq)
		t.pingMu.Unlock()
		return gusset.AllocStats{}, errors.New("isolate: control channel closed")
	}
}

func (t *pipeFDTransport) ControlDone() <-chan struct{} {
	return t.ctrlDone
}

func (t *pipeFDTransport) CloseControl() error {
	var err error
	t.ctrlOnce.Do(func() {
		t.inbox.Close()
		if t.ctrl != nil {
			err = t.ctrl.Close()
		}
	})
	return err
}
