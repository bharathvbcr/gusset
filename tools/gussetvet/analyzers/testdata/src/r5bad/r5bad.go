package r5bad

/*
#cgo noescape ok_fn
#cgo nocallback ok_fn
#cgo nocallback missing_noescape_fn
#cgo noescape missing_nocallback_fn
int ok_fn(void);
int missing_noescape_fn(void);
int missing_nocallback_fn(void);
*/
import "C"

func Good() {
	_ = C.ok_fn()
}

func BadNoEscape() {
	_ = C.missing_noescape_fn() // want "R5: missing '#cgo noescape missing_noescape_fn'"
}

func BadNoCallback() {
	_ = C.missing_nocallback_fn() // want "R5: missing '#cgo nocallback missing_nocallback_fn'"
}
