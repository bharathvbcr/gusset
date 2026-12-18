//go:build unix

package isolate

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// createTempFD creates an unlinked temporary file of size bytes with O_CLOEXEC.
// Used on macOS/non-Linux Unix and as a Linux fallback if memfd_create is
// unavailable.
func createTempFD(size int) (int, error) {
	f, err := os.CreateTemp("", "gusset-ipc-*")
	if err != nil {
		return -1, err
	}
	// Unlink immediately so the backing file disappears automatically even on
	// SIGKILL.
	_ = os.Remove(f.Name())
	rawFD := int(f.Fd())
	fd, err := syscall.Dup(rawFD)
	_ = f.Close()
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(fd)
	if size > 0 {
		if err := ftruncateRetry(fd, int64(size)); err != nil {
			_ = syscall.Close(fd)
			return -1, err
		}
	}
	return fd, nil
}

func ftruncateRetry(fd int, size int64) error {
	for {
		err := syscall.Ftruncate(fd, size)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

// writeAllFD writes data to fd starting at offset 0 using Pwrite (without
// advancing the file offset) and retries on EINTR.
func writeAllFD(fd int, data []byte) error {
	off := 0
	for off < len(data) {
		n, err := syscall.Pwrite(fd, data[off:], int64(off))
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("isolate: short pwrite to shared fd at offset %d/%d", off, len(data))
		}
		off += n
	}
	return nil
}

// readIntoSliceFD reads exactly len(dst) bytes from fd starting at offset 0
// directly into dst using Pread (avoiding intermediate allocations or mmap
// teardown).
func readIntoSliceFD(fd int, dst []byte) error {
	off := 0
	for off < len(dst) {
		n, err := syscall.Pread(fd, dst[off:], int64(off))
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("isolate: unexpected EOF reading shared fd at offset %d/%d", off, len(dst))
		}
		off += n
	}
	return nil
}

// readAllFD reads exactly length bytes from fd starting at offset 0 using Pread.
func readAllFD(fd int, length int) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	out := make([]byte, length)
	if err := readIntoSliceFD(fd, out); err != nil {
		return nil, err
	}
	return out, nil
}

// mmapFD maps length bytes of fd at offset 0. Mappings are page-aligned
// (>= 4096 bytes), satisfying R16's 64-byte alignment requirement.
func mmapFD(fd int, length int, writable bool) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	prot := syscall.PROT_READ
	if writable {
		prot |= syscall.PROT_WRITE
	}
	data, err := syscall.Mmap(fd, 0, length, prot, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	return data[:length:length], nil
}

// munmapFD releases a mapping obtained from mmapFD.
func munmapFD(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return syscall.Munmap(data)
}

// createPayloadFD allocates a shared-memory fd, writes data once, and seals it
// read-only (on Linux) before returning the fd with O_CLOEXEC set.
func createPayloadFD(data []byte) (int, error) {
	fd, err := createShmFD(0, false)
	if err != nil {
		return -1, err
	}
	if err := writeAllFD(fd, data); err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	if err := sealReadOnlyFD(fd); err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}
