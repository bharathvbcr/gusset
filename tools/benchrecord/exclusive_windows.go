//go:build windows

package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32Proc                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateToolhelp32Snapshot = kernel32Proc.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW          = kernel32Proc.NewProc("Process32FirstW")
	procProcess32NextW           = kernel32Proc.NewProc("Process32NextW")
	procOpenProcess              = kernel32Proc.NewProc("OpenProcess")
	procGetExitCodeProcess       = kernel32Proc.NewProc("GetExitCodeProcess")
)

const (
	th32csSnapProcess       = 0x00000002
	processQueryLimitedInfo = 0x1000
	stillActiveExitCode     = 259
	maxPathUTF16            = 260
)

type processEntry32W struct {
	Size            uint32
	Usage           uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	Threads         uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [maxPathUTF16]uint16
}

// checkExclusive verifies no other Go or Cargo benchmark binary is running on Windows.
func checkExclusive() error {
	selfPID := uint32(os.Getpid())
	snapRaw, _, err := procCreateToolhelp32Snapshot.Call(th32csSnapProcess, 0)
	snap := syscall.Handle(snapRaw)
	if snap == syscall.InvalidHandle {
		return fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer syscall.CloseHandle(snap)

	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	r1, _, err := procProcess32FirstW.Call(uintptr(snap), uintptr(unsafe.Pointer(&entry)))
	if r1 == 0 {
		return fmt.Errorf("Process32FirstW: %w", err)
	}
	for {
		if entry.ProcessID != selfPID && entry.ParentProcessID != selfPID {
			exe := strings.ToLower(syscall.UTF16ToString(entry.ExeFile[:]))
			if strings.HasSuffix(exe, ".test.exe") {
				return fmt.Errorf("competing benchmark process detected (pid %d): %s", entry.ProcessID, exe)
			}
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
		r1, _, _ = procProcess32NextW.Call(uintptr(snap), uintptr(unsafe.Pointer(&entry)))
		if r1 == 0 {
			break
		}
	}
	return nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	hRaw, _, _ := procOpenProcess.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if hRaw == 0 {
		return false
	}
	h := syscall.Handle(hRaw)
	defer syscall.CloseHandle(h)
	var code uint32
	r1, _, _ := procGetExitCodeProcess.Call(uintptr(h), uintptr(unsafe.Pointer(&code)))
	return r1 != 0 && code == stillActiveExitCode
}
