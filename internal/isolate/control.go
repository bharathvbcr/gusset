//go:build unix

package isolate

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
)

// EnvControlFD names the environment variable Start sets for the worker: the
// descriptor number of the AF_UNIX socketpair used for SCM_RIGHTS fd passing
// and out-of-band heartbeats/AllocStats.
const EnvControlFD = "GUSSET_ISOLATE_CONTROL_FD"

// Fixed-size control message wire format (33 bytes).
// Keeping every control message a fixed 33 bytes ensures ReadMsgUnix with a
// 33-byte buffer never merges a subsequent message's SCM_RIGHTS ancillary data
// into the current message on SOCK_STREAM.
const ctrlMsgSize = 33

const (
	ctrlHello    uint8 = 1
	ctrlPing     uint8 = 2
	ctrlPong     uint8 = 3
	ctrlInputFD  uint8 = 4
	ctrlOutputFD uint8 = 5
)

// defaultMaxInFlightFDs caps open in-flight descriptors per Proc (Guardrail 2)
// so a misbehaving caller or worker cannot exhaust RLIMIT_NOFILE.
const defaultMaxInFlightFDs = 128

type ctrlMsg struct {
	Type uint8
	ID   uint64
	Arg1 uint64
	Arg2 uint64
	Arg3 uint64
}

func (m ctrlMsg) encode(dst *[ctrlMsgSize]byte) {
	dst[0] = m.Type
	binary.LittleEndian.PutUint64(dst[1:9], m.ID)
	binary.LittleEndian.PutUint64(dst[9:17], m.Arg1)
	binary.LittleEndian.PutUint64(dst[17:25], m.Arg2)
	binary.LittleEndian.PutUint64(dst[25:33], m.Arg3)
}

func decodeCtrlMsg(src *[ctrlMsgSize]byte) ctrlMsg {
	return ctrlMsg{
		Type: src[0],
		ID:   binary.LittleEndian.Uint64(src[1:9]),
		Arg1: binary.LittleEndian.Uint64(src[9:17]),
		Arg2: binary.LittleEndian.Uint64(src[17:25]),
		Arg3: binary.LittleEndian.Uint64(src[25:33]),
	}
}

// newControlSocketpair creates an AF_UNIX SOCK_STREAM socketpair. The host end
// is wrapped as a netpoller-integrated *net.UnixConn (with CLOEXEC), and the
// worker end is returned as an *os.File suitable for cmd.ExtraFiles.
func newControlSocketpair() (host *net.UnixConn, worker *os.File, err error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("isolate: control socketpair: %w", err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])

	hostFile := os.NewFile(uintptr(fds[0]), "gusset-control-host")
	conn, err := net.FileConn(hostFile)
	_ = hostFile.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		return nil, nil, fmt.Errorf("isolate: wrap host control socket: %w", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		_ = syscall.Close(fds[1])
		return nil, nil, fmt.Errorf("isolate: control socket is %T, want *net.UnixConn", conn)
	}
	return uc, os.NewFile(uintptr(fds[1]), "gusset-control-worker"), nil
}

// ControlConn opens the worker half's AF_UNIX control socket named by
// EnvControlFD, setting O_CLOEXEC on the inherited descriptor.
func ControlConn() (*net.UnixConn, error) {
	v := os.Getenv(EnvControlFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("isolate: %s=%q is not a control descriptor", EnvControlFD, v)
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "gusset-control-worker")
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("isolate: open control socket: %w", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("isolate: control socket is %T, want *net.UnixConn", conn)
	}
	return uc, nil
}

// sendControlMsg writes one 33-byte control message on conn, optionally
// attaching fd via SCM_RIGHTS when fd >= 0.
func sendControlMsg(conn *net.UnixConn, msg ctrlMsg, fd int) error {
	var raw [ctrlMsgSize]byte
	msg.encode(&raw)
	var oob []byte
	if fd >= 0 {
		oob = syscall.UnixRights(fd)
	}
	off := 0
	for off < ctrlMsgSize {
		var curOOB []byte
		if off == 0 {
			curOOB = oob
		}
		n, oobn, err := conn.WriteMsgUnix(raw[off:], curOOB, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if len(curOOB) > 0 && oobn != len(curOOB) {
			return fmt.Errorf("isolate: short SCM_RIGHTS send (%d/%d)", oobn, len(curOOB))
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

// recvControlMsg reads one 33-byte control message and at most one SCM_RIGHTS
// descriptor from conn. Every received descriptor has O_CLOEXEC set before
// returning. Returns fd == -1 when no descriptor was attached.
func recvControlMsg(conn *net.UnixConn) (ctrlMsg, int, error) {
	var raw [ctrlMsgSize]byte
	var oobBuf [64]byte // room for SCM_RIGHTS control header + up to 4 fds
	oob := oobBuf[:]
	gotFD := -1
	off := 0
	for off < ctrlMsgSize {
		n, oobn, flags, _, err := conn.ReadMsgUnix(raw[off:], oob)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if oobn > 0 {
			scms, perr := syscall.ParseSocketControlMessage(oob[:oobn])
			if perr == nil {
				for _, scm := range scms {
					fds, ferr := syscall.ParseUnixRights(&scm)
					if ferr != nil {
						continue
					}
					for _, fd := range fds {
						syscall.CloseOnExec(fd)
						if gotFD < 0 {
							gotFD = fd
						} else {
							// Defensive: never leak unexpected extra fds.
							_ = syscall.Close(fd)
						}
					}
				}
			}
		}
		if err != nil {
			if gotFD >= 0 {
				_ = syscall.Close(gotFD)
			}
			if off > 0 && errors.Is(err, io.EOF) {
				return ctrlMsg{}, -1, io.ErrUnexpectedEOF
			}
			return ctrlMsg{}, -1, err
		}
		if flags&syscall.MSG_CTRUNC != 0 {
			if gotFD >= 0 {
				_ = syscall.Close(gotFD)
			}
			return ctrlMsg{}, -1, errors.New("isolate: control message truncated (MSG_CTRUNC)")
		}
		if n == 0 {
			if gotFD >= 0 {
				_ = syscall.Close(gotFD)
			}
			if off == 0 {
				return ctrlMsg{}, -1, io.EOF
			}
			return ctrlMsg{}, -1, io.ErrUnexpectedEOF
		}
		off += n
	}
	return decodeCtrlMsg(&raw), gotFD, nil
}

// receivedFD pairs an SCM_RIGHTS descriptor with its declared byte length.
type receivedFD struct {
	fd     int
	length uint32
}

// fdMailbox synchronizes SCM_RIGHTS descriptors received on the control socket
// with the corresponding pipe frame carrying the same ticket ID.
// Enforces a hard cap on unclaimed descriptors and closes all unclaimed fds on
// Close.
type fdMailbox struct {
	mu      sync.Mutex
	maxFDs  int
	closed  bool
	ready   map[uint64]receivedFD
	waiters map[uint64]chan receivedFD
}

func newFDMailbox(maxFDs int) *fdMailbox {
	if maxFDs <= 0 {
		maxFDs = defaultMaxInFlightFDs
	}
	return &fdMailbox{
		maxFDs:  maxFDs,
		ready:   make(map[uint64]receivedFD),
		waiters: make(map[uint64]chan receivedFD),
	}
}

// Put stores fd for token, waking any waiting Take. If the mailbox is closed
// or at capacity, fd is closed immediately and an error is returned.
func (m *fdMailbox) Put(token uint64, fd int, length uint32) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = syscall.Close(fd)
		return errors.New("isolate: fd mailbox closed")
	}
	if ch, ok := m.waiters[token]; ok {
		delete(m.waiters, token)
		m.mu.Unlock()
		ch <- receivedFD{fd: fd, length: length}
		return nil
	}
	if len(m.ready) >= m.maxFDs {
		m.mu.Unlock()
		_ = syscall.Close(fd)
		return fmt.Errorf("isolate: in-flight fd cap (%d) exceeded", m.maxFDs)
	}
	if old, dup := m.ready[token]; dup {
		_ = syscall.Close(old.fd)
	}
	m.ready[token] = receivedFD{fd: fd, length: length}
	m.mu.Unlock()
	return nil
}

// Take claims the descriptor for token, waiting until it arrives or the mailbox
// closes.
func (m *fdMailbox) Take(token uint64) (receivedFD, error) {
	m.mu.Lock()
	if item, ok := m.ready[token]; ok {
		delete(m.ready, token)
		m.mu.Unlock()
		return item, nil
	}
	if m.closed {
		m.mu.Unlock()
		return receivedFD{fd: -1}, errors.New("isolate: control channel closed before fd arrived")
	}
	ch := make(chan receivedFD, 1)
	m.waiters[token] = ch
	m.mu.Unlock()

	item, ok := <-ch
	if !ok || item.fd < 0 {
		return receivedFD{fd: -1}, errors.New("isolate: control channel closed before fd arrived")
	}
	return item, nil
}

// Close closes the mailbox, wakes all waiters, and closes every unclaimed fd.
func (m *fdMailbox) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for token, item := range m.ready {
		if item.fd >= 0 {
			_ = syscall.Close(item.fd)
		}
		delete(m.ready, token)
	}
	for token, ch := range m.waiters {
		close(ch)
		delete(m.waiters, token)
	}
	m.mu.Unlock()
}
