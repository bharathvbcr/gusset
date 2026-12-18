// Package r4alloc implements the Gusset R4 allocator-symmetry go/analysis pass.
//
// R4 requires that Go never calls C.free on Rust-owned memory, and that no cgo
// preamble invokes free() (directly, via comments/parentheses/multi-line/macros/
// function pointers) or realloc(..., 0).
package r4alloc

import (
	"go/ast"
	"path/filepath"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/clex"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/cgosrc"
)

// DefaultAllowedRelPaths lists the paths permitted to call C.free / preamble free().
//
// `tests/cgoprobe` frees memory it malloc'd itself, and holds the deliberate
// cross-free that the ASan job runs as a negative test.
var DefaultAllowedRelPaths = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// Config configures the r4alloc analyzer.
type Config struct {
	// RootDir is the repository/module root used to compute relative paths for
	// AllowedRelPaths matching. When empty, paths are matched by suffix against
	// AllowedRelPaths.
	RootDir string
	// AllowedRelPaths lists module-relative paths exempt from R4. When nil,
	// DefaultAllowedRelPaths is used.
	AllowedRelPaths map[string]bool
}

// Analyzer is the default r4alloc go/analysis.Analyzer.
var Analyzer = NewAnalyzer(Config{})

// NewAnalyzer returns a configured r4alloc go/analysis.Analyzer.
func NewAnalyzer(cfg Config) *analysis.Analyzer {
	allowed := cfg.AllowedRelPaths
	if allowed == nil {
		allowed = DefaultAllowedRelPaths
	}
	return &analysis.Analyzer{
		Name: "r4alloc",
		Doc:  "enforces Gusset R4 allocator symmetry (forbids C.free and preamble free()/realloc(..., 0))",
		Run: func(pass *analysis.Pass) (any, error) {
			run(pass, cfg.RootDir, allowed)
			return nil, nil
		},
	}
}

func run(pass *analysis.Pass, rootDir string, allowed map[string]bool) {
	for _, file := range cgosrc.OriginalFiles(pass) {
		filename := pass.Fset.Position(file.Pos()).Filename
		if isAllowed(filename, rootDir, allowed) {
			continue
		}

		// 1. Go AST check: any selector reference to C.free (call or function value).
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
				pass.Reportf(sel.Pos(), "R4: C.free on Rust-owned memory; use gusset_buf_free / Buffer.Free")
			}
			return true
		})

		// 2. C-token lexer check over every import "C" preamble.
		for _, finding := range clex.ScanPreambleR4(file) {
			pass.Reportf(finding.Pos, "%s", finding.Message)
		}
	}
}

func isAllowed(filename, rootDir string, allowed map[string]bool) bool {
	if len(allowed) == 0 || filename == "" {
		return false
	}
	if rootDir != "" {
		if rel, err := filepath.Rel(rootDir, filename); err == nil {
			if allowed[filepath.Clean(rel)] {
				return true
			}
		}
	}
	clean := filepath.Clean(filename)
	for rel := range allowed {
		if clean == rel || hasPathSuffix(clean, rel) {
			return true
		}
	}
	return false
}

func hasPathSuffix(path, suffix string) bool {
	if len(path) <= len(suffix) {
		return false
	}
	sep := string(filepath.Separator)
	return path[len(path)-len(suffix)-len(sep):] == sep+suffix
}
