// Package r1wrapper implements the Gusset R1 export-wrapper go/analysis pass.
//
// R1 requires that every Rust export listed in exports.txt has a Go wrapper
// referencing `C.<export>` in the compiled files of targetDir.
package r1wrapper

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/cgosrc"
)

// Config configures the r1wrapper analyzer.
type Config struct {
	// TargetDir is the directory of the FFI shim package to verify. When empty,
	// any analyzed package is checked against Exports.
	TargetDir string
	// Exports is the ordered list of C export names that must be wrapped.
	Exports []string
}

// Analyzer is the default r1wrapper go/analysis.Analyzer.
var Analyzer = NewAnalyzer(Config{})

// NewAnalyzer returns a configured r1wrapper go/analysis.Analyzer.
func NewAnalyzer(cfg Config) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: "r1wrapper",
		Doc:  "enforces Gusset R1 (every listed Rust export has a Go wrapper in targetDir)",
		Run: func(pass *analysis.Pass) (any, error) {
			run(pass, cfg)
			return nil, nil
		},
	}
}

func run(pass *analysis.Pass, cfg Config) {
	files := cgosrc.OriginalFiles(pass)
	if len(cfg.Exports) == 0 || len(files) == 0 {
		return
	}
	if cfg.TargetDir != "" && !isTargetPackage(pass, files, cfg.TargetDir) {
		return
	}

	used := make(map[string]bool)
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" {
				used[sel.Sel.Name] = true
			}
			return true
		})
	}

	reportPos := files[0].Package
	if reportPos == token.NoPos {
		reportPos = files[0].Pos()
	}

	for _, fn := range cfg.Exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		if !used[fn] {
			pass.Reportf(reportPos, "R1: export %s has no Go wrapper (no C.%s reference)", fn, fn)
		}
	}
}

func isTargetPackage(pass *analysis.Pass, files []*ast.File, targetDir string) bool {
	wantAbs, err := filepath.Abs(targetDir)
	if err != nil {
		wantAbs = filepath.Clean(targetDir)
	}
	if eval, err := filepath.EvalSymlinks(wantAbs); err == nil {
		wantAbs = eval
	}
	for _, file := range files {
		fn := pass.Fset.Position(file.Pos()).Filename
		if fn == "" {
			continue
		}
		dir, err := filepath.Abs(filepath.Dir(fn))
		if err != nil {
			dir = filepath.Clean(filepath.Dir(fn))
		}
		if eval, err := filepath.EvalSymlinks(dir); err == nil {
			dir = eval
		}
		if dir == wantAbs {
			return true
		}
	}
	return false
}
