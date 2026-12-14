//go:build windows

package gusset

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipe = kernel32DLL.NewProc("CreateNamedPipeW")
	procCreateFileW     = kernel32DLL.NewProc("CreateFileW")
	procPeekNamedPipe   = kernel32DLL.NewProc("PeekNamedPipe")
)

const (
	pipeAccessInbound       = 0x00000001
	fileFlagFirstPipeInst   = 0x00080000
	fileFlagOverlapped      = 0x40000000
	pipeTypeByte            = 0x00000000
	pipeReadModeByte        = 0x00000000
	pipeWait                = 0x00000000
	pipeRejectRemoteClients = 0x00000008
	pipeBufferSize          = 65536
)

var winPipeSeq atomic.Uint64

// openCompletionPipe creates a local Windows named pipe pair:
//   - the read end is opened with FILE_FLAG_OVERLAPPED and wrapped in os.NewFile
//     so Go's runtime registers it with the IOCP netpoller (zero pinned OS threads);
//   - the write end is opened synchronously with GENERIC_WRITE (non-inheritable)
//     and handed to Rust, which switches it to PIPE_NOWAIT via SetNamedPipeHandleState.
func openCompletionPipe() (*os.File, uintptr, func(), error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: generate completion pipe name: %w", err)
	}
	seq := winPipeSeq.Add(1)
	name := fmt.Sprintf(`\\.\pipe\gusset-%d-%d-%s`, os.Getpid(), seq, hex.EncodeToString(rnd[:]))
	nameUTF16, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: encode completion pipe name: %w", err)
	}

	// Non-inheritable security attributes so child processes do not inherit the handles.
	var sa syscall.SecurityAttributes
	sa.Length = uint32(unsafe.Sizeof(sa))
	sa.InheritHandle = 0

	serverRaw, _, callErr := procCreateNamedPipe.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		pipeAccessInbound|fileFlagOverlapped|fileFlagFirstPipeInst,
		pipeTypeByte|pipeReadModeByte|pipeWait|pipeRejectRemoteClients,
		1, // nMaxInstances
		pipeBufferSize,
		pipeBufferSize,
		0, // nDefaultTimeOut
		uintptr(unsafe.Pointer(&sa)),
	)
	serverHandle := syscall.Handle(serverRaw)
	if serverHandle == syscall.InvalidHandle {
		return nil, 0, nil, fmt.Errorf("gusset: CreateNamedPipeW: %w", callErr)
	}

	clientRaw, _, callErr := procCreateFileW.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		syscall.GENERIC_WRITE,
		0,
		uintptr(unsafe.Pointer(&sa)),
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	clientHandle := syscall.Handle(clientRaw)
	if clientHandle == syscall.InvalidHandle {
		_ = syscall.CloseHandle(serverHandle)
		return nil, 0, nil, fmt.Errorf("gusset: CreateFileW completion pipe writer: %w", callErr)
	}

	readEnd := os.NewFile(uintptr(serverHandle), name)
	if readEnd == nil {
		_ = syscall.CloseHandle(serverHandle)
		_ = syscall.CloseHandle(clientHandle)
		return nil, 0, nil, fmt.Errorf("gusset: os.NewFile failed for completion pipe")
	}

	closeWrite := func() { _ = syscall.CloseHandle(clientHandle) }
	return readEnd, uintptr(clientHandle), closeWrite, nil
}

func canAttachRing(r *os.File) bool {
	return r != nil
}
