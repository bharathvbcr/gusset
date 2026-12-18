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

	"github.com/bharathvbcr/gusset/internal/ffi"
)

var (
	kernel32DLL          = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipe  = kernel32DLL.NewProc("CreateNamedPipeW")
	procConnectNamedPipe = kernel32DLL.NewProc("ConnectNamedPipe")
	procCreateEvent      = kernel32DLL.NewProc("CreateEventW")
	procGetOverlapped    = kernel32DLL.NewProc("GetOverlappedResult")
	procPeekNamedPipe    = kernel32DLL.NewProc("PeekNamedPipe")
)

const (
	pipeAccessInbound        = 0x00000001
	fileFlagOverlapped       = 0x40000000
	fileFlagFirstPipeInst    = 0x00080000
	pipeTypeByte             = 0x00000000
	pipeReadModeByte         = 0x00000000
	pipeWait                 = 0x00000000
	pipeRejectRemoteClients  = 0x00000008
	errIOPending             = syscall.Errno(997)
	errPipeConnected         = syscall.Errno(535)
	errBrokenPipe            = syscall.Errno(109)
	minWindowsPipeBufferSize = 65536
)

var wakePipeSeq atomic.Uint64

// openWakePipe creates an overlapped Windows named pipe pair for completion
// wakes. The server read end is wrapped in os.NewFile so Go registers it with
// the IOCP netpoller (preventing OS thread pinning per parked handle); the
// client write end is opened with FILE_FLAG_OVERLAPPED and passed to Rust.
func openWakePipe(poolSize uint32) (*os.File, uintptr, func(), error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: generate wake pipe name: %w", err)
	}
	seq := wakePipeSeq.Add(1)
	name := fmt.Sprintf(`\\.\pipe\gusset-%d-%d-%s`, os.Getpid(), seq, hex.EncodeToString(rnd[:]))
	nameUTF16, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: encode wake pipe name: %w", err)
	}

	bufSize := uint32(minWindowsPipeBufferSize)
	if need := poolSize * uint32(ffi.InlineRecordMax); need > bufSize {
		bufSize = need
	}

	openMode := uint32(pipeAccessInbound | fileFlagOverlapped | fileFlagFirstPipeInst)
	pipeMode := uint32(pipeTypeByte | pipeReadModeByte | pipeWait | pipeRejectRemoteClients)

	serverRaw, _, callErr := procCreateNamedPipe.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		uintptr(openMode),
		uintptr(pipeMode),
		1,                // nMaxInstances
		uintptr(bufSize), // nOutBufferSize
		uintptr(bufSize), // nInBufferSize
		0,                // nDefaultTimeOut
		0,                // lpSecurityAttributes (non-inheritable)
	)
	server := syscall.Handle(serverRaw)
	if server == syscall.InvalidHandle {
		return nil, 0, nil, fmt.Errorf("gusset: CreateNamedPipeW: %w", callErr)
	}

	evRaw, _, callErr := procCreateEvent.Call(0, 1, 0, 0)
	if evRaw == 0 {
		_ = syscall.CloseHandle(server)
		return nil, 0, nil, fmt.Errorf("gusset: CreateEventW: %w", callErr)
	}
	ev := syscall.Handle(evRaw)
	defer func() { _ = syscall.CloseHandle(ev) }()

	var ov syscall.Overlapped
	ov.HEvent = ev
	pending := false
	ok, _, callErr := procConnectNamedPipe.Call(uintptr(server), uintptr(unsafe.Pointer(&ov)))
	if ok == 0 {
		switch callErr {
		case errIOPending:
			pending = true
		case errPipeConnected:
			// Already connected.
		default:
			_ = syscall.CloseHandle(server)
			return nil, 0, nil, fmt.Errorf("gusset: ConnectNamedPipe: %w", callErr)
		}
	}

	client, err := syscall.CreateFile(
		nameUTF16,
		syscall.GENERIC_WRITE,
		0,
		nil, // non-inheritable
		syscall.OPEN_EXISTING,
		fileFlagOverlapped,
		0,
	)
	if err != nil {
		_ = syscall.CloseHandle(server)
		return nil, 0, nil, fmt.Errorf("gusset: CreateFileW wake pipe client: %w", err)
	}

	if pending {
		var transferred uint32
		ok, _, callErr := procGetOverlapped.Call(
			uintptr(server),
			uintptr(unsafe.Pointer(&ov)),
			uintptr(unsafe.Pointer(&transferred)),
			1,
		)
		if ok == 0 {
			_ = syscall.CloseHandle(client)
			_ = syscall.CloseHandle(server)
			return nil, 0, nil, fmt.Errorf("gusset: GetOverlappedResult(ConnectNamedPipe): %w", callErr)
		}
	}

	// os.NewFile registers the overlapped handle with Go's IOCP netpoller.
	r := os.NewFile(uintptr(server), name)
	closeWrite := func() {
		_ = syscall.CloseHandle(client)
	}
	return r, uintptr(client), closeWrite, nil
}

// supportsRing reports whether the read end supports non-blocking reads needed
// by the shared-memory completion ring. On Windows, ticketReader uses
// PeekNamedPipe for non-blocking polls and IOCP os.File.Read for parking.
func supportsRing(_ *os.File) bool {
	return true
}
