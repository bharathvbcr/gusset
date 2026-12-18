//go:build !unix || !cgo

package selftest

import "context"

// Run fails closed with [ErrNotLinked] when built without cgo or on a non-Unix
// target.
func Run(_ context.Context) error {
	return ErrNotLinked
}
