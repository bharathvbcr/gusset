package r1bad // want `R1: export gusset_b has no Go wrapper \(no C\.gusset_b reference\)`

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
extern void gusset_a(void);
*/
import "C"

func A() { C.gusset_a() }
