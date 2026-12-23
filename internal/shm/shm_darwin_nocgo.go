//go:build darwin && !cgo

package shm

import "errors"

func createShmFD() (int, error) {
	return -1, errors.New("shm: darwin shared memory requires cgo")
}
