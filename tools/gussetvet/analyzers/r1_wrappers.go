package analyzers

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"

	"golang.org/x/tools/go/analysis"
)

// NewR1Analyzer returns an analyzer enforcing Gusset rule R1:
// when an exports.txt list is present in a cgo-importing package (or supplied
// via -exports), every listed export must have a Go C.<name> wrapper.
func NewR1Analyzer(cfg Config) *analysis.Analyzer {
	exportsFlag := cfg.ExportsFile
	a := &analysis.Analyzer{
		Name: "gussetr1",
		Doc:  "enforces Gusset R1: every export in exports.txt has a Go C.<name> wrapper",
		Run: func(pass *analysis.Pass) (any, error) {
			return runR1(pass, exportsFlag)
		},
	}
	a.Flags.StringVar(&exportsFlag, "exports", cfg.ExportsFile, "optional path to exports.txt; defaults to <pkgdir>/exports.txt when present")
	return a
}

func runR1(pass *analysis.Pass, exportsFile string) (any, error) {
	files, _, err := originalSourceFiles(pass)
	if err != nil {
		return nil, err
	}

	var pkgDir string
	var reportPos token.Pos
	hasCgo := false
	for _, sf := range files {
		if sf.isTest {
			continue
		}
		if pkgDir == "" && sf.filename != "" {
			pkgDir = filepath.Dir(sf.filename)
			reportPos = sf.file.Package
		}
		if !isCgoProbeFile(sf.filename) && importsC(sf.file) {
			hasCgo = true
		}
	}

	var exports []string
	if exportsFile != "" {
		exports, err = readExportsFile(exportsFile)
		if err != nil {
			return nil, fmt.Errorf("read -exports %s: %w", exportsFile, err)
		}
		if len(exports) == 0 {
			return nil, fmt.Errorf("no exports listed in %s", exportsFile)
		}
	} else {
		if !hasCgo || pkgDir == "" {
			return nil, nil
		}
		defaultPath := filepath.Join(pkgDir, "exports.txt")
		exports, err = readExportsFile(defaultPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", defaultPath, err)
		}
		if len(exports) == 0 {
			return nil, nil
		}
	}

	used := make(map[string]bool)
	for _, sf := range files {
		if sf.isTest {
			continue
		}
		ast.Inspect(sf.file, func(n ast.Node) bool {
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

	for _, fn := range exports {
		if !used[fn] {
			pass.Reportf(reportPos, "R1: export %s has no Go wrapper (no C.%s reference)", fn, fn)
		}
	}
	return nil, nil
}
