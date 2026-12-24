package r5bad

/*
#cgo noescape gusset_cancel_all
#cgo nocallback gusset_cancel_all

extern void gusset_submit(void);
extern void gusset_cancel(void);
extern void gusset_cancel_all(void);

#define SUBMIT_ALIAS gusset_submit // want `R5: C trampoline SUBMIT_ALIAS reaches export gusset_submit`

static void direct_tramp(void) { // want `R5: C trampoline direct_tramp reaches export gusset_submit`
	gusset_submit();
}

static void hop2(void) { // want `R5: C trampoline hop2 reaches export gusset_submit`
	gusset_submit();
}

static void hop1(void) { // want `R5: C trampoline hop1 reaches export gusset_submit \(hop1 -> hop2 -> gusset_submit\)`
	hop2();
}
*/
import "C"

func CallMissing() {
	C.gusset_cancel() // want `R5: missing '#cgo noescape gusset_cancel'` `R5: missing '#cgo nocallback gusset_cancel'`
	C.gusset_cancel_all()
	C.direct_tramp() // want `R5: C\.direct_tramp invokes C trampoline reaching export gusset_submit`
	C.hop1()         // want `R5: C\.hop1 invokes C trampoline reaching export gusset_submit \(hop1 -> hop2 -> gusset_submit\)`
}

//export badCallback
func badCallback() {}
