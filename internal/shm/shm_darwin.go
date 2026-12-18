//go:build darwin

package shm

/*
#include <fcntl.h>
#include <sys/mman.h>
#include <unistd.h>

#cgo noescape gusset_darwin_shm_create
#cgo nocallback gusset_darwin_shm_create

static int gusset_darwin_shm_create(const char *name) {
	int fd = shm_open(name, O_RDWR | O_CREAT | O_EXCL, 0600);
	if (fd >= 0) {
		shm_unlink(name);
	}
	return fd;
}
*/
import "C"

import (
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var darwinShmSeq atomic.Uint64

func createShmFD() (int, error) {
	pid := os.Getpid()
	for attempt := 0; attempt < 16; attempt++ {
		seq := darwinShmSeq.Add(1)
		// macOS POSIX shm names must start with '/' and be <= 31 bytes (PSHMNAMLEN).
		name := fmt.Sprintf("/gs%x_%x\x00", pid&0xfffff, seq&0xffffffff)
		nameBytes := []byte(name)
		fd, err := C.gusset_darwin_shm_create((*C.char)(unsafe.Pointer(&nameBytes[0])))
		if fd >= 0 {
			syscall.CloseOnExec(int(fd))
			return int(fd), nil
		}
		if err == syscall.EEXIST || err == syscall.EINTR {
			continue
		}
		return -1, fmt.Errorf("shm: shm_open: %w", err)
	}
	return -1, fmt.Errorf("shm: shm_open: could not allocate unique segment name")
}
