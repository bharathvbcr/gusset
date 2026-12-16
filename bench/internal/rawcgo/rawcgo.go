// Package rawcgo provides a minimal raw-cgo C-heap allocator for comparative
// memory-pressure benchmarks in bench/. The C implementation lives in rawcgo.c
// so no Go file or cgo preamble calls free() directly (R4).
package rawcgo

/*
#include <stddef.h>

extern void* bench_raw_alloc(size_t n);
extern void bench_raw_free(void* p);

#cgo noescape bench_raw_alloc
#cgo nocallback bench_raw_alloc
#cgo noescape bench_raw_free
#cgo nocallback bench_raw_free
*/
import "C"
import "unsafe"

// Alloc allocates n zero-filled bytes on the C heap.
func Alloc(n int) unsafe.Pointer {
	return C.bench_raw_alloc(C.size_t(n))
}

// Free releases a pointer returned by Alloc.
func Free(p unsafe.Pointer) {
	if p != nil {
		C.bench_raw_free(p)
	}
}
