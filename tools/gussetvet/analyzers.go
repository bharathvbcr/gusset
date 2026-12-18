package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var allAnalyzers = []*analysis.Analyzer{
	r1Analyzer,
	r4Analyzer,
	r5Analyzer,
}

var r1Analyzer = &analysis.Analyzer{
	Name: "gussetr1",
	Doc:  "checks R1: every Rust export in exports.txt has a Go wrapper (C.<export> reference)",
	Run:  runR1Analysis,
}

var r4Analyzer = &analysis.Analyzer{
	Name: "gussetr4",
	Doc:  "checks R4: no C.free or cgo preamble free() on Rust-owned memory outside crossFreeAllowed",
	Run:  runR4Analysis,
}

var r5Analyzer = &analysis.Analyzer{
	Name: "gussetr5",
	Doc:  "checks R5: every referenced Rust export carries #cgo noescape and #cgo nocallback, and no //export callbacks",
	Run:  runR5Analysis,
}

type origFile struct {
	path string
	ast  *ast.File
}

// recoverOriginalFiles resolves the original .go source files for pass and
// parses them into pass.Fset with comments preserved.
//
// Under `go vet -vettool`, cmd/go preprocesses cgo files into $WORK/*.cgo1.go
// and _cgo_gotypes.go, stripping `#cgo` directives, C preambles, `C.<sym>`
// selectors, and `//export` comments. The preprocessed files retain `//line`
// directives pointing at the original source files; parsing those originals
// into pass.Fset lets R1, R4, and R5 inspect the real cgo preambles and report
// diagnostics at the exact original file:line positions.
func recoverOriginalFiles(pass *analysis.Pass) ([]origFile, error) {
	seen := make(map[string]bool)
	var paths []string

	for _, f := range pass.Files {
		rawName := pass.Fset.PositionFor(f.Package, false).Filename
		if rawName == "" {
			continue
		}
		base := filepath.Base(rawName)
		if strings.HasPrefix(base, "_cgo_") || base == "_testmain.go" {
			continue
		}

		if strings.HasSuffix(rawName, ".cgo1.go") {
			adjName := pass.Fset.Position(f.Package).Filename
			if adjName != "" && adjName != rawName {
				if !seen[adjName] {
					seen[adjName] = true
					paths = append(paths, adjName)
				}
				continue
			}
			for _, target := range cgoLineTargets(rawName) {
				if !seen[target] {
					seen[target] = true
					paths = append(paths, target)
				}
			}
			continue
		}

		if !seen[rawName] {
			seen[rawName] = true
			paths = append(paths, rawName)
		}
	}

	return parseOriginalFiles(pass.Fset, paths)
}

func parseOriginalFiles(fset *token.FileSet, paths []string) ([]origFile, error) {
	out := make([]origFile, 0, len(paths))
	for _, p := range paths {
		parsed, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		out = append(out, origFile{path: p, ast: parsed})
	}
	return out, nil
}

// cgoLineTargets extracts original .go file paths referenced by `//line`
// directives in a cgo-preprocessed `.cgo1.go` file.
func cgoLineTargets(cgo1File string) []string {
	data, err := os.ReadFile(cgo1File)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var targets []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "//line ") {
			continue
		}
		target := strings.TrimPrefix(line, "//line ")
		if colon := strings.LastIndexByte(target, ':'); colon != -1 {
			// Handle //line file:line:col by stripping trailing :num segments.
			prefix := target[:colon]
			if colon2 := strings.LastIndexByte(prefix, ':'); colon2 != -1 && isDigits(prefix[colon2+1:]) {
				target = prefix[:colon2]
			} else if isDigits(target[colon+1:]) {
				target = prefix
			}
		}
		target = strings.TrimSpace(target)
		if target == "" || !strings.HasSuffix(target, ".go") || seen[target] {
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	return targets
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func importsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

func isCrossFreeAllowed(filePath string) bool {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	root, err := moduleRoot(filepath.Dir(abs))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return crossFreeAllowed[rel]
}

// discoverPackageExports locates exports.txt for a cgo package.
//
// Only packages whose compiled non-test files import "C" are checked against
// exports.txt: a package such as examples/uniffi_bindgen_go carries an
// exports.txt for its tagged cgo shim (-tags gusset_uniffi_engine) while
// compiling as pure Go under default build tags.
func discoverPackageExports(files []origFile) (nonTest []origFile, exports []string, hasExports bool, err error) {
	var pkgDir string
	hasCgo := false
	for _, of := range files {
		if strings.HasSuffix(of.path, "_test.go") {
			continue
		}
		nonTest = append(nonTest, of)
		if pkgDir == "" {
			pkgDir = filepath.Dir(of.path)
		}
		if importsC(of.ast) {
			hasCgo = true
		}
	}
	if !hasCgo || pkgDir == "" {
		return nonTest, nil, false, nil
	}
	exportsPath := filepath.Join(pkgDir, "exports.txt")
	if _, statErr := os.Stat(exportsPath); os.IsNotExist(statErr) {
		return nonTest, nil, false, nil
	}
	exports, err = readExports(exportsPath)
	if err != nil {
		return nonTest, nil, true, err
	}
	return nonTest, exports, true, nil
}

type diagFinding struct {
	pos token.Pos
	msg string
}

func collectR1Findings(files []origFile) ([]diagFinding, error) {
	nonTest, exports, hasExports, err := discoverPackageExports(files)
	if err != nil {
		return nil, err
	}
	if !hasExports || len(nonTest) == 0 {
		return nil, nil
	}
	used := make(map[string]bool)
	for _, of := range nonTest {
		ast.Inspect(of.ast, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" {
					used[sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	var findings []diagFinding
	anchorPos := nonTest[0].ast.Package
	for _, fn := range exports {
		if !used[fn] {
			findings = append(findings, diagFinding{
				pos: anchorPos,
				msg: fmt.Sprintf("R1: export %s has no Go wrapper (no C.%s reference)", fn, fn),
			})
		}
	}
	return findings, nil
}

func collectR4Findings(files []origFile) []diagFinding {
	var findings []diagFinding
	for _, of := range files {
		if isCrossFreeAllowed(of.path) {
			continue
		}
		ast.Inspect(of.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
				findings = append(findings, diagFinding{
					pos: sel.Pos(),
					msg: "R4: C.free on Rust-owned memory; use gusset_buf_free / Buffer.Free",
				})
			}
			return true
		})
		for _, line := range preambleLines(of.ast) {
			if preambleFree.MatchString(line.text) {
				findings = append(findings, diagFinding{
					pos: line.pos,
					msg: "R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
				})
			}
		}
	}
	return findings
}

func collectR5Findings(files []origFile) ([]diagFinding, error) {
	var findings []diagFinding

	// Callback scan across all files (including _test.go).
	for _, of := range files {
		for _, cg := range of.ast.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					findings = append(findings, diagFinding{
						pos: c.Pos(),
						msg: "R5: //export makes Go callable from C; Gusset exports must never call back into Go",
					})
				}
			}
		}
	}

	// Directive scan for cgo packages with exports.txt.
	nonTest, exports, hasExports, err := discoverPackageExports(files)
	if err != nil {
		return findings, err
	}
	if !hasExports || len(nonTest) == 0 {
		return findings, nil
	}

	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		exportSet[fn] = true
	}

	type exportRef struct {
		name string
		pos  token.Pos
	}
	type fileRefs struct {
		refs []exportRef
	}

	packageDirectives := make(map[string]bool)
	var allRefs []fileRefs
	for _, of := range nonTest {
		for _, line := range preambleLines(of.ast) {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
			}
		}
		var refs []exportRef
		seen := make(map[string]bool)
		ast.Inspect(of.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" || !exportSet[sel.Sel.Name] || seen[sel.Sel.Name] {
				return true
			}
			seen[sel.Sel.Name] = true
			refs = append(refs, exportRef{name: sel.Sel.Name, pos: sel.Pos()})
			return true
		})
		allRefs = append(allRefs, fileRefs{refs: refs})
	}

	for _, fr := range allRefs {
		for _, ref := range fr.refs {
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, ref.name)
				if !packageDirectives[want] {
					findings = append(findings, diagFinding{
						pos: ref.pos,
						msg: fmt.Sprintf("R5: missing '%s'", want),
					})
				}
			}
		}
	}
	return findings, nil
}

func runR1Analysis(pass *analysis.Pass) (any, error) {
	files, err := recoverOriginalFiles(pass)
	if err != nil {
		return nil, err
	}
	findings, err := collectR1Findings(files)
	if err != nil {
		return nil, err
	}
	for _, f := range findings {
		pass.Reportf(f.pos, "%s", f.msg)
	}
	return nil, nil
}

func runR4Analysis(pass *analysis.Pass) (any, error) {
	files, err := recoverOriginalFiles(pass)
	if err != nil {
		return nil, err
	}
	for _, f := range collectR4Findings(files) {
		pass.Reportf(f.pos, "%s", f.msg)
	}
	return nil, nil
}

func runR5Analysis(pass *analysis.Pass) (any, error) {
	files, err := recoverOriginalFiles(pass)
	if err != nil {
		return nil, err
	}
	findings, err := collectR5Findings(files)
	if err != nil {
		return nil, err
	}
	for _, f := range findings {
		pass.Reportf(f.pos, "%s", f.msg)
	}
	return nil, nil
}

// checkOriginalFiles runs the R1, R4, and R5 checks directly on original Go
// source files and returns formatted `file:line: message` diagnostics.
func checkOriginalFiles(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	fset := token.NewFileSet()
	files, err := parseOriginalFiles(fset, paths)
	if err != nil {
		return nil, err
	}

	var all []diagFinding
	r1, err := collectR1Findings(files)
	if err != nil {
		return nil, err
	}
	all = append(all, r1...)
	all = append(all, collectR4Findings(files)...)
	r5, err := collectR5Findings(files)
	if err != nil {
		return nil, err
	}
	all = append(all, r5...)

	out := make([]string, 0, len(all))
	for _, f := range all {
		pos := fset.Position(f.pos)
		out = append(out, fmt.Sprintf("%s:%d: %s", pos.Filename, pos.Line, f.msg))
	}
	return out, nil
}
