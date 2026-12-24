package r6bad

/*
#cgo noescape gusset_submit
#cgo nocallback gusset_submit

#include <stdlib.h>
#include <stdint.h>

extern void gusset_submit(void *p);
extern void** alloc_slot(void);
*/
import "C"
import "unsafe"

type FakeBuffer struct {
	data []byte
}

func (b *FakeBuffer) Bytes() []byte { return b.data }
func (b *FakeBuffer) Free() error   { b.data = nil; return nil }

var globalPtr unsafe.Pointer
var globalSlice []byte

type Nested struct {
	P *int
}

func BadRetainedPtr() {
	x := 42
	p := unsafe.Pointer(&x)
	globalPtr = p // want `R6: Go pointer p passed to C export is retained in package-level variable across calls`
	C.gusset_submit(p)
}

func BadMultiCallPtr() {
	x := 42
	p := unsafe.Pointer(&x)
	C.gusset_submit(p)
	C.gusset_submit(p) // want `R6: Go pointer p is passed across multiple C export calls`
}

func BadNestedPtr() {
	v := 1
	n := Nested{P: &v}
	C.gusset_submit(unsafe.Pointer(&n)) // want `R6: passing Go pointer containing nested Go pointers to C\.gusset_submit`
}

func BadStoreIntoC() {
	slot := C.alloc_slot()
	v := 1
	dst := (*unsafe.Pointer)(unsafe.Pointer(slot))
	*dst = unsafe.Pointer(&v) // want `R6: storing Go pointer into C-allocated memory`
}

func BadReturnBufferView(b *FakeBuffer) []byte {
	defer b.Free()
	view := b.Bytes()
	return view // want `R16: Rust buffer slice view view returned after Buffer\.Free/defer Free`
}

func BadGlobalBufferView(b *FakeBuffer) {
	defer b.Free()
	view := b.Bytes()
	globalSlice = view // want `R16: Rust buffer slice view view escapes into package-level variable`
}

func BadGoroutineBufferView(b *FakeBuffer) {
	defer b.Free()
	view := b.Bytes()
	go func() {
		_ = len(view) // want `R16: Rust buffer slice view view captured by goroutine`
	}()
}

func BadUseAfterFree(b *FakeBuffer) byte {
	view := b.Bytes()
	_ = b.Free()
	return view[0] // want `R16: Rust buffer slice view view used after explicit b\.Free\(\)`
}

func BadUnsafeString(b *FakeBuffer) string {
	defer b.Free()
	view := b.Bytes()
	return unsafe.String(&view[0], len(view)) // want `R16: unsafe\.String over Rust-owned buffer memory`
}

func CleanCopyBeforeFree(b *FakeBuffer) []byte {
	defer b.Free()
	out := append([]byte(nil), b.Bytes()...)
	return out
}
