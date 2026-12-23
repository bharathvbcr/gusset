//go:build !(linux || darwin) || !cgo

package ffi

// archive_hash.go has no build tag, so this package would otherwise compile
// when cgo is off (including Go 1.28 CGO_ENABLED=bindings) or GOOS is outside
// Linux/macOS (such as windows, wasip1, freebsd, openbsd, netbsd, illumos,
// solaris, or aix) and the refusal would be a later missing symbol. The
// conversion is a type error on purpose: the compiler prints it. A comment
// does not.
var _ int = "gusset requires cgo on a unix target (Linux or macOS); see docs/platforms.md"
