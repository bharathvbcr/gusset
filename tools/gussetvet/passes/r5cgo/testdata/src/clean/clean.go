package clean

/*
#include <stdint.h>
#cgo noescape ok_fn
#cgo nocallback ok_fn
typedef uint64_t MyHandle;
static inline MyHandle ok_fn(uint32_t x) { return (MyHandle)x; }
*/
import "C"

func CallOK(x uint32) uint64 {
	// C.uint32_t and C.MyHandle are C type conversions, not C function calls.
	h := C.MyHandle(C.ok_fn(C.uint32_t(x)))
	return uint64(h)
}
