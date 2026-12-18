//go:build unix && cgo

package selftest

import (
	"context"

	"github.com/bharathvbcr/gusset"
)

// Run executes Gusset's built-in runtime self-test, verifying ABI layout,
// Rust panic containment, and per-handle poisoning.
func Run(ctx context.Context) error {
	return gusset.SelfTest(ctx)
}
