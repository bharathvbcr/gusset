package r1clean

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
extern void gusset_a(void);
*/
import "C"

func A() { C.gusset_a() }
