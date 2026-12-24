package r4bad

/*
#include <stdlib.h>

#define MY_FREE free
#define DROP(x) free(x)
#define GROW(p, n) realloc(p, n)

static void direct_free(void *p) { free(p); }
static void paren_free(void *p) { (free)(p); }
static void macro_obj(void *p) { MY_FREE(p); }
static void macro_fn(void *p) { DROP(p); }
static void* direct_realloc(void *p, size_t n) { return realloc(p, n); }
static void* paren_realloc(void *p, size_t n) { return (realloc)(p, n); }
static void* macro_realloc(void *p, size_t n) { return GROW(p, n); }
static void fnptr_free(void *p) {
	void (*fn)(void*) = free;
	fn(p);
}
static void fnptr_realloc(void) {
	void *(*fn)(void*, size_t) = &realloc;
	(void)fn;
}
extern void gusset_buf_free(void *p);
static void ok_free(void *p) { gusset_buf_free(p); }
*/
import "C"
import "unsafe"

func BadGo(p unsafe.Pointer) {
	C.free(p)
	_ = C.realloc(p, 16)
}
