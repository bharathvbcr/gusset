//go:build !windows

package gusset

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

// setNonblock is syscall.SetNonblock, replaceable so a test can fail the call
// Open makes on the duplicated completion-pipe write end.
var setNonblock = syscall.SetNonblock

// openWakeTransport creates the Unix POSIX pipe wake pair and duplicates the
// write descriptor for Rust ownership. On failure of ffi.HandleOpen, the
// caller invokes cleanupWrite to close the duplicated fd.
func openWakeTransport() (wakeConn, uintptr, func(), error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, 0, nil, err
	}

	// Duplicate write descriptor so Rust owns an independent OS descriptor.
	//
	// Dup does not carry close-on-exec over, and a child process that inherits
	// the write end keeps the pipe open after Rust closes its copy: drainPipe
	// never sees EOF and Close blocks until that child exits. ForkLock stops a
	// concurrent exec from forking between the dup and the flag.
	syscall.ForkLock.RLock()
	writeFD, err := syscall.Dup(int(w.Fd()))
	if err == nil {
		syscall.CloseOnExec(writeFD)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, 0, nil, err
	}
	_ = w.Close()
	if err := setNonblock(writeFD, true); err != nil {
		// Rust would get a blocking write end, and a full pipe would block a
		// worker inside write. Nothing else exists yet to unwind.
		_ = r.Close()
		_ = syscall.Close(writeFD)
		return nil, 0, nil, fmt.Errorf("gusset: set completion pipe non-blocking: %w", err)
	}

	cleanupWrite := func() {
		_ = syscall.Close(writeFD)
	}
	return r, uintptr(writeFD), cleanupWrite, nil
}

// fillPlatform reads from the Unix completion pipe through syscall.RawConn so
// the drain goroutine can poll briefly before parking on the Go netpoller.
func (tr *ticketReader) fillPlatform(p []byte) (int, error) {
	if tr.rc == nil {
		return io.ReadAtLeast(tr.f, p, 1)
	}
	tr.dst, tr.n, tr.rerr = p, 0, nil
	err := tr.rc.Read(tr.readFn)
	tr.dst = nil
	if err != nil {
		return tr.n, err // deadline set by close, or the file was closed
	}
	return tr.n, tr.rerr
}

// readOnce is the RawConn.Read callback: true when done, false to park.
func (tr *ticketReader) readOnce(fd uintptr) bool {
	for {
		m, e := syscall.Read(int(fd), tr.dst)
		switch {
		case m > 0:
			tr.n = m
			return true
		case e == nil && m == 0:
			tr.rerr = io.EOF
			return true
		case e == syscall.EINTR:
			continue
		case e == syscall.EAGAIN:
			switch tr.readMode {
			case readNow:
				return true // tr.n stays 0
			case readPark:
				return false
			}
			if !tr.lastTicket.IsZero() && time.Since(tr.lastTicket) < tr.spinBudget() {
				tr.pollPause()
				continue
			}
			return false // park until readable
		default:
			tr.rerr = e
			return true
		}
	}
}
