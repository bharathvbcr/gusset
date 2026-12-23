//go:build unix

package shm

import (
	"errors"
	"fmt"
	"syscall"
)

func munmapSlice(d []byte) error {
	return syscall.Munmap(d)
}

// Create allocates a new POSIX shared-memory segment of at least size bytes
// (rounded up to a page boundary), maps it into the current process, and
// returns the open file descriptor (for passing via SCM_RIGHTS) along with the
// mapped Segment. The caller MUST close fd after sending it.
func Create(size int) (int, *Segment, error) {
	if size <= 0 {
		return -1, nil, errors.New("shm: size must be positive")
	}
	aligned := PageAlign(size)
	fd, err := createShmFD()
	if err != nil {
		return -1, nil, err
	}
	if err := ftruncateRetry(fd, int64(aligned)); err != nil {
		_ = syscall.Close(fd)
		return -1, nil, fmt.Errorf("shm: ftruncate(%d): %w", aligned, err)
	}
	data, err := syscall.Mmap(fd, 0, aligned, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		_ = syscall.Close(fd)
		return -1, nil, fmt.Errorf("shm: mmap(%d): %w", aligned, err)
	}
	return fd, &Segment{data: data, size: aligned}, nil
}

// Attach maps an existing shared-memory file descriptor of size bytes into the
// current process and closes fd unconditionally.
func Attach(fd int, size int) (*Segment, error) {
	defer func() { _ = syscall.Close(fd) }()
	if size <= 0 {
		return nil, errors.New("shm: attach size must be positive")
	}
	data, err := syscall.Mmap(fd, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("shm: attach mmap(%d): %w", size, err)
	}
	return &Segment{data: data, size: size}, nil
}

func ftruncateRetry(fd int, size int64) error {
	for {
		err := syscall.Ftruncate(fd, size)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
