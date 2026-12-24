package r5clean

/*
#cgo noescape gusset_submit
#cgo nocallback gusset_submit
#cgo noescape gusset_cancel
#cgo nocallback gusset_cancel

extern void gusset_submit(void);
extern void gusset_cancel(void);

static int pure_helper(int x) {
	return x + 1;
}
*/
import "C"

func Clean() {
	C.gusset_submit()
	C.gusset_cancel()
	_ = C.pure_helper(1)
}
