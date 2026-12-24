package analyzers

import (
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var r1ExportsFlag string

// R1Analyzer enforces Gusset Rule R1: every exported Rust symbol listed in
// exports.txt has at least one Go C.<export> wrapper reference in the FFI package.
var R1Analyzer = &analysis.Analyzer{
	Name: "gussetr1",
	Doc:  "enforces Gusset R1: every export in exports.txt has a Go C.<export> wrapper",
	Run:  runR1,
}

func init() {
	R1Analyzer.Flags.StringVar(&r1ExportsFlag, "exports", "", "path to exports.txt listing exported C symbols")
}

func runR1(pass *analysis.Pass) (any, error) {
	info, err := InspectCgo(pass)
	if err != nil {
		return nil, err
	}

	cfgMu.RLock()
	targetDir := r1TargetDir
	fileCfg := exportsFileCfg
	symsCfg := explicitSyms
	cfgMu.RUnlock()

	// External _test packages never own the FFI wrapper declarations.
	if pass.Pkg != nil && strings.HasSuffix(pass.Pkg.Name(), "_test") {
		return nil, nil
	}

	// Determine whether this package is an FFI target for R1 wrapper coverage.
	shouldCheck := false
	if targetDir != "" {
		absPkg, err := filepath.Abs(info.PkgDir)
		if err == nil && filepath.Clean(absPkg) == filepath.Clean(targetDir) {
			shouldCheck = true
		}
	} else if r1ExportsFlag != "" || fileCfg != "" || len(symsCfg) > 0 {
		// Explicit export list configured: check any cgo package.
		if info.SawCgo || len(info.GoCRefs) > 0 {
			shouldCheck = true
		}
	} else if info.PkgDir != "" && info.SawCgo {
		// Default mode (e.g. `go vet -vettool=gussetvet ./...`): check cgo packages
		// that own an exports.txt file.
		if _, err := os.Stat(filepath.Join(info.PkgDir, "exports.txt")); err == nil {
			shouldCheck = true
		}
	}
	if !shouldCheck {
		return nil, nil
	}

	_, exports, err := resolveExports(r1ExportsFlag, info.PkgDir)
	if err != nil {
		return nil, err
	}

	used := make(map[string]bool, len(info.GoCRefs))
	for _, ref := range info.GoCRefs {
		used[ref.Name] = true
	}

	reportPos := token.NoPos
	if len(info.OrigFiles) > 0 {
		reportPos = info.PosForFileLine(pass, info.OrigFiles[0], 1, 1)
	} else if len(pass.Files) > 0 {
		reportPos = pass.Files[0].Package
	}

	for _, fn := range exports {
		if !used[fn] {
			pass.Reportf(reportPos, "R1: export %s has no Go wrapper (no C.%s reference)", fn, fn)
		}
	}
	return nil, nil
}
