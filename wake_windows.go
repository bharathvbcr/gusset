//go:build windows

package gusset

import (
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

var (
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipe = kernel32DLL.NewProc("CreateNamedPipeW")
	procPeekNamedPipe   = kernel32DLL.NewProc("PeekNamedPipe")

	wakePipeSeq atomic.Uint64
)

const (
	pipeAccessInbound          = 0x00000001
	fileFlagFirstPipeInstance  = 0x00080000
	fileFlagOverlapped         = 0x40000000
	pipeTypeByte               = 0x00000000
	pipeReadmodeByte           = 0x00000000
	pipeWait                   = 0x00000000
	minWindowsWakePipeBufBytes = 64 * 1024
)

// openWakePipe creates a unique overlapped Windows named pipe for completion
// notifications. The read end is opened with FILE_FLAG_OVERLAPPED and wrapped
// in os.NewFile so Go registers it with the IOCP netpoller (parked readers
// never pin OS threads, invariant I4). The write end is opened via CreateFileW
// and returned as a raw HANDLE (uintptr) for Rust to own.
func openWakePipe(poolSize uint32) (*os.File, uintptr, error) {
	name := fmt.Sprintf(`\\.\pipe\gusset-%d-%d`, os.Getpid(), wakePipeSeq.Add(1))
	nameUTF16, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, fmt.Errorf("gusset: encode wake pipe name: %w", err)
	}

	bufBytes := uint32(poolSize) * uint32(ffi.InlineRecordMax)
	if bufBytes < minWindowsWakePipeBufBytes {
		bufBytes = minWindowsWakePipeBufBytes
	}

	readHandle, _, callErr := procCreateNamedPipe.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		uintptr(pipeAccessInbound|fileFlagOverlapped|fileFlagFirstPipeInstance),
		uintptr(pipeTypeByte|pipeReadmodeByte|pipeWait),
		1,
		0,
		uintptr(bufBytes),
		0,
		0,
	)
	if syscall.Handle(readHandle) == syscall.InvalidHandle {
		return nil, 0, fmt.Errorf("gusset: CreateNamedPipeW: %w", callErr)
	}

	writeHandle, err := syscall.CreateFile(
		nameUTF16,
		syscall.GENERIC_WRITE,
		0,
		nil,
		syscall.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		_ = syscall.CloseHandle(syscall.Handle(readHandle))
		return nil, 0, fmt.Errorf("gusset: CreateFileW wake pipe write end: %w", err)
	}

	// os.NewFile registers an overlapped HANDLE with Go's IOCP netpoller.
	r := os.NewFile(readHandle, name)
	if r == nil {
		_ = syscall.CloseHandle(writeHandle)
		_ = syscall.CloseHandle(syscall.Handle(readHandle))
		return nil, 0, fmt.Errorf("gusset: wrap wake pipe read handle")
	}

	return r, uintptr(writeHandle), nil
}

// closeWakeHandle closes a Win32 HANDLE that was not handed off to Rust.
func closeWakeHandle(h uintptr) {
	if h != 0 && syscall.Handle(h) != syscall.InvalidHandle {
		_ = syscall.CloseHandle(syscall.Handle(h))
	}
}

// canAttachRing reports that the Windows overlapped named pipe supports
// non-blocking PeekNamedPipe + IOCP Read for the shared-memory ring reader.
func canAttachRing(_ *os.File) bool {
	return true
}
