// Package vetcheck implements the Gusset static boundary checks (R1, R4, R5)
// shared by the standalone gussetvet CLI and the go/analysis vettool driver.
//
// This package uses only the Go standard library so the root gusset module
// carries zero external dependencies.
package vetcheck

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Violation represents a single R1, R4, or R5 finding with optional source
// file and 1-based line information for go/analysis diagnostics.
type Violation struct {
	File    string
	Line    int
	Message string
}

// String formats the violation in the canonical gussetvet message shape.
func (v Violation) String() string {
	return v.Message
}

// BuildContext returns go/build's default context (GOOS, GOARCH, cgo, release
// tags) with tags added: the file set `go build -tags` would compile.
func BuildContext(tags []string) *build.Context {
	ctx := build.Default
	ctx.BuildTags = append(append([]string(nil), build.Default.BuildTags...), tags...)
	return &ctx
}

// PackageFiles returns the non-test .go files of dir that the build compiles
// into the package under ctx.
func PackageFiles(ctx *build.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := ctx.MatchFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("build constraints for %s: %w", filepath.Join(dir, name), err)
		}
		if match {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files, nil
}

// CheckDirectives enforces R5 on the cgo preambles and Go 1.28 //cgo:func
// pragmas of the package in dir selected by ctx.
func CheckDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := PackageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	vs, err := CheckFilesDirectives(dir, filenames, exports)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Message
	}
	return out, nil
}

// CheckFilesDirectives enforces R5 across an explicit list of Go source files
// belonging to one package. It scans both classic `#cgo` preambles attached to
// `import "C"` (and `C.<name>` references) and Go 1.28 `//cgo:func` pragmas
// (and `//cgo:noescape` / `//cgo:nocallback` directives).
func CheckFilesDirectives(dir string, filenames []string, exports []string) ([]Violation, error) {
	exportSet := make(map[string]bool)
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		exportSet[fn] = true
	}
	fset := token.NewFileSet()
	type refInfo struct {
		name string
		line int
	}
	type cgoFile struct {
		filename string
		refs     []refInfo
	}
	packageDirectives := make(map[string]bool)
	var files []cgoFile
	sawCgo := false
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		for _, line := range PreambleLines(file) {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.Text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
				sawCgo = true
			}
		}

		var refs []refInfo
		seen := make(map[string]bool)
		addRef := func(name string, pos token.Pos) {
			if !exportSet[name] || seen[name] {
				return
			}
			seen[name] = true
			refs = append(refs, refInfo{name: name, line: fset.Position(pos).Line})
		}

		// Classic C.<name> references.
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" {
				return true
			}
			addRef(sel.Sel.Name, sel.Pos())
			return true
		})

		// Go 1.28 //cgo:func pragmas and //cgo:noescape / //cgo:nocallback directives.
		bindings, dirs, hasPragma := parseCgoPragmas(file)
		if hasPragma {
			sawCgo = true
		}
		for d := range dirs {
			packageDirectives[d] = true
		}
		for _, b := range bindings {
			addRef(b.symbol, b.pos)
		}

		files = append(files, cgoFile{filename: filename, refs: refs})
	}
	if !sawCgo {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines or //cgo:func pragmas in %s", dir)
	}
	var violations []Violation
	for _, f := range files {
		for _, ref := range f.refs {
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, ref.name)
				if !packageDirectives[want] {
					violations = append(violations, Violation{
						File:    f.filename,
						Line:    ref.line,
						Message: fmt.Sprintf("%s: missing '%s'", f.filename, want),
					})
				}
			}
		}
	}
	return violations, nil
}

type cgoFuncBinding struct {
	symbol string
	pos    token.Pos
}

// parseCgoPragmas scans file.Comments for Go 1.28 //cgo:func pragmas and
// //cgo:noescape / //cgo:nocallback directives.
//
// Supported forms:
//   - `//cgo:func <symbol> [noescape] [nocallback]`
//   - `//cgo:noescape <symbol>` / `//cgo:nocallback <symbol>`
//   - `//cgo:noescape` / `//cgo:nocallback` in the same comment group as `//cgo:func <symbol>`
func parseCgoPragmas(file *ast.File) ([]cgoFuncBinding, map[string]bool, bool) {
	var bindings []cgoFuncBinding
	directives := make(map[string]bool)
	sawPragma := false

	for _, cg := range file.Comments {
		var groupSyms []string
		groupNoescape := false
		groupNocallback := false

		for _, c := range cg.List {
			text := c.Text
			if !strings.HasPrefix(text, "//cgo:") {
				continue
			}
			rest := strings.TrimPrefix(text, "//cgo:")
			switch {
			case hasDirectivePrefix(rest, "func"):
				fields := strings.Fields(strings.TrimPrefix(rest, "func"))
				if len(fields) == 0 {
					continue
				}
				sawPragma = true
				sym := fields[0]
				bindings = append(bindings, cgoFuncBinding{symbol: sym, pos: c.Pos()})
				groupSyms = append(groupSyms, sym)
				for _, opt := range fields[1:] {
					if opt == "noescape" {
						directives["#cgo noescape "+sym] = true
					} else if opt == "nocallback" {
						directives["#cgo nocallback "+sym] = true
					}
				}
			case rest == "noescape" || hasDirectivePrefix(rest, "noescape"):
				fields := strings.Fields(strings.TrimPrefix(rest, "noescape"))
				sawPragma = true
				if len(fields) == 0 {
					groupNoescape = true
				} else {
					for _, sym := range fields {
						directives["#cgo noescape "+sym] = true
					}
				}
			case rest == "nocallback" || hasDirectivePrefix(rest, "nocallback"):
				fields := strings.Fields(strings.TrimPrefix(rest, "nocallback"))
				sawPragma = true
				if len(fields) == 0 {
					groupNocallback = true
				} else {
					for _, sym := range fields {
						directives["#cgo nocallback "+sym] = true
					}
				}
			}
		}

		if groupNoescape {
			for _, sym := range groupSyms {
				directives["#cgo noescape "+sym] = true
			}
		}
		if groupNocallback {
			for _, sym := range groupSyms {
				directives["#cgo nocallback "+sym] = true
			}
		}
	}

	return bindings, directives, sawPragma
}

func hasDirectivePrefix(s, kw string) bool {
	if !strings.HasPrefix(s, kw) || len(s) <= len(kw) {
		return false
	}
	next := s[len(kw)]
	return next == ' ' || next == '\t'
}

// CheckWrappers requires a Go reference (C.<name> or //cgo:func <name>) to
// every export in exports from the package files in dir selected by ctx.
func CheckWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := PackageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	vs, err := CheckFilesWrappers(dir, filenames, exports)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Message
	}
	return out, nil
}

// CheckFilesWrappers enforces R1 across an explicit list of Go source files.
func CheckFilesWrappers(dir string, filenames []string, exports []string) ([]Violation, error) {
	fset := token.NewFileSet()
	used := map[string]bool{}
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" {
					used[sel.Sel.Name] = true
				}
			}
			return true
		})
		bindings, _, _ := parseCgoPragmas(file)
		for _, b := range bindings {
			used[b.symbol] = true
		}
	}
	var violations []Violation
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		if !used[fn] {
			violations = append(violations, Violation{
				Message: fmt.Sprintf("%s: R1: export %s has no Go wrapper (no C.%s reference)", dir, fn, fn),
			})
		}
	}
	return violations, nil
}

// CrossFreeAllowed lists the module-relative paths permitted to call C.free.
var CrossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// preambleFree matches a call to free( in C code, not gusset_buf_free( or
// gusset_status_free(.
var preambleFree = regexp.MustCompile(`(^|[^A-Za-z0-9_])free\s*\(`)

// CheckFileAllocatorSymmetry enforces R4 on a single parsed Go file.
func CheckFileAllocatorSymmetry(rel string, fset *token.FileSet, file *ast.File) []Violation {
	if CrossFreeAllowed[rel] {
		return nil
	}
	var violations []Violation
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
			line := fset.Position(sel.Pos()).Line
			violations = append(violations, Violation{
				File: rel,
				Line: line,
				Message: fmt.Sprintf(
					"%s:%d: R4: C.free on Rust-owned memory; use gusset_buf_free / Buffer.Free",
					rel, line),
			})
		}
		return true
	})
	for _, line := range PreambleLines(file) {
		if preambleFree.MatchString(line.Text) {
			ln := fset.Position(line.Pos).Line
			violations = append(violations, Violation{
				File: rel,
				Line: ln,
				Message: fmt.Sprintf(
					"%s:%d: R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
					rel, ln),
			})
		}
	}
	return violations
}

// CheckAllocatorSymmetry enforces R4 statically across the module rooted at root.
func CheckAllocatorSymmetry(root string) ([]string, error) {
	var violations []string
	err := WalkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, v := range CheckFileAllocatorSymmetry(rel, fset, file) {
			violations = append(violations, v.Message)
		}
	})
	return violations, err
}

// CheckFileNoCallbacks enforces the //export half of R5 on a single parsed file.
func CheckFileNoCallbacks(rel string, fset *token.FileSet, file *ast.File) []Violation {
	var violations []Violation
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//export ") {
				ln := fset.Position(c.Pos()).Line
				violations = append(violations, Violation{
					File: rel,
					Line: ln,
					Message: fmt.Sprintf(
						"%s:%d: R5: //export makes Go callable from C; Gusset exports must never call back into Go",
						rel, ln),
				})
			}
		}
	}
	return violations
}

// CheckNoCallbacks enforces the //export half of R5 across the module rooted at root.
func CheckNoCallbacks(root string) ([]string, error) {
	var violations []string
	err := WalkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, v := range CheckFileNoCallbacks(rel, fset, file) {
			violations = append(violations, v.Message)
		}
	})
	return violations, err
}

// PreambleLine is a single physical line from a comment attached to `import "C"`.
type PreambleLine struct {
	Text string
	Pos  token.Pos
}

// PreambleLines returns the lines of the comment attached to `import "C"`.
func PreambleLines(file *ast.File) []PreambleLine {
	var out []PreambleLine
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, sp := range g.Specs {
						if sp == imp {
							doc = g.Doc
						}
					}
				}
			}
		}
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			pos := c.Pos()
			lines := strings.Split(c.Text, "\n")
			for i, l := range lines {
				out = append(out, PreambleLine{Text: l, Pos: pos})
				if i+1 < len(lines) {
					pos += token.Pos(len(l) + 1)
				}
			}
		}
	}
	return out
}

// ModuleRoot returns the directory of the nearest go.mod at or above dir.
func ModuleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("cannot stat %s: %w", filepath.Join(d, "go.mod"), err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod at or above %s, so there is no module to scan", abs)
		}
	}
}

// WalkGo parses every .go file of the module at root, test files included.
func WalkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == root && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		visit(rel, fset, file)
		return nil
	})
}

// replaceTarget matches the local-directory right-hand side of a go.mod replace
// directive, in the single-line and the block form.
var replaceTarget = regexp.MustCompile(`=>\s*"?(\.{1,2}/[^\s"]*|\.)"?\s*(//.*)?$`)

func replacedDirs(root string) (map[string]bool, error) {
	lines, err := readLines(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read go.mod in %s: %w", root, err)
	}
	dirs := map[string]bool{}
	for _, line := range lines {
		if m := replaceTarget.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			dirs[filepath.Join(root, filepath.FromSlash(m[1]))] = true
		}
	}
	return dirs, nil
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// ReadExports reads the export list at path: one symbol per line, blank lines
// and '#' comments dropped. An empty list is an error.
func ReadExports(path string) ([]string, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}
