package r4bad

/*
#include <stdlib.h>
static void fine(void* p) { (void)p; }
*/
import "C"

import "unsafe"

func DirectFree(p unsafe.Pointer) {
	C.free(p) // want "R4: C.free on Rust-owned memory"
}

func AliasFree() {
	fn := C.free // want "R4: C.free on Rust-owned memory"
	_ = fn
}
