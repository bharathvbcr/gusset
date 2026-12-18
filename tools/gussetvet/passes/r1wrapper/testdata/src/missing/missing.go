package missing // want `R1: export fn_missing has no Go wrapper \(no C\.fn_missing reference\)`

/*
static inline void fn_wrapped(void) {}
*/
import "C"

func Wrap() { C.fn_wrapped() }
