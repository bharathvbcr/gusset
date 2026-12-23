package analyzers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/cparse"
)

// GoCRef represents a reference from Go code to a C symbol (e.g. C.gusset_submit,
// C.free, C.realloc, or a C trampoline wrapper).
type GoCRef struct {
	Name     string
	Filename string
	Pos      token.Pos
	Line     int
}

// ExportComment represents a `//export <name>` cgo callback directive.
type ExportComment struct {
	Text     string
	Filename string
	Pos      token.Pos
	Line     int
}

// PackageCgoInfo aggregates all cgo preambles, directives, Go C.<sym> references,
// `//export` comments, and parsed C AST call graphs (across both preambles and
// sibling .c files) for a single analyzed Go package.
type PackageCgoInfo struct {
	PkgDir         string
	OrigFiles      []string
	Directives     map[string]bool // package-wide `#cgo ...` lines from import "C" preambles
	SawCgo         bool
	GoCRefs        []GoCRef
	ExportComments []ExportComment
	CGraph         *cparse.Graph
	CFiles         []string
	fileCache      map[string]*token.File
}

// InspectCgo extracts raw cgo preambles, sibling .c files, Go C.<name> references,
// and //export directives from pass, handling both raw Go files and cmd/cgo-rewritten
// virtual files (.cgo1.go / _cgo_gotypes.go).
func InspectCgo(pass *analysis.Pass) (*PackageCgoInfo, error) {
	info := &PackageCgoInfo{
		Directives: make(map[string]bool),
		fileCache:  make(map[string]*token.File),
	}

	// Index existing token.Files in pass.Fset by clean path so we can reuse exact
	// token.Pos values whenever the file is already in pass.Fset.
	pass.Fset.Iterate(func(tf *token.File) bool {
		info.fileCache[filepath.Clean(tf.Name())] = tf
		return true
	})

	// Determine original .go files and whether pass.Files contains raw or cgo-rewritten files.
	type origFile struct {
		path    string
		astFile *ast.File // non-nil if pass.Files already has the raw AST
		fset    *token.FileSet
	}
	origByPath := make(map[string]*origFile)
	var origOrder []string

	for _, f := range pass.Files {
		rawPos := pass.Fset.PositionFor(f.Package, false)
		cleanRaw := filepath.Clean(rawPos.Filename)

		origPath := resolveOriginalGoFile(pass.Fset, f)
		if origPath == "" {
			origPath = cleanRaw
		}
		if origPath == "" {
			continue
		}
		cleanOrig := filepath.Clean(origPath)

		// Skip synthetic _cgo_gotypes.go / _cgo_imports.go when finding the package dir
		// unless no real file has been seen yet.
		isSyntheticCgo := isCgoGeneratedName(cleanRaw) || isCgoGeneratedName(cleanOrig)
		if !isCgoGeneratedName(cleanOrig) && info.PkgDir == "" {
			info.PkgDir = filepath.Dir(cleanOrig)
		}

		// Record Go C.<name> references from the type-checked AST (handles both raw
		// `C.<name>` and cgo-rewritten `_Cfunc_<name>` / `_C2func_<name>`).
		collectTypedCRefs(pass, f, info)

		if isCgoGeneratedName(cleanOrig) {
			continue
		}

		if _, exists := origByPath[cleanOrig]; !exists {
			of := &origFile{path: cleanOrig}
			if !isSyntheticCgo && cleanRaw == cleanOrig {
				of.astFile = f
				of.fset = pass.Fset
			}
			origByPath[cleanOrig] = of
			origOrder = append(origOrder, cleanOrig)
		} else if !isSyntheticCgo && cleanRaw == cleanOrig {
			origByPath[cleanOrig].astFile = f
			origByPath[cleanOrig].fset = pass.Fset
		}
	}

	// Sort original files for deterministic diagnostic order.
	sort.Strings(origOrder)
	info.OrigFiles = origOrder

	var cUnits []*cparse.Unit
	includeDirs := []string{}
	if info.PkgDir != "" {
		includeDirs = append(includeDirs, info.PkgDir)
	}

	// Parse raw Go files (if cgo rewrote them) to recover raw import "C" preambles,
	// #cgo directives, //export comments, and any raw C.<name> selectors (such as
	// `f := C.free` or `C.realloc`).
	rawFset := token.NewFileSet()
	for _, origPath := range origOrder {
		of := origByPath[origPath]
		file := of.astFile
		fset := of.fset
		wasRewritten := false
		if file == nil {
			wasRewritten = true
			if _, err := os.Stat(origPath); err != nil {
				continue
			}
			parsed, err := parser.ParseFile(rawFset, origPath, nil, parser.ParseComments)
			if err != nil {
				continue
			}
			file = parsed
			fset = rawFset
		}

		// Collect //export comments from raw Go source.
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					p := fset.Position(c.Pos())
					pos := c.Pos()
					if wasRewritten {
						pos = info.PosForFileLine(pass, origPath, p.Line, p.Column)
					}
					info.ExportComments = append(info.ExportComments, ExportComment{
						Text:     c.Text,
						Filename: origPath,
						Pos:      pos,
						Line:     p.Line,
					})
				}
			}
		}

		// If this file was cgo-rewritten, also collect raw `C.<name>` selectors
		// from the original file so nothing rewritten/elided by cmd/cgo is missed.
		if wasRewritten {
			collectRawCRefs(pass, file, fset, origPath, info)
		}

		// Extract import "C" preambles.
		preambles := extractPreambles(file, fset)
		for _, pr := range preambles {
			for _, line := range strings.Split(pr.text, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "#cgo ") {
					info.Directives[trimmed] = true
					info.SawCgo = true
				}
			}
			unit := cparse.ParsePreamble(origPath, pr.text, cparse.ParseOptions{
				IncludeDirs: includeDirs,
				LineOffset:  pr.startLine - 1,
			})
			cUnits = append(cUnits, unit)
		}
	}

	// Discover and parse sibling .c files in PkgDir.
	if info.PkgDir != "" {
		entries, err := os.ReadDir(info.PkgDir)
		if err == nil {
			var cPaths []string
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if strings.HasSuffix(name, ".c") && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
					cPaths = append(cPaths, filepath.Join(info.PkgDir, name))
				}
			}
			sort.Strings(cPaths)
			info.CFiles = cPaths
			for _, cp := range cPaths {
				unit, err := cparse.ParseFile(cp, cparse.ParseOptions{
					IncludeDirs: includeDirs,
				})
				if err == nil && unit != nil {
					cUnits = append(cUnits, unit)
				}
			}
		}
	}

	info.CGraph = cparse.Merge(cUnits...)
	info.GoCRefs = dedupGoCRefs(info.GoCRefs)
	return info, nil
}

// PosForFileLine returns a valid token.Pos in pass.Fset corresponding to
// (filename, line, col). If filename is not yet in pass.Fset (such as a sibling
// .c file or an original .go file replaced by .cgo1.go), it is added to pass.Fset
// so diagnostics carry exact file:line:col positions.
func (info *PackageCgoInfo) PosForFileLine(pass *analysis.Pass, filename string, line, col int) token.Pos {
	clean := filepath.Clean(filename)
	tf, ok := info.fileCache[clean]
	if !ok {
		data, err := os.ReadFile(clean)
		if err != nil {
			// Fallback to first file's package position if file is unreadable.
			if len(pass.Files) > 0 {
				return pass.Files[0].Package
			}
			return token.NoPos
		}
		tf = pass.Fset.AddFile(clean, -1, len(data))
		tf.SetLinesForContent(data)
		info.fileCache[clean] = tf
	}
	if line < 1 {
		line = 1
	}
	if line > tf.LineCount() {
		line = tf.LineCount()
	}
	if line < 1 {
		return token.Pos(tf.Base())
	}
	pos := tf.LineStart(line)
	if col > 1 {
		maxPos := token.Pos(tf.Base() + tf.Size())
		cand := pos + token.Pos(col-1)
		if cand < maxPos {
			pos = cand
		}
	}
	return pos
}

func isCgoGeneratedName(path string) bool {
	base := filepath.Base(path)
	return !strings.HasSuffix(base, ".go") || strings.HasPrefix(base, "_cgo_") || strings.HasSuffix(base, ".cgo1.go")
}

// resolveOriginalGoFile returns the original .go source path for f, honoring
// `//line` directives emitted by cmd/cgo in `.cgo1.go` files even when the first
// `//line` directive appears after the `package` clause.
func resolveOriginalGoFile(fset *token.FileSet, f *ast.File) string {
	check := func(pos token.Pos) string {
		if !pos.IsValid() {
			return ""
		}
		fn := fset.Position(pos).Filename
		if fn != "" && !isCgoGeneratedName(fn) {
			return fn
		}
		return ""
	}
	if fn := check(f.Package); fn != "" {
		return fn
	}
	for _, imp := range f.Imports {
		if fn := check(imp.Pos()); fn != "" {
			return fn
		}
	}
	for _, decl := range f.Decls {
		if fn := check(decl.Pos()); fn != "" {
			return fn
		}
	}
	if fn := check(f.End() - 1); fn != "" {
		return fn
	}
	return fset.Position(f.Package).Filename
}

// collectTypedCRefs walks f using pass.TypesInfo to find C.<name> references
// (in raw files) and _Cfunc_<name> / _C2func_<name> references (in cgo-rewritten files).
func collectTypedCRefs(pass *analysis.Pass, f *ast.File, info *PackageCgoInfo) {
	// Determine whether `import "C"` is present in f (raw mode) or cgo rewrote it.
	hasRawCImport := false
	for _, imp := range f.Imports {
		if imp.Path.Value == `"C"` {
			hasRawCImport = true
			break
		}
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			ident, ok := node.X.(*ast.Ident)
			if !ok || ident.Name != "C" {
				return true
			}
			// Use pass.TypesInfo to ensure `C` is NOT a local variable, parameter,
			// type, or non-C package shadowing the "C" pseudo-package.
			if pass.TypesInfo != nil {
				if obj := pass.TypesInfo.Uses[ident]; obj != nil {
					pkgName, isPkg := obj.(*types.PkgName)
					if !isPkg {
						// Local variable / const / func / type named C — not import "C".
						return true
					}
					if pkgName.Imported() != nil && pkgName.Imported().Path() != "C" {
						return true
					}
				} else if !hasRawCImport {
					return true
				}
			} else if !hasRawCImport {
				return true
			}
			p := pass.Fset.Position(node.Pos())
			info.GoCRefs = append(info.GoCRefs, GoCRef{
				Name:     node.Sel.Name,
				Filename: filepath.Clean(p.Filename),
				Pos:      node.Pos(),
				Line:     p.Line,
			})

		case *ast.Ident:
			// After cmd/cgo rewrites `C.foo(...)`, it emits `_Cfunc_foo(...)` or
			// `_C2func_foo(...)` (two-result errno form).
			var cName string
			if strings.HasPrefix(node.Name, "_Cfunc_") {
				cName = strings.TrimPrefix(node.Name, "_Cfunc_")
			} else if strings.HasPrefix(node.Name, "_C2func_") {
				cName = strings.TrimPrefix(node.Name, "_C2func_")
			} else {
				return true
			}
			if cName == "" {
				return true
			}
			// Skip declarations in _cgo_gotypes.go itself; only record uses in real source files.
			p := pass.Fset.Position(node.Pos())
			if isCgoGeneratedName(p.Filename) {
				return true
			}
			if pass.TypesInfo != nil {
				if _, isUse := pass.TypesInfo.Uses[node]; !isUse {
					return true
				}
			}
			info.GoCRefs = append(info.GoCRefs, GoCRef{
				Name:     cName,
				Filename: filepath.Clean(p.Filename),
				Pos:      node.Pos(),
				Line:     p.Line,
			})
		}
		return true
	})
}

// collectRawCRefs extracts `C.<name>` selectors from an original .go file parsed
// directly from disk (used when pass.Files had cgo-rewritten files).
func collectRawCRefs(pass *analysis.Pass, file *ast.File, fset *token.FileSet, origPath string, info *PackageCgoInfo) {
	hasCImport := false
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			hasCImport = true
			break
		}
	}
	if !hasCImport {
		return
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Name != "C" {
			return true
		}
		p := fset.Position(sel.Pos())
		pos := info.PosForFileLine(pass, origPath, p.Line, p.Column)
		info.GoCRefs = append(info.GoCRefs, GoCRef{
			Name:     sel.Sel.Name,
			Filename: filepath.Clean(origPath),
			Pos:      pos,
			Line:     p.Line,
		})
		return true
	})
}

func dedupGoCRefs(refs []GoCRef) []GoCRef {
	type key struct {
		file string
		line int
		name string
	}
	seen := make(map[key]bool, len(refs))
	out := make([]GoCRef, 0, len(refs))
	for _, r := range refs {
		k := key{file: r.Filename, line: r.Line, name: r.Name}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

type preambleBlock struct {
	text      string
	startLine int // 1-based line number in the Go file of the first line of text
}

// extractPreambles returns the C source blocks attached to every `import "C"`
// declaration in file, stripping Go comment delimiters (`/*`, `*/`, `//`) while
// preserving 1:1 physical line numbers.
func extractPreambles(file *ast.File, fset *token.FileSet) []preambleBlock {
	var out []preambleBlock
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
		if doc == nil || len(doc.List) == 0 {
			continue
		}
		startLine := fset.Position(doc.List[0].Pos()).Line
		endLine := fset.Position(doc.List[len(doc.List)-1].End()).Line
		totalLines := endLine - startLine + 1
		if totalLines < 1 {
			totalLines = 1
		}
		lines := make([]string, totalLines)

		for _, c := range doc.List {
			cStart := fset.Position(c.Pos()).Line
			text := c.Text
			if strings.HasPrefix(text, "//") {
				idx := cStart - startLine
				if idx >= 0 && idx < len(lines) {
					lines[idx] = strings.TrimPrefix(text, "//")
				}
			} else if strings.HasPrefix(text, "/*") {
				inner := strings.TrimPrefix(text, "/*")
				inner = strings.TrimSuffix(inner, "*/")
				parts := strings.Split(inner, "\n")
				for i, part := range parts {
					idx := (cStart - startLine) + i
					if idx >= 0 && idx < len(lines) {
						lines[idx] = part
					}
				}
			}
		}
		out = append(out, preambleBlock{
			text:      strings.Join(lines, "\n"),
			startLine: startLine,
		})
	}
	return out
}
