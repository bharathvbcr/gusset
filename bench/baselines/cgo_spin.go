package baselines

/*
#cgo LDFLAGS: -L${SRCDIR}/../seed/rs/target/release -lffibench -lm -ldl -lpthread
#cgo noescape rs_spin
#cgo nocallback rs_spin
#include <stdint.h>
uint64_t rs_spin(uint64_t iters);
*/
import "C"

// cgoSpin invokes the compiled Rust rs_spin loop directly over blocking cgo.
// Used by the RawCgo and SemCgo transport arms and by calibration.
func cgoSpin(iters uint64) uint64 {
	return uint64(C.rs_spin(C.uint64_t(iters)))
}
