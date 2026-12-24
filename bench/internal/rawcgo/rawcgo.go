// Package rawcgo provides minimal raw cgo helpers used by comparative memory
// pressure benchmarks in package bench_test.
package rawcgo

/*
#cgo noescape raw_alloc_echo
#cgo nocallback raw_alloc_echo
#cgo noescape raw_unmap_buf
#cgo nocallback raw_unmap_buf
#cgo noescape raw_echo_into
#cgo nocallback raw_echo_into

#include <string.h>
#include <sys/mman.h>

static void *raw_alloc_echo(const unsigned char *in, size_t n) {
	if (n == 0) {
		return NULL;
	}
	void *p = mmap(NULL, n, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANON, -1, 0);
	if (p == MAP_FAILED) {
		return NULL;
	}
	if (in != NULL) {
		memcpy(p, in, n);
	}
	return p;
}

static void raw_unmap_buf(void *p, size_t n) {
	if (p != NULL && n > 0) {
		munmap(p, n);
	}
}

static void raw_echo_into(const unsigned char *in, unsigned char *out, size_t n) {
	if (n > 0 && in != NULL && out != NULL) {
		memcpy(out, in, n);
	}
}
*/
import "C"
import (
	"runtime"
	"sync/atomic"
	"unsafe"
)

// Buffer holds an off-heap mmap'd buffer with a runtime.AddCleanup backstop,
// modeling raw cgo foreign memory without Gusset's buffer budget backpressure.
type Buffer struct {
	ptr     unsafe.Pointer
	size    int64
	freed   atomic.Bool
	cleanup runtime.Cleanup
	live    *atomic.Int64
}

// AllocEcho allocates an off-heap C buffer of len(in) bytes, copies in into it,
// and registers a cleanup backstop. live tracks currently unfreed foreign bytes.
func AllocEcho(in []byte, live *atomic.Int64) *Buffer {
	n := len(in)
	var inPtr *C.uchar
	if n > 0 {
		inPtr = (*C.uchar)(unsafe.Pointer(unsafe.SliceData(in)))
	}
	p := C.raw_alloc_echo(inPtr, C.size_t(n))
	if p == nil && n > 0 {
		panic("rawcgo: mmap failed")
	}
	if live != nil {
		live.Add(int64(n))
	}
	b := &Buffer{
		ptr:  p,
		size: int64(n),
		live: live,
	}
	b.cleanup = runtime.AddCleanup(b, func(arg cleanupArg) {
		C.raw_unmap_buf(arg.ptr, C.size_t(arg.size))
		if arg.live != nil {
			arg.live.Add(-arg.size)
		}
	}, cleanupArg{ptr: p, size: int64(n), live: live})
	return b
}

type cleanupArg struct {
	ptr  unsafe.Pointer
	size int64
	live *atomic.Int64
}

// Free releases the underlying off-heap allocation immediately.
func (b *Buffer) Free() {
	if b == nil || b.freed.Swap(true) {
		return
	}
	b.cleanup.Stop()
	C.raw_unmap_buf(b.ptr, C.size_t(b.size))
	b.ptr = nil
	if b.live != nil {
		b.live.Add(-b.size)
	}
}

// EchoCall performs a synchronous raw cgo echo call into a newly allocated Go slice.
func EchoCall(in []byte) []byte {
	out := make([]byte, len(in))
	if len(in) > 0 {
		C.raw_echo_into(
			(*C.uchar)(unsafe.Pointer(unsafe.SliceData(in))),
			(*C.uchar)(unsafe.Pointer(unsafe.SliceData(out))),
			C.size_t(len(in)),
		)
	}
	return out
}
