//go:build !unix

package shm

import "errors"

var errUnsupported = errors.New("shm: shared memory is unsupported on this platform")

func munmapSlice([]byte) error {
	return errUnsupported
}

// Create is unsupported on non-Unix platforms.
func Create(int) (int, *Segment, error) {
	return -1, nil, errUnsupported
}

// Attach is unsupported on non-Unix platforms.
func Attach(int, int) (*Segment, error) {
	return nil, errUnsupported
}
