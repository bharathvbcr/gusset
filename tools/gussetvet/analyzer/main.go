// Command gussetvet-analyzer exposes Gusset's R1, R4, and R5 boundary checks as
// a golang.org/x/tools/go/analysis analyzer binary compatible with
// `go vet -vettool=<path>` (Go 1.26+) and Go 1.28 `GOEXPERIMENT=vetfiles`
// (`go.vet`).
package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/vetcheck"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/singlechecker"
)

var exportsFlag string

// Analyzer checks Gusset boundary rules R1 (wrappers for all exports), R4 (no
// C.free or preamble free() on Rust memory), and R5 (noescape/nocallback
// directives on #cgo preambles and Go 1.28 //cgo:func pragmas; no //export
// callbacks).
var Analyzer = &analysis.Analyzer{
	Name: "gussetvet",
	Doc:  "enforce Gusset FFI boundary rules R1 (wrappers), R4 (allocator symmetry), and R5 (noescape/nocallback, no //export)",
	Run:  run,
}

func init() {
	Analyzer.Flags.StringVar(&exportsFlag, "exports", "", "path to exported C symbol list (defaults to <pkgdir>/exports.txt when present)")
}

func main() {
	singlechecker.Main(Analyzer)
}

type sourceFile struct {
	origPath string
	isRaw    bool
	astFile  *ast.File
}

func run(pass *analysis.Pass) (any, error) {
	if len(pass.Files) == 0 {
		return nil, nil
	}

	sources := collectSourceFiles(pass)
	if len(sources) == 0 {
		return nil, nil
	}

	// Map original file path -> sourceFile for anchoring diagnostics into pass.Fset.
	byPath := make(map[string]sourceFile, len(sources))
	var nonTestPaths []string
	var pkgDir string
	var defaultAnchor *ast.File

	for _, sf := range sources {
		if _, exists := byPath[sf.origPath]; !exists {
			byPath[sf.origPath] = sf
		}
		if !strings.HasSuffix(sf.origPath, "_test.go") {
			nonTestPaths = append(nonTestPaths, sf.origPath)
			if pkgDir == "" {
				pkgDir = filepath.Dir(sf.origPath)
				defaultAnchor = sf.astFile
			}
		}
	}
	if pkgDir == "" {
		pkgDir = filepath.Dir(sources[0].origPath)
		defaultAnchor = sources[0].astFile
	}

	modRoot, modErr := vetcheck.ModuleRoot(pkgDir)

	// R4 (allocator symmetry) and R5 (//export callbacks) run on every file in
	// the analyzed package, including _test.go files.
	parseFset := token.NewFileSet()
	for _, sf := range sources {
		parsed, err := parser.ParseFile(parseFset, sf.origPath, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.origPath, err)
		}
		rel := sf.origPath
		if modErr == nil {
			if r, rerr := filepath.Rel(modRoot, sf.origPath); rerr == nil {
				rel = r
			}
		}
		for _, v := range vetcheck.CheckFileAllocatorSymmetry(rel, parseFset, parsed) {
			reportAt(pass, sf, v.Line, v.Message)
		}
		for _, v := range vetcheck.CheckFileNoCallbacks(rel, parseFset, parsed) {
			reportAt(pass, sf, v.Line, v.Message)
		}
	}

	// R5 (directives) and R1 (wrappers) run on non-test package files when
	// -exports is specified or <pkgdir>/exports.txt exists.
	if len(nonTestPaths) == 0 {
		return nil, nil
	}

	exportsPath := exportsFlag
	explicitExports := exportsPath != ""
	if !explicitExports {
		candidate := filepath.Join(pkgDir, "exports.txt")
		if _, err := os.Stat(candidate); err == nil {
			exportsPath = candidate
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", candidate, err)
		}
	}
	if exportsPath == "" {
		return nil, nil
	}

	exports, err := vetcheck.ReadExports(exportsPath)
	if err != nil {
		return nil, err
	}

	dirViolations, err := vetcheck.CheckFilesDirectives(pkgDir, nonTestPaths, exports)
	if err != nil {
		return nil, fmt.Errorf("%w; R5 was not checked", err)
	}
	for _, v := range dirViolations {
		sf, ok := byPath[v.File]
		if !ok {
			sf = sourceFile{astFile: defaultAnchor}
		}
		reportAt(pass, sf, v.Line, v.Message)
	}

	wrapViolations, err := vetcheck.CheckFilesWrappers(pkgDir, nonTestPaths, exports)
	if err != nil {
		return nil, fmt.Errorf("R1 wrapper scan failed: %w", err)
	}
	for _, v := range wrapViolations {
		pass.Reportf(defaultAnchor.Package, "%s", v.Message)
	}

	return nil, nil
}

// collectSourceFiles resolves the real on-disk .go source files backing
// pass.Files. For cgo packages, go vet passes cgo-preprocessed .cgo1.go files
// whose //line directives map back to the original .go source files.
func collectSourceFiles(pass *analysis.Pass) []sourceFile {
	seen := make(map[string]bool)
	var out []sourceFile
	for _, f := range pass.Files {
		rawName := pass.Fset.PositionFor(f.Pos(), false).Filename
		adjName := adjustedFilename(pass.Fset, f)
		if adjName == "" || !strings.HasSuffix(adjName, ".go") {
			continue
		}
		// Skip synthetic cgo files (_cgo_gotypes.go, _cgo_import.go) that do not
		// correspond to user-authored .go files on disk.
		base := filepath.Base(adjName)
		if strings.HasPrefix(base, "_cgo_") {
			continue
		}
		if _, err := os.Stat(adjName); err != nil {
			continue
		}
		if seen[adjName] {
			continue
		}
		seen[adjName] = true
		out = append(out, sourceFile{
			origPath: adjName,
			isRaw:    rawName == adjName,
			astFile:  f,
		})
	}
	return out
}

func adjustedFilename(fset *token.FileSet, f *ast.File) string {
	// For cgo-generated .cgo1.go files, the //line directive appears right
	// before `package <name>`, so f.Package resolves to the original source file.
	if name := fset.PositionFor(f.Package, true).Filename; name != "" && !strings.HasPrefix(filepath.Base(name), "_cgo_") {
		return name
	}
	for _, d := range f.Decls {
		if name := fset.PositionFor(d.Pos(), true).Filename; name != "" && !strings.HasPrefix(filepath.Base(name), "_cgo_") {
			return name
		}
	}
	return fset.PositionFor(f.Pos(), true).Filename
}

func reportAt(pass *analysis.Pass, sf sourceFile, line int, msg string) {
	pos := sf.astFile.Package
	if sf.isRaw && line > 0 {
		if tf := pass.Fset.File(sf.astFile.Pos()); tf != nil && line <= tf.LineCount() {
			pos = tf.LineStart(line)
		}
	}
	pass.Reportf(pos, "%s", msg)
}
