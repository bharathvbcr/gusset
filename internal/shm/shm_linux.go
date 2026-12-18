//go:build linux

package shm

import (
	"fmt"
	"syscall"
	"unsafe"
)

const mfdCloexec = 0x0001

var memfdName = [...]byte{'g', 'u', 's', 's', 'e', 't', '-', 's', 'h', 'm', 0}

func createShmFD() (int, error) {
	for {
		fd, _, errno := syscall.Syscall(
			sysMemfdCreate,
			uintptr(unsafe.Pointer(&memfdName[0])),
			mfdCloexec,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return -1, fmt.Errorf("shm: memfd_create: %w", errno)
		}
		return int(fd), nil
	}
}
