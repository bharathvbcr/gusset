//go:build unix && !linux

package isolate

func createShmFD(size int, _ bool) (int, error) {
	return createTempFD(size)
}

func sealReadOnlyFD(_ int) error {
	return nil
}
