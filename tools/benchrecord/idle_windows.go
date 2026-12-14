//go:build windows

package main

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32Idle       = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemTimes = kernel32Idle.NewProc("GetSystemTimes")
)

type winFileTime struct {
	LowDateTime  uint32
	HighDateTime uint32
}

func (ft winFileTime) uint64() uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func sampleSystemTimes() (idle, total uint64, err error) {
	var idleFT, kernelFT, userFT winFileTime
	r1, _, callErr := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idleFT)),
		uintptr(unsafe.Pointer(&kernelFT)),
		uintptr(unsafe.Pointer(&userFT)),
	)
	if r1 == 0 {
		return 0, 0, fmt.Errorf("GetSystemTimes: %w", callErr)
	}
	// On Windows, kernelTime includes idleTime.
	idle = idleFT.uint64()
	total = kernelFT.uint64() + userFT.uint64()
	return idle, total, nil
}

func readCPUIdle() (float64, error) {
	idle1, total1, err := sampleSystemTimes()
	if err != nil {
		return 0, err
	}
	time.Sleep(500 * time.Millisecond)
	idle2, total2, err := sampleSystemTimes()
	if err != nil {
		return 0, err
	}
	totalDelta := total2 - total1
	if totalDelta == 0 {
		return 0, fmt.Errorf("zero CPU ticks elapsed in GetSystemTimes")
	}
	idleDelta := idle2 - idle1
	return (float64(idleDelta) / float64(totalDelta)) * 100.0, nil
}
