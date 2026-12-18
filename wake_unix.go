//go:build unix

package gusset

import (
	"fmt"
	"os"
	"syscall"
)

// setNonblock is syscall.SetNonblock, replaceable so a test can fail the call
// Open makes on the duplicated completion-pipe write end.
var setNonblock = syscall.SetNonblock

// openWakePipe creates a POSIX pipe for completion notifications, duplicates
// the write end with O_CLOEXEC and O_NONBLOCK so Rust owns an independent
// descriptor, and returns the Go read end and raw write fd as a uintptr.
func openWakePipe(_ uint32) (*os.File, uintptr, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, 0, err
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
		return nil, 0, err
	}
	_ = w.Close()
	if err := setNonblock(writeFD, true); err != nil {
		// Rust would get a blocking write end, and a full pipe would block a
		// worker inside write. Nothing else exists yet to unwind.
		_ = r.Close()
		_ = syscall.Close(writeFD)
		return nil, 0, fmt.Errorf("gusset: set completion pipe non-blocking: %w", err)
	}

	return r, uintptr(writeFD), nil
}

// closeWakeHandle closes a write descriptor that was not handed off to Rust.
func closeWakeHandle(h uintptr) {
	_ = syscall.Close(int(h))
}

// canAttachRing reports whether r supports RawConn non-blocking reads needed
// by the Unix ring reader.
func canAttachRing(r *os.File) bool {
	_, err := r.SyscallConn()
	return err == nil
}
