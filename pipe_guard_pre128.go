//go:build !go1.28

package gusset

import "runtime"

// defaultBlockingPipeFallbackUnsafe reports whether the current pre-1.28 Go
// toolchain is before Go 1.27.6 and therefore affected by Go issues #81759
// and #83882 (blocking pipe reads can hang stop-the-world GC).
func defaultBlockingPipeFallbackUnsafe() bool {
	return isBeforeGo127_6(runtime.Version())
}
