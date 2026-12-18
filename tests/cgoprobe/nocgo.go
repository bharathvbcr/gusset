//go:build !cgo

package cgoprobe

import "unsafe"

// Available reports whether the cgo probe is compiled in.
const Available = false

// StoreGoPointerIntoCMemory requires cgo and is not used when cgo is disabled.
func StoreGoPointerIntoCMemory() {
	panic("cgoprobe: StoreGoPointerIntoCMemory requires cgo")
}

// FreeWithLibcFree requires cgo and is not used when cgo is disabled.
func FreeWithLibcFree(_ unsafe.Pointer) {
	panic("cgoprobe: FreeWithLibcFree requires cgo")
}
