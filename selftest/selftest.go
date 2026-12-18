// Package selftest provides a portable runtime self-test entry point for Gusset
// adopters shipping both cgo-enabled Unix binaries and pure-Go or Windows builds.
//
// On Unix targets with cgo enabled, [Run] delegates to gusset.SelfTest to
// verify ABI layout, panic containment, and per-handle poisoning. On non-Unix
// or non-cgo builds, [Run] compiles cleanly and fails closed with [ErrNotLinked].
package selftest

import "errors"

// ErrNotLinked is returned by [Run] when built without cgo or on a non-Unix
// target where Gusset's native Rust runtime is not linked.
var ErrNotLinked = errors.New("gusset/selftest: native runtime not linked (requires cgo on a unix target)")
