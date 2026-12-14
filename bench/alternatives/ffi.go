package alternatives

/*
#cgo LDFLAGS: ${SRCDIR}/../seed/rs/target/release/libffibench.a -lm -ldl -lpthread
#cgo noescape rs_spin
#cgo nocallback rs_spin
#include <stdint.h>
uint64_t rs_spin(uint64_t iters);
*/
import "C"

// RawCgoSpin invokes the reference Rust rs_spin loop directly via blocking cgo.
// It serves both as the RawCgo baseline on the same host and as the ground-truth
// checksum oracle for unit tests.
func RawCgoSpin(iters uint64) uint64 {
	return uint64(C.rs_spin(C.uint64_t(iters)))
}
