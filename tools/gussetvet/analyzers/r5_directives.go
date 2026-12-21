package analyzers

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// NewR5Analyzer returns an analyzer enforcing Gusset rule R5:
//   - Every referenced C function in a cgo package carries both
//     `#cgo noescape <fn>` and `#cgo nocallback <fn>` in a package preamble.
//   - No Go file defines a `//export` callback callable from C.
func NewR5Analyzer(cfg Config) *analysis.Analyzer {
	exportsFlag := cfg.ExportsFile
	checkDirectives := true
	a := &analysis.Analyzer{
		Name: "gussetr5",
		Doc:  "enforces Gusset R5: every cgo function carries #cgo noescape and #cgo nocallback, and no //export callbacks exist",
		Run: func(pass *analysis.Pass) (any, error) {
			return runR5(pass, exportsFlag, checkDirectives)
		},
	}
	a.Flags.StringVar(&exportsFlag, "exports", cfg.ExportsFile, "optional path to exports.txt; when empty, cgo functions are auto-discovered")
	a.Flags.BoolVar(&checkDirectives, "directives", true, "check #cgo noescape/nocallback directives (false checks //export callbacks only)")
	return a
}

func runR5(pass *analysis.Pass, exportsFile string, checkDirectives bool) (any, error) {
	files, cgoFuncs, err := originalSourceFiles(pass)
	if err != nil {
		return nil, err
	}

	// 1. No //export callbacks anywhere in the package.
	for _, sf := range files {
		for _, cg := range sf.file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					pass.Reportf(c.Pos(), "R5: //export makes Go callable from C; Gusset exports must never call back into Go")
				}
			}
		}
	}

	if !checkDirectives {
		return nil, nil
	}

	// 2. Collect package-wide #cgo directives and preamble-declared functions.
	explicitExports := make(map[string]bool)
	if exportsFile != "" {
		list, err := readExportsFile(exportsFile)
		if err != nil {
			return nil, fmt.Errorf("read -exports %s: %w", exportsFile, err)
		}
		for _, s := range list {
			explicitExports[s] = true
		}
	}

	packageDirectives := make(map[string]bool)
	declaredFuncs := make(map[string]bool)
	hasCgoImport := false
	for _, sf := range files {
		if sf.isTest || isCgoProbeFile(sf.filename) {
			continue
		}
		if !importsC(sf.file) {
			continue
		}
		hasCgoImport = true
		for _, line := range preambleLines(sf.file) {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
			}
		}
		for fn := range preambleDeclaredFuncs(sf.file) {
			declaredFuncs[fn] = true
		}
	}
	if !hasCgoImport {
		return nil, nil
	}

	// 3. For every non-test cgo file, auto-discover referenced C functions and
	// verify both #cgo noescape and #cgo nocallback exist package-wide.
	for _, sf := range files {
		if sf.isTest || isCgoProbeFile(sf.filename) || !importsC(sf.file) {
			continue
		}
		type ref struct {
			name string
			pos  token.Pos
		}
		var refs []ref
		seen := make(map[string]bool)
		addRef := func(name string, pos token.Pos) {
			if seen[name] || isCTypeOrBuiltin(name) || isLibcAllocHelper(name) {
				return
			}
			seen[name] = true
			refs = append(refs, ref{name: name, pos: pos})
		}

		// Record call-site C.<name>(...) expressions (for auto-discovery when
		// pass.Files were not cgo-preprocessed, e.g. analysistest).
		callFuns := make(map[*ast.SelectorExpr]bool)
		ast.Inspect(sf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" {
				return true
			}
			if pass.TypesInfo != nil {
				if tv, ok := pass.TypesInfo.Types[sel]; ok && tv.IsType() {
					return true
				}
			}
			callFuns[sel] = true
			return true
		})

		ast.Inspect(sf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" {
				return true
			}
			name := sel.Sel.Name
			switch {
			case explicitExports[name]:
				addRef(name, sel.Pos())
			case len(cgoFuncs) > 0:
				if cgoFuncs[name] {
					addRef(name, sel.Pos())
				}
			case declaredFuncs[name] || callFuns[sel]:
				addRef(name, sel.Pos())
			}
			return true
		})

		for _, r := range refs {
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, r.name)
				if !packageDirectives[want] {
					pass.Reportf(r.pos, "R5: missing '%s'", want)
				}
			}
		}
	}

	return nil, nil
}
