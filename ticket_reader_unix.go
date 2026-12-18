//go:build !windows

package gusset

import (
	"io"
	"os"
	"syscall"
	"time"
)

func newTicketReader(f *os.File) *ticketReader {
	tr := &ticketReader{f: f}
	if rc, err := f.SyscallConn(); err == nil {
		tr.rc = rc
	}
	tr.readFn = tr.readOnce
	return tr
}

// fill reads what is available, polling briefly before letting the netpoller
// park the goroutine. Returns io.EOF when every write end is closed.
func (tr *ticketReader) fill(p []byte) (int, error) {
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
