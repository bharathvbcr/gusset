//go:build !windows

package gusset

import (
	"fmt"
	"os"
	"syscall"
)

// setNonblock is syscall.SetNonblock, replaceable so a test can fail the call
// Open makes on the duplicated completion-pipe write end.
var setNonblock = syscall.SetNonblock

// openWakePipe creates the completion wake pipe for a handle on Unix.
//
// It returns the Go-owned read end, the Rust-bound write descriptor as a
// uintptr wake handle, and a cleanup function that closes the write descriptor
// if HandleOpen fails before taking ownership.
func openWakePipe(_ uint32) (*os.File, uintptr, func(), error) {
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

	closeWrite := func() {
		_ = syscall.Close(writeFD)
	}
	return r, uintptr(writeFD), closeWrite, nil
}

// supportsRing reports whether the read end supports non-blocking reads needed
// by the shared-memory completion ring.
func supportsRing(r *os.File) bool {
	_, err := r.SyscallConn()
	return err == nil
}
