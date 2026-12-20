//go:build !(linux || darwin) || !cgo

package ffi

// archive_hash.go has no build tag, so this package would otherwise compile
// when cgo is off (including CGO_ENABLED=bindings) or GOOS is neither linux
// nor darwin, and the refusal would be a later missing symbol. The conversion
// is a type error on purpose: the compiler prints it. A comment does not.
var _ int = "gusset requires CGO_ENABLED=1 on Linux or macOS; see docs/platforms.md"
