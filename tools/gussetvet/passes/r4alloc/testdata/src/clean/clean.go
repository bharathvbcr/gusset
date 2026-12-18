package clean

// #include <stdlib.h>
// /* free(p) inside a C block comment is ignored */
// // free(p) inside a C line comment is ignored
// static const char* note = "free(p) and realloc(p, 0) in a string";
// static void gusset_buf_free(void* p) { (void)p; }
// static void* grow(void* p) { return realloc(p, 64); }
import "C"

import "unsafe"

func SafeFree(p unsafe.Pointer) {
	C.gusset_buf_free(p)
	_ = C.grow(p)
}
