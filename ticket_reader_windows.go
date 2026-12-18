//go:build windows

package gusset

import (
	"errors"
	"io"
	"syscall"
	"time"
	"unsafe"
)

const errBrokenPipe = syscall.Errno(109) // ERROR_BROKEN_PIPE

func (tr *ticketReader) initPlatform() {
	if rc, err := tr.f.SyscallConn(); err == nil {
		tr.rc = rc
	}
}

// peekAvailable queries bytes currently readable from the Windows named pipe
// without blocking, using RawConn.Control when available so the runtime keeps
// the handle pinned during the Win32 call.
func (tr *ticketReader) peekAvailable() (uint32, error) {
	var avail uint32
	var peekErr error
	doPeek := func(fd uintptr) {
		r1, _, err := procPeekNamedPipe.Call(
			fd,
			0,
			0,
			0,
			uintptr(unsafe.Pointer(&avail)),
			0,
		)
		if r1 == 0 {
			peekErr = err
		}
	}
	if tr.rc != nil {
		if err := tr.rc.Control(doPeek); err != nil {
			return 0, err
		}
	} else {
		doPeek(tr.f.Fd())
	}
	if peekErr != nil {
		if errors.Is(peekErr, errBrokenPipe) {
			return 0, io.EOF
		}
		return 0, peekErr
	}
	return avail, nil
}

// fill reads completion bytes from the Windows overlapped named pipe.
//
// In readNow mode it peeks first and returns (0, nil) when no bytes are ready.
// In readSpin mode it briefly polls with PeekNamedPipe before falling through
// to tr.f.Read(p), which parks on Go's IOCP netpoller without pinning an OS
// thread (invariant I4).
func (tr *ticketReader) fill(p []byte) (int, error) {
	switch tr.readMode {
	case readNow:
		avail, err := tr.peekAvailable()
		if err != nil {
			return 0, err
		}
		if avail == 0 {
			return 0, nil
		}
	case readSpin:
		if !tr.lastTicket.IsZero() {
			budget := tr.spinBudget()
			for {
				avail, err := tr.peekAvailable()
				if err != nil {
					return 0, err
				}
				if avail > 0 {
					break
				}
				if time.Since(tr.lastTicket) >= budget {
					break
				}
				tr.pollPause()
			}
		}
	}

	n, err := tr.f.Read(p)
	if err != nil && errors.Is(err, errBrokenPipe) {
		return n, io.EOF
	}
	return n, err
}
