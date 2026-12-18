package bad

// #include <stdlib.h>
// static void direct_drop(void* p) { free(p); } // want `R4: free\(\) in a cgo preamble`
// static void commented_drop(void* p) { free /* bypass */ (p); } // want `R4: free\(\) in a cgo preamble`
// static void paren_drop(void* p) { (free)(p); } // want `R4: free\(\) in a cgo preamble`
// static void fnptr_drop(void* p) { void (*fn)(void*) = free; fn(p); } // want `R4: free\(\) in a cgo preamble`
// static void realloc_drop(void* p) { (void)realloc(p, 0); } // want `R4: realloc\(\.\.\., 0\) in a cgo preamble`
import "C"

import "unsafe"

func DirectCFree(p unsafe.Pointer) {
	C.free(p) // want `R4: C\.free on Rust-owned memory`
}

func AliasCFree() {
	fn := C.free // want `R4: C\.free on Rust-owned memory`
	_ = fn
}
