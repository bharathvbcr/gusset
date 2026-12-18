//go:build linux

package isolate

import (
	"errors"
	"syscall"
	"unsafe"
)

const (
	mfdCloexec      = 0x0001
	mfdAllowSealing = 0x0002

	fAddSeals   = 1033
	fSealSeal   = 0x0001
	fSealShrink = 0x0002
	fSealGrow   = 0x0004
	fSealWrite  = 0x0008
)

var memfdName = [...]byte{'g', 'u', 's', 's', 'e', 't', '-', 'i', 'p', 'c', 0}

// createShmFD allocates a memfd of size bytes with O_CLOEXEC and sealing
// enabled. If writable is true, ftruncate and F_SEAL_SHRINK|F_SEAL_GROW are
// applied immediately so the mapping size cannot change while writable.
// When writable is false and size == 0, ftruncate is skipped because the
// caller will populate the file with Pwrite before sealing.
func createShmFD(size int, writable bool) (int, error) {
	if sysMemfdCreate == 0 {
		return createTempFD(size)
	}
	r1, _, errno := syscall.Syscall(
		sysMemfdCreate,
		uintptr(unsafe.Pointer(&memfdName[0])),
		mfdCloexec|mfdAllowSealing,
		0,
	)
	if errno != 0 {
		if errors.Is(errno, syscall.ENOSYS) {
			return createTempFD(size)
		}
		return -1, errno
	}
	fd := int(r1)
	if size > 0 {
		if err := ftruncateRetry(fd, int64(size)); err != nil {
			_ = syscall.Close(fd)
			return -1, err
		}
	}
	if writable {
		// Prevent size changes so receivers never hit SIGBUS while keeping
		// PROT_WRITE mmaps allowed for caller-owned buffers.
		_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), fAddSeals, fSealShrink|fSealGrow)
	}
	return fd, nil
}

// sealReadOnlyFD seals a memfd against shrinking, growing, writing, and
// further seal changes. No writable mmap may be active on fd.
func sealReadOnlyFD(fd int) error {
	_, _, errno := syscall.Syscall(
		syscall.SYS_FCNTL,
		uintptr(fd),
		fAddSeals,
		fSealShrink|fSealGrow|fSealWrite|fSealSeal,
	)
	if errno != 0 && !errors.Is(errno, syscall.EINVAL) && !errors.Is(errno, syscall.EPERM) {
		return errno
	}
	return nil
}
