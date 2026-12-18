package analyzers

import (
	"go/ast"
	"regexp"

	"golang.org/x/tools/go/analysis"
)

// preambleFree matches a call to free( in C code, not gusset_buf_free( or
// gusset_status_free(.
var preambleFree = regexp.MustCompile(`(^|[^A-Za-z0-9_])free\s*\(`)

// NewR4Analyzer returns an analyzer enforcing Gusset rule R4:
// Go must never call C.free (or free() in a cgo preamble) on Rust-owned memory.
func NewR4Analyzer(_ Config) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: "gussetr4",
		Doc:  "enforces Gusset R4: no C.free or cgo preamble free() on Rust-owned memory",
		Run:  runR4,
	}
}

func runR4(pass *analysis.Pass) (any, error) {
	files, _, err := originalSourceFiles(pass)
	if err != nil {
		return nil, err
	}

	for _, sf := range files {
		if isCgoProbeFile(sf.filename) {
			continue
		}
		ast.Inspect(sf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
				pass.Reportf(sel.Pos(), "R4: C.free on Rust-owned memory; use gusset_buf_free / Buffer.Free")
			}
			return true
		})
		for _, line := range preambleLines(sf.file) {
			if preambleFree.MatchString(line.text) {
				pass.Reportf(line.pos, "R4: free() in a cgo preamble; Rust memory is released only by its own *_free export")
			}
		}
	}
	return nil, nil
}
