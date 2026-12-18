package bad

/*
#include <stdint.h>
#cgo noescape partial_fn
static inline uint64_t partial_fn(uint64_t x) { return x; }
static inline uint64_t missing_both(uint64_t x) { return x; }
*/
import "C"

func CallMissing() uint64 {
	a := C.partial_fn(C.uint64_t(1))   // want `missing '#cgo nocallback partial_fn'`
	b := C.missing_both(C.uint64_t(2)) // want `missing '#cgo noescape missing_both'` `missing '#cgo nocallback missing_both'`
	return uint64(a + b)
}
