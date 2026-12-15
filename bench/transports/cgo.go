package transportbench

/*
#cgo LDFLAGS: -L${SRCDIR}/rs/target/release -Wl,-rpath,${SRCDIR}/rs/target/release -ltransportbench -lm -ldl -lpthread
#cgo noescape tb_spin
#cgo nocallback tb_spin
#include <stdint.h>
uint64_t tb_spin(uint64_t iters);
*/
import "C"

// SpinCgo calls the native Rust workload directly over a blocking cgo call.
func SpinCgo(iters uint64) uint64 {
	return uint64(C.tb_spin(C.uint64_t(iters)))
}
