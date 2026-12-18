package analyzers

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
)

type preambleLine struct {
	text string
	pos  token.Pos
}

type sourceFile struct {
	filename string
	file     *ast.File
	isTest   bool
}

// originalSourceFiles returns the user-authored AST files for pass.
//
// When `go vet -vettool` or `golangci-lint` analyzes a cgo package, pass.Files
// contains cmd/cgo's preprocessed files (e.g. foo.cgo1.go, _cgo_gotypes.go),
// where `import "C"` and its `#cgo` preamble have been stripped and `C.foo` has
// been rewritten to `_Cfunc_foo`. We detect cgo-preprocessed files via their
// raw vs //line-adjusted filenames and re-parse the original .go file into
// pass.Fset so diagnostics still report exact original file:line positions.
//
// It also returns the set of C function names observed as `_Cfunc_<name>` in
// cgo-preprocessed files (empty when files were not cgo-preprocessed).
func originalSourceFiles(pass *analysis.Pass) ([]sourceFile, map[string]bool, error) {
	cgoFuncs := make(map[string]bool)
	seen := make(map[string]bool)
	var out []sourceFile

	for _, f := range pass.Files {
		rawPos := pass.Fset.PositionFor(f.Pos(), false)
		origFilename := findOriginalFilename(pass.Fset, f, rawPos.Filename)
		rawBase := filepath.Base(rawPos.Filename)

		// Collect _Cfunc_<name> from cgo-preprocessed files so R5 knows
		// with certainty which C.<name> references are functions vs types.
		if isCgoGeneratedName(rawBase) || (origFilename != "" && origFilename != rawPos.Filename) {
			collectCgoFuncNames(f, cgoFuncs)
		}

		// Skip pure cgo boilerplate files (_cgo_gotypes.go, _cgo_export.go, etc.),
		// including when go/packages serves them from the build cache under a
		// hashed filename without a .go suffix and without any //line directive.
		if isCgoBoilerplateName(rawBase) || (origFilename == rawPos.Filename && !strings.HasSuffix(rawPos.Filename, ".go")) {
			continue
		}

		// If cgo preprocessed this file, re-parse the original source file on disk.
		if origFilename != "" && origFilename != rawPos.Filename && strings.HasSuffix(origFilename, ".go") {
			if seen[origFilename] {
				continue
			}
			if _, err := os.Stat(origFilename); err == nil {
				parsed, err := parser.ParseFile(pass.Fset, origFilename, nil, parser.ParseComments)
				if err != nil {
					return nil, nil, fmt.Errorf("parse %s: %w", origFilename, err)
				}
				seen[origFilename] = true
				out = append(out, sourceFile{
					filename: origFilename,
					file:     parsed,
					isTest:   strings.HasSuffix(origFilename, "_test.go"),
				})
				continue
			}
		}

		fname := origFilename
		if fname == "" {
			fname = rawPos.Filename
		}
		if seen[fname] {
			continue
		}
		seen[fname] = true
		out = append(out, sourceFile{
			filename: fname,
			file:     f,
			isTest:   strings.HasSuffix(fname, "_test.go"),
		})
	}
	return out, cgoFuncs, nil
}

// findOriginalFilename returns the //line-adjusted filename for f if cgo
// emitted a //line directive anywhere in f (cmd/cgo places //line before the
// first declaration, which can be after the package clause).
func findOriginalFilename(fset *token.FileSet, f *ast.File, rawFilename string) string {
	check := func(p token.Pos) string {
		if !p.IsValid() {
			return ""
		}
		fn := fset.PositionFor(p, true).Filename
		if fn != "" && fn != rawFilename && strings.HasSuffix(fn, ".go") {
			return fn
		}
		return ""
	}
	if fn := check(f.Pos()); fn != "" {
		return fn
	}
	for _, d := range f.Decls {
		if fn := check(d.Pos()); fn != "" {
			return fn
		}
	}
	if f.End() > f.Pos() {
		if fn := check(f.End() - 1); fn != "" {
			return fn
		}
	}
	return fset.PositionFor(f.Pos(), true).Filename
}

func isCgoGeneratedName(base string) bool {
	return strings.HasSuffix(base, ".cgo1.go") || isCgoBoilerplateName(base)
}

func isCgoBoilerplateName(base string) bool {
	return base == "_cgo_gotypes.go" ||
		base == "_cgo_import.go" ||
		strings.HasPrefix(base, "_cgo_export") ||
		strings.HasSuffix(base, ".cgo2.c")
}

func collectCgoFuncNames(f *ast.File, dst map[string]bool) {
	ast.Inspect(f, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if name, ok := strings.CutPrefix(id.Name, "_Cfunc_"); ok && name != "" {
			dst[name] = true
		}
		return true
	})
}

func importsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

// preambleLines returns the lines of the comment attached to `import "C"`.
func preambleLines(file *ast.File) []preambleLine {
	var out []preambleLine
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
				out = append(out, preambleLine{text: l, pos: pos})
				if i+1 < len(lines) {
					pos += token.Pos(len(l) + 1)
				}
			}
		}
	}
	return out
}

// isCgoProbeFile reports whether filename is one of Gusset's deliberate negative
// probe files under tests/cgoprobe.
func isCgoProbeFile(filename string) bool {
	s := filepath.ToSlash(filename)
	return strings.HasSuffix(s, "/tests/cgoprobe/probe.go") ||
		strings.HasSuffix(s, "/tests/cgoprobe/crossfree.go") ||
		s == "tests/cgoprobe/probe.go" ||
		s == "tests/cgoprobe/crossfree.go"
}

// readExportsFile reads an exports.txt file: one symbol per line, blank lines
// and '#' comments dropped.
func readExportsFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		l := strings.TrimSpace(scanner.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// cPrototypeRe matches simple non-static C function declarations in a cgo
// preamble, e.g. `int gosree_gusset_init(void);` or `void* foo_bar(int x);`.
var cPrototypeRe = regexp.MustCompile(`^\s*(?:extern\s+)?(?:const\s+)?(?:unsigned\s+|signed\s+)?[A-Za-z_][A-Za-z0-9_]*[\s*]+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)

// preambleDeclaredFuncs returns non-static C function names declared directly
// in the `import "C"` preamble.
func preambleDeclaredFuncs(file *ast.File) map[string]bool {
	out := make(map[string]bool)
	for _, line := range preambleLines(file) {
		t := strings.TrimSpace(line.text)
		t = strings.TrimPrefix(t, "/*")
		t = strings.TrimSuffix(t, "*/")
		t = strings.TrimSpace(strings.TrimPrefix(t, "//"))
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "static ") || strings.HasPrefix(t, "typedef ") || strings.HasPrefix(t, "struct ") {
			continue
		}
		if m := cPrototypeRe.FindStringSubmatch(t); m != nil {
			name := m[1]
			if !isCTypeOrBuiltin(name) && !isLibcAllocHelper(name) {
				out[name] = true
			}
		}
	}
	return out
}

func isCTypeOrBuiltin(name string) bool {
	switch name {
	case "int", "uint", "char", "schar", "uchar",
		"short", "ushort", "long", "ulong", "longlong", "ulonglong",
		"float", "double", "complexfloat", "complexdouble",
		"size_t", "ssize_t", "uintptr_t", "intptr_t", "ptrdiff_t",
		"int8_t", "uint8_t", "int16_t", "uint16_t", "int32_t", "uint32_t", "int64_t", "uint64_t",
		"bool", "_Bool", "void",
		"CString", "CBytes", "GoString", "GoStringN", "GoBytes":
		return true
	}
	return strings.HasPrefix(name, "struct_") ||
		strings.HasPrefix(name, "union_") ||
		strings.HasPrefix(name, "enum_") ||
		strings.HasPrefix(name, "sizeof_")
}

func isLibcAllocHelper(name string) bool {
	switch name {
	case "free", "malloc", "calloc", "realloc":
		return true
	}
	return false
}
