//go:build windows

package gusset

import (
	"errors"
	"io"
	"syscall"
	"time"
	"unsafe"
)

const (
	errBrokenPipe  syscall.Errno = 109 // ERROR_BROKEN_PIPE
	errPipeNotConn syscall.Errno = 233 // ERROR_PIPE_NOT_CONNECTED
	errNoData      syscall.Errno = 232 // ERROR_NO_DATA
)

func (tr *ticketReader) initPlatform() {}

// peekPipeAvail queries the number of bytes buffered in the Windows named pipe
// without blocking or consuming any data.
func (tr *ticketReader) peekPipeAvail() (uint32, error) {
	var avail uint32
	r1, _, err := procPeekNamedPipe.Call(
		tr.f.Fd(),
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&avail)),
		0,
	)
	if r1 == 0 {
		if errors.Is(err, errBrokenPipe) || errors.Is(err, errPipeNotConn) {
			return 0, io.EOF
		}
		return 0, err
	}
	return avail, nil
}

// fill reads completion records or wake tokens from the overlapped Windows
// named pipe. Blocking reads park on Go's IOCP netpoller without pinning an OS
// thread.
func (tr *ticketReader) fill(p []byte) (int, error) {
	switch tr.readMode {
	case readNow:
		avail, err := tr.peekPipeAvail()
		if err != nil {
			return 0, err
		}
		if avail == 0 {
			return 0, nil
		}
	case readSpin:
		for !tr.lastTicket.IsZero() && time.Since(tr.lastTicket) < tr.spinBudget() {
			avail, err := tr.peekPipeAvail()
			if err != nil {
				return 0, err
			}
			if avail > 0 {
				break
			}
			tr.pollPause()
		}
	}

	n, err := tr.f.Read(p)
	if err != nil {
		if errors.Is(err, errBrokenPipe) || errors.Is(err, errPipeNotConn) {
			return n, io.EOF
		}
	}
	return n, err
}
