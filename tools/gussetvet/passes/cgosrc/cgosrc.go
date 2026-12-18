// Package cgosrc recovers the original Go ASTs from an analysis.Pass when
// cmd/cgo preprocessing has replaced them with generated *_cgo_gotypes.go and
// *.cgo1.go files (as happens under analysistest and go vet).
//
// When the pass already holds original un-preprocessed ASTs (as in gussetvet's
// syntax-and-imports go/packages loader), OriginalFiles returns pass.Files
// directly with no extra disk I/O.
package cgosrc

import (
	"go/ast"
	"go/parser"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// OriginalFiles returns the original Go source ASTs for pass, preserving
// `import "C"` preambles and `C.<name>` selectors even when the analysis driver
// ran cmd/cgo before invoking the analyzer.
func OriginalFiles(pass *analysis.Pass) []*ast.File {
	if !hasCgoPreprocessedFiles(pass) {
		return pass.Files
	}

	seen := make(map[string]bool)
	var paths []string
	addPath := func(p string) {
		if p == "" || !strings.HasSuffix(p, ".go") {
			return
		}
		base := filepath.Base(p)
		if base == "_cgo_gotypes.go" || base == "_cgo_import.go" || strings.HasSuffix(base, ".cgo1.go") {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		if _, err := os.Stat(clean); err != nil {
			return
		}
		seen[clean] = true
		paths = append(paths, clean)
	}

	for _, f := range pass.Files {
		// Check both the logical filename (after //line directives) and the raw filename.
		addPath(pass.Fset.Position(f.Pos()).Filename)
		addPath(pass.Fset.PositionFor(f.Pos(), false).Filename)
		for _, d := range f.Decls {
			addPath(pass.Fset.Position(d.Pos()).Filename)
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				addPath(pass.Fset.Position(c.Pos()).Filename)
			}
		}
	}

	if len(paths) == 0 {
		return pass.Files
	}

	sort.Strings(paths)
	files := make([]*ast.File, 0, len(paths))
	for _, p := range paths {
		parsed, err := parser.ParseFile(pass.Fset, p, nil, parser.ParseComments)
		if err != nil {
			continue
		}
		files = append(files, parsed)
	}
	if len(files) == 0 {
		return pass.Files
	}
	return files
}

func hasCgoPreprocessedFiles(pass *analysis.Pass) bool {
	for _, f := range pass.Files {
		raw := pass.Fset.PositionFor(f.Pos(), false).Filename
		logical := pass.Fset.Position(f.Pos()).Filename
		if raw != logical {
			return true
		}
		base := filepath.Base(raw)
		if base == "_cgo_gotypes.go" || strings.HasSuffix(base, ".cgo1.go") {
			return true
		}
		// In Go's build cache, cgo-processed files have hashed "-d" filenames
		// without a ".go" extension.
		if raw != "" && !strings.HasSuffix(raw, ".go") {
			return true
		}
	}
	return false
}
