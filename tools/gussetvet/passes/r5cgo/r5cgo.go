// Package r5cgo implements the Gusset R5 cgo boundary go/analysis pass.
//
// R5 enforces two invariants across every package importing "C":
//  1. No Go function is exported to C via `//export `.
//  2. Every C function call carries both `#cgo noescape <fn>` and
//     `#cgo nocallback <fn>` in the package's cgo preamble, and inside
//     targetDir any unlisted `C.<fn>` call (absent from exports.txt) is rejected.
package r5cgo

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/clex"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/cgosrc"
)

// DefaultAllowedDirectiveRelPaths lists files deliberately omitting R5
// `#cgo noescape`/`nocallback` directives:
//   - tests/cgoprobe/{probe,crossfree}.go: deliberate cgocheck2 and ASan probes
//   - bench/seed/esc/esc.go: deliberate escape-analysis benchmark comparing
//     a plain C call (`take`) against a `#cgo noescape` call (`take_ne`)
var DefaultAllowedDirectiveRelPaths = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
	filepath.Join("bench", "seed", "esc", "esc.go"):    true,
}

// Config configures the r5cgo analyzer.
type Config struct {
	// RootDir is the repository/module root used for relative-path allowlist matching.
	RootDir string
	// TargetDir is the absolute path of the primary FFI shim directory (e.g.
	// internal/ffi). When a package resides in TargetDir:
	//   - at least one `#cgo` directive must exist in a preamble
	//   - every C function call must appear in Exports (if Exports is non-empty)
	TargetDir string
	// Exports is the set of allowed C export names for TargetDir.
	Exports map[string]bool
	// AllowedDirectiveRelPaths lists module-relative paths exempt from `#cgo`
	// directive checks (they are still checked for `//export` callbacks).
	// When nil, DefaultAllowedDirectiveRelPaths is used.
	AllowedDirectiveRelPaths map[string]bool
	// SkipCallbacks disables the `//export` scan when true.
	SkipCallbacks bool
	// SkipDirectives disables the `#cgo noescape`/`nocallback` check when true.
	SkipDirectives bool
}

// Analyzer is the default r5cgo go/analysis.Analyzer.
var Analyzer = NewAnalyzer(Config{})

// NewAnalyzer returns a configured r5cgo go/analysis.Analyzer.
func NewAnalyzer(cfg Config) *analysis.Analyzer {
	allowed := cfg.AllowedDirectiveRelPaths
	if allowed == nil {
		allowed = DefaultAllowedDirectiveRelPaths
	}
	return &analysis.Analyzer{
		Name: "r5cgo",
		Doc:  "enforces Gusset R5 (#cgo noescape/nocallback on C calls, unlisted targetDir calls, and no //export callbacks)",
		Run: func(pass *analysis.Pass) (any, error) {
			return nil, run(pass, cfg, allowed)
		},
	}
}

func run(pass *analysis.Pass, cfg Config, allowed map[string]bool) error {
	files := cgosrc.OriginalFiles(pass)

	// 1. //export callback ban across every file in the package.
	if !cfg.SkipCallbacks {
		for _, file := range files {
			for _, cg := range file.Comments {
				for _, c := range cg.List {
					if strings.HasPrefix(c.Text, "//export ") {
						pass.Reportf(c.Pos(), "R5: //export makes Go callable from C; Gusset exports must never call back into Go")
					}
				}
			}
		}
	}

	if cfg.SkipDirectives {
		return nil
	}

	inTarget := isTargetPackage(pass, files, cfg.TargetDir)

	// 2. Collect all #cgo directives and C typedefs across all files in the package
	// (cmd/cgo merges #cgo lines across the entire package).
	packageDirectives := make(map[string]bool)
	typedefs := make(map[string]bool)
	importsC := false
	sawCgoDirective := false

	for _, file := range files {
		if fileImportsC(file) {
			importsC = true
		}
		for _, d := range clex.ExtractDirectives(file) {
			packageDirectives[d.Text] = true
			sawCgoDirective = true
		}
		for td := range clex.ExtractTypedefs(file) {
			typedefs[td] = true
		}
	}

	if inTarget && !sawCgoDirective {
		dir := cfg.TargetDir
		if dir == "" && len(files) > 0 {
			dir = filepath.Dir(pass.Fset.Position(files[0].Pos()).Filename)
		}
		return fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}

	if !importsC {
		return nil
	}

	// 3. Check every C function call in every non-allowlisted file of the package.
	for _, file := range files {
		filename := pass.Fset.Position(file.Pos()).Filename
		if isAllowed(filename, cfg.RootDir, allowed) {
			continue
		}

		refs := collectCFunctionRefs(pass, file, typedefs, inTarget, cfg.Exports)
		for _, ref := range refs {
			if inTarget && len(cfg.Exports) > 0 && !cfg.Exports[ref.name] {
				pass.Reportf(ref.pos.Pos(), "R5: unlisted C call C.%s (not in exports.txt)", ref.name)
			}
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, ref.name)
				if !packageDirectives[want] {
					pass.Reportf(ref.pos.Pos(), "missing '%s'", want)
				}
			}
		}
	}

	return nil
}

type cFuncRef struct {
	name string
	pos  ast.Node
}

// collectCFunctionRefs finds every unique C function call `C.<fn>(...)` in file,
// distinguishing C function calls from C type conversions (`C.uint32_t(x)`,
// `C.size_t(n)`, `C.MyTypedef(x)`), cgo built-in helpers (`C.GoString`, etc.),
// and non-call constants/variables (`C.FFI_OK`).
//
// Inside targetDir (or when exports are configured), non-call references to
// listed exports (e.g. `fn := C.gusset_cancel`) are also included so function-
// value aliases cannot evade directive checks.
func collectCFunctionRefs(pass *analysis.Pass, file *ast.File, typedefs map[string]bool, inTarget bool, exports map[string]bool) []cFuncRef {
	var refs []cFuncRef
	seen := make(map[string]bool)

	add := func(name string, node ast.Node) {
		if seen[name] {
			return
		}
		seen[name] = true
		refs = append(refs, cFuncRef{name: name, pos: node})
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" {
				return true
			}
			name := sel.Sel.Name
			if isCTypeOrBuiltin(pass, sel, name, typedefs) {
				return true
			}
			add(name, sel)
		case *ast.SelectorExpr:
			if !inTarget || len(exports) == 0 {
				return true
			}
			pkg, ok := node.X.(*ast.Ident)
			if !ok || pkg.Name != "C" {
				return true
			}
			if exports[node.Sel.Name] {
				add(node.Sel.Name, node)
			}
		}
		return true
	})

	return refs
}

// isCTypeOrBuiltin returns true when `C.<name>` in a call position `C.<name>(x)`
// is a C type conversion or a Go/cgo built-in helper rather than a C function call.
func isCTypeOrBuiltin(pass *analysis.Pass, sel *ast.SelectorExpr, name string, typedefs map[string]bool) bool {
	// 1. When full type information is available, ask the type checker directly.
	if pass.TypesInfo != nil {
		if tv, ok := pass.TypesInfo.Types[sel]; ok && tv.IsType() {
			return true
		}
	}

	// 2. cgo built-in helper functions (Go-side runtime helpers, not user C exports).
	switch name {
	case "CString", "CBytes", "GoString", "GoStringN", "GoBytes":
		return true
	}

	// 3. Standard C scalar/typedef names and cgo struct_/union_/enum_ prefixes.
	if cBuiltinTypes[name] || typedefs[name] {
		return true
	}
	if strings.HasPrefix(name, "struct_") || strings.HasPrefix(name, "union_") || strings.HasPrefix(name, "enum_") {
		return true
	}
	// Conventional C POSIX/stdint typedef suffix `_t` (e.g. uint32_t, size_t, pid_t, off_t).
	if strings.HasSuffix(name, "_t") {
		return true
	}
	return false
}

// cBuiltinTypes lists standard C primitive and common typedef names that appear
// in cgo type conversions like `C.int(x)` or `C.ulong(x)`.
var cBuiltinTypes = map[string]bool{
	"char": true, "schar": true, "uchar": true,
	"short": true, "ushort": true,
	"int": true, "uint": true,
	"long": true, "ulong": true,
	"longlong": true, "ulonglong": true,
	"float": true, "double": true,
	"complexfloat": true, "complexdouble": true,
	"void": true, "bool": true, "_Bool": true,
	"size_t": true, "ssize_t": true, "ptrdiff_t": true,
	"intptr_t": true, "uintptr_t": true,
	"int8_t": true, "uint8_t": true,
	"int16_t": true, "uint16_t": true,
	"int32_t": true, "uint32_t": true,
	"int64_t": true, "uint64_t": true,
	"wchar_t": true, "char16_t": true, "char32_t": true,
}

func fileImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

func isTargetPackage(pass *analysis.Pass, files []*ast.File, targetDir string) bool {
	if targetDir == "" {
		return false
	}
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
