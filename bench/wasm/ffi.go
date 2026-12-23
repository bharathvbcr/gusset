package wasmbench

/*
#cgo LDFLAGS: -L${SRCDIR}/../seed/rs/target/release -lffibench -lm -ldl -lpthread
#cgo noescape rs_spin
#cgo nocallback rs_spin
#include <stdint.h>
uint64_t rs_spin(uint64_t iters);
*/
import "C"

// Spin calls the raw blocking cgo rs_spin export from bench/seed/rs.
func Spin(iters uint64) uint64 { return uint64(C.rs_spin(C.uint64_t(iters))) }
