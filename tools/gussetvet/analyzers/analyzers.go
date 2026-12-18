// Package analyzers provides go/analysis analyzers enforcing Gusset's FFI
// boundary, allocator symmetry, export wrapper, Buffer.Bytes() lifetime, and
// Submit ticket collection rules.
package analyzers

import (
	"golang.org/x/tools/go/analysis"
)

// Config configures the Gusset analyzers when constructed programmatically
// (for example by the golangci-lint module plugin).
type Config struct {
	// ExportsFile optionally specifies an explicit exports.txt path for R1/R5.
	// When empty, R5 auto-discovers cgo symbols and R1 reads <pkgdir>/exports.txt
	// if present in a cgo-importing package.
	ExportsFile string
	// CheckTests enables Buffer.Bytes() and Submit ticket checks on _test.go files.
	// Defaults to false so adversarial/pitfall unit tests are not flagged.
	CheckTests bool
}

// All returns the default set of Gusset analyzers for standalone CLI / go vet use.
func All() []*analysis.Analyzer {
	return NewAll(Config{})
}

// NewAll constructs fresh analyzer instances configured with cfg.
func NewAll(cfg Config) []*analysis.Analyzer {
	return []*analysis.Analyzer{
		NewR5Analyzer(cfg),
		NewR4Analyzer(cfg),
		NewR1Analyzer(cfg),
		NewBufferAnalyzer(cfg),
		NewSubmitAnalyzer(cfg),
	}
}
