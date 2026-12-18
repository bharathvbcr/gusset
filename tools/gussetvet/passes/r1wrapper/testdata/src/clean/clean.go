package clean

/*
static inline void fn_wrapped(void) {}
*/
import "C"

func Wrap() { C.fn_wrapped() }
