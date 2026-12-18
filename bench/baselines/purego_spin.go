package baselines

import "math/bits"

// pureGoSpin runs the byte-identical arithmetic of Rust's rs_spin in pure Go.
// Unsigned 64-bit arithmetic wraps identically in Go and Rust wrapping_*.
//
//go:noinline
func pureGoSpin(iters uint64) uint64 {
	var acc uint64
	for i := uint64(0); i < iters; i++ {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	return acc
}
