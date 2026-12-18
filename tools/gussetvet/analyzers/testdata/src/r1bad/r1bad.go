package r1bad // want "R1: export unwrapped_fn has no Go wrapper"

/*
#cgo noescape wrapped_fn
#cgo nocallback wrapped_fn
int wrapped_fn(void);
int unwrapped_fn(void);
*/
import "C"

func Wrapped() {
	_ = C.wrapped_fn()
}
