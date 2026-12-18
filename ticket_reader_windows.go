//go:build windows

package gusset

import (
	"errors"
	"io"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func newTicketReader(f *os.File) *ticketReader {
	return &ticketReader{f: f}
}

func peekNamedPipe(h syscall.Handle) (uint32, error) {
	var avail uint32
	ok, _, callErr := procPeekNamedPipe.Call(
		uintptr(h),
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&avail)),
		0,
	)
	if ok == 0 {
		if callErr == errBrokenPipe {
			return 0, io.EOF
		}
		return 0, callErr
	}
	return avail, nil
}

// fill reads what is available from the Windows overlapped named pipe.
//
// In readNow mode it checks PeekNamedPipe without blocking; in readSpin mode
// it polls PeekNamedPipe up to spinBudget before falling through to tr.f.Read,
// which parks on Go's IOCP netpoller without pinning an OS thread.
func (tr *ticketReader) fill(p []byte) (int, error) {
	switch tr.readMode {
	case readNow:
		avail, err := peekNamedPipe(syscall.Handle(tr.f.Fd()))
		if err != nil {
			return 0, err
		}
		if avail == 0 {
			return 0, nil
		}
		toRead := len(p)
		if int(avail) < toRead {
			toRead = int(avail)
		}
		return tr.readIOCP(p[:toRead])
	case readSpin:
		if !tr.lastTicket.IsZero() {
			budget := tr.spinBudget()
			for time.Since(tr.lastTicket) < budget {
				avail, err := peekNamedPipe(syscall.Handle(tr.f.Fd()))
				if err != nil {
					return 0, err
				}
				if avail > 0 {
					toRead := len(p)
					if int(avail) < toRead {
						toRead = int(avail)
					}
					return tr.readIOCP(p[:toRead])
				}
				tr.pollPause()
			}
		}
		return tr.readIOCP(p)
	default: // readPark
		return tr.readIOCP(p)
	}
}

func (tr *ticketReader) readIOCP(p []byte) (int, error) {
	n, err := tr.f.Read(p)
	if err != nil && errors.Is(err, errBrokenPipe) {
		return n, io.EOF
	}
	return n, err
}
