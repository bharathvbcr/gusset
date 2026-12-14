//go:build go1.28

package gusset

// defaultBlockingPipeFallbackUnsafe is false on Go 1.28+, which includes the
// fix for blocking pipe reads hanging stop-the-world GC (Go issue #81759).
func defaultBlockingPipeFallbackUnsafe() bool {
	return false
}
