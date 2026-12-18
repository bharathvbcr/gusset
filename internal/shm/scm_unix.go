//go:build unix

package shm

import (
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
)

// WrapUnixFD converts an AF_UNIX socket descriptor into a netpoller-backed
// *net.UnixConn and closes the original os.File wrapper (the *net.UnixConn
// owns its dup'd non-blocking descriptor).
func WrapUnixFD(fd int, name string) (*net.UnixConn, error) {
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), name)
	if f == nil {
		return nil, fmt.Errorf("shm: invalid socket fd %d", fd)
	}
	defer func() { _ = f.Close() }()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("shm: FileConn(%s): %w", name, err)
	}
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("shm: %s is %T, want *net.UnixConn", name, c)
	}
	return uc, nil
}

// Socketpair creates a connected pair of AF_UNIX SOCK_STREAM descriptors with
// CLOEXEC set on the host descriptor (pair[0]). The caller passes pair[1] to
// the child process via cmd.ExtraFiles and closes it in the parent after Start.
func Socketpair() (host *net.UnixConn, childFile *os.File, err error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("shm: socketpair: %w", err)
	}
	host, err = WrapUnixFD(fds[0], "gusset-ctrl-host")
	if err != nil {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
		return nil, nil, err
	}
	childFile = os.NewFile(uintptr(fds[1]), "gusset-ctrl-child")
	return host, childFile, nil
}

// SendMsg writes exactly len(buf) bytes to conn, optionally attaching one
// SCM_RIGHTS file descriptor when fdToSend >= 0.
func SendMsg(conn *net.UnixConn, buf []byte, fdToSend int) error {
	var oob []byte
	if fdToSend >= 0 {
		oob = syscall.UnixRights(fdToSend)
	}
	for len(buf) > 0 {
		n, _, err := conn.WriteMsgUnix(buf, oob, nil)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		buf = buf[n:]
		oob = nil // send ancillary data at most once
	}
	return nil
}

// RecvMsg reads exactly len(buf) bytes from conn and returns any single
// SCM_RIGHTS file descriptor received (-1 if none).
func RecvMsg(conn *net.UnixConn, buf []byte) (int, error) {
	receivedFD := -1
	var oobBuf [64]byte
	off := 0
	for off < len(buf) {
		n, oobn, _, _, err := conn.ReadMsgUnix(buf[off:], oobBuf[:])
		if oobn > 0 {
			msgs, perr := syscall.ParseSocketControlMessage(oobBuf[:oobn])
			if perr != nil {
				if receivedFD >= 0 {
					_ = syscall.Close(receivedFD)
				}
				return -1, fmt.Errorf("shm: parse control message: %w", perr)
			}
			for _, m := range msgs {
				fds, ferr := syscall.ParseUnixRights(&m)
				if ferr != nil {
					if receivedFD >= 0 {
						_ = syscall.Close(receivedFD)
					}
					return -1, fmt.Errorf("shm: parse unix rights: %w", ferr)
				}
				for _, fd := range fds {
					if receivedFD < 0 {
						syscall.CloseOnExec(fd)
						receivedFD = fd
					} else {
						_ = syscall.Close(fd)
					}
				}
			}
		}
		if n > 0 {
			off += n
		}
		if err != nil {
			if off == len(buf) && err == io.EOF {
				return receivedFD, nil
			}
			if receivedFD >= 0 {
				_ = syscall.Close(receivedFD)
			}
			if off > 0 && err == io.EOF {
				return -1, io.ErrUnexpectedEOF
			}
			return -1, err
		}
		if n == 0 {
			if receivedFD >= 0 {
				_ = syscall.Close(receivedFD)
			}
			if off == 0 {
				return -1, io.EOF
			}
			return -1, io.ErrUnexpectedEOF
		}
	}
	return receivedFD, nil
}
