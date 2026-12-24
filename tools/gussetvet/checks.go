package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// expandTargets resolves explicit directory arguments and ./... patterns into
// deduplicated package directories, following Go's module-boundary rules.
func expandTargets(args []string) ([]resolvedTarget, error) {
	var targets []resolvedTarget
	indexByAbs := make(map[string]int)

	add := func(dir string, fromPattern bool) error {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("cannot resolve %s: %w", dir, err)
		}
		if idx, exists := indexByAbs[abs]; exists {
			if !fromPattern {
				targets[idx].fromPattern = false
			}
			return nil
		}
		indexByAbs[abs] = len(targets)
		targets = append(targets, resolvedTarget{dir: dir, fromPattern: fromPattern})
		return nil
	}

	for _, arg := range args {
		if isRecursivePattern(arg) {
			dirs, err := expandPattern(arg)
			if err != nil {
				return nil, err
			}
			for _, d := range dirs {
				if err := add(d, true); err != nil {
					return nil, err
				}
			}
			continue
		}
		info, err := os.Stat(arg)
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", arg, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", arg)
		}
		if err := add(arg, false); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func isRecursivePattern(arg string) bool {
	return arg == "..." || strings.HasSuffix(arg, "/...") || strings.HasSuffix(arg, string(filepath.Separator)+"...")
}

func expandPattern(pattern string) ([]string, error) {
	base := "."
	if pattern != "..." {
		base = strings.TrimSuffix(pattern, "/...")
		base = strings.TrimSuffix(base, string(filepath.Separator)+"...")
		if base == "" {
			base = "."
		}
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", pattern, err)
	}
	info, err := os.Stat(absBase)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", base, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", base)
	}

	modRoot, modErr := moduleRoot(absBase)
	replaced := map[string]bool{}
	if modErr == nil {
		replaced, err = replacedDirs(modRoot)
		if err != nil {
			return nil, err
		}
	}

	var dirs []string
	hasGo := make(map[string]bool)
	err = filepath.WalkDir(absBase, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == absBase {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			skipParent := absBase
			if modErr == nil {
				skipParent = modRoot
			}
			if filepath.Dir(path) == skipParent && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, statErr := os.Stat(filepath.Join(path, "go.mod")); statErr == nil && !replaced[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			dir := filepath.Dir(path)
			if !hasGo[dir] {
				hasGo[dir] = true
				dirs = append(dirs, dir)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	return dirs, nil
}

// hasCgoImport reports whether any compiled file in dir imports "C".
func hasCgoImport(ctx *build.Context, dir string) (bool, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ImportsOnly)
		if err != nil {
			return false, fmt.Errorf("parse %s: %w", filename, err)
		}
		for _, imp := range file.Imports {
			if imp.Path.Value == `"C"` {
				return true, nil
			}
		}
	}
	return false, nil
}

var localIncludeRe = regexp.MustCompile(`(?m)^\s*#\s*include\s*"([^"]+)"`)

// discoverPreambleExports extracts non-static C function declarations from
// `import "C"` preambles (and any local quoted `#include "..."` headers in dir)
// across the files of dir compiled under ctx.
func discoverPreambleExports(ctx *build.Context, dir string) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	seenExports := make(map[string]bool)
	visitedHeaders := make(map[string]bool)
	var exports []string

	addDecl := func(name string) {
		if !seenExports[name] {
			seenExports[name] = true
			exports = append(exports, name)
		}
	}

	var scanSource func(src, baseDir string) error
	scanSource = func(src, baseDir string) error {
		for _, name := range extractCFuncDecls(src) {
			addDecl(name)
		}
		for _, m := range localIncludeRe.FindAllStringSubmatch(src, -1) {
			hdr := filepath.Clean(filepath.Join(baseDir, m[1]))
			if visitedHeaders[hdr] {
				continue
			}
			visitedHeaders[hdr] = true
			data, err := os.ReadFile(hdr)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("read header %s: %w", hdr, err)
			}
			if err := scanSource(string(data), filepath.Dir(hdr)); err != nil {
				return err
			}
		}
		return nil
	}

	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		preamble := preambleText(file)
		if preamble == "" {
			continue
		}
		if err := scanSource(preamble, dir); err != nil {
			return nil, err
		}
	}
	return exports, nil
}

// preambleText returns the uncommented text of every comment attached to `import "C"`.
func preambleText(file *ast.File) string {
	var b strings.Builder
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
			text := c.Text
			if strings.HasPrefix(text, "/*") && strings.HasSuffix(text, "*/") {
				text = text[2 : len(text)-2]
			} else if strings.HasPrefix(text, "//") {
				text = text[2:]
			}
			b.WriteString(text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

var (
	externCBlockRe = regexp.MustCompile(`extern\s+"C"\s*\{`)
	cIdentTailRe   = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*$`)
	cKeywords      = map[string]bool{
		"if": true, "for": true, "while": true, "switch": true, "return": true,
		"sizeof": true, "typeof": true, "typedef": true, "struct": true,
		"union": true, "enum": true, "extern": true, "static": true,
		"inline": true, "const": true, "volatile": true, "unsigned": true,
		"signed": true, "void": true, "char": true, "short": true, "int": true,
		"long": true, "float": true, "double": true, "register": true,
		"restrict": true, "auto": true, "case": true, "default": true,
		"do": true, "else": true, "goto": true, "break": true, "continue": true,
	}
)

// extractCFuncDecls parses top-level non-static C function prototypes from src.
func extractCFuncDecls(src string) []string {
	clean := stripCComments(src)
	clean = stripPreprocessorLines(clean)
	clean = externCBlockRe.ReplaceAllString(clean, " ")

	var stmts []string
	var cur strings.Builder
	braceDepth := 0
	hadBody := false

	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		switch ch {
		case '{':
			if braceDepth == 0 {
				hadBody = true
			}
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
				if braceDepth == 0 && hadBody {
					// Discard function/struct body definitions; only prototypes ending in ';'.
					cur.Reset()
					hadBody = false
				}
			}
		case ';':
			if braceDepth == 0 {
				if !hadBody {
					stmts = append(stmts, cur.String())
				}
				cur.Reset()
				hadBody = false
			}
		default:
			if braceDepth == 0 {
				cur.WriteByte(ch)
			}
		}
	}

	var out []string
	seen := make(map[string]bool)
	for _, stmt := range stmts {
		name := parseCPrototypeName(stmt)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func stripCComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inString := false
	inChar := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inString {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if inChar {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == '\'' {
				inChar = false
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				b.WriteByte('\n')
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i++ // skip '/'
			b.WriteByte(' ')
			continue
		}
		if ch == '"' {
			inString = true
		} else if ch == '\'' {
			inChar = true
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func stripPreprocessorLines(src string) string {
	lines := strings.Split(src, "\n")
	var out []string
	skipping := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if skipping {
			skipping = strings.HasSuffix(trimmed, `\`)
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			skipping = strings.HasSuffix(trimmed, `\`)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func parseCPrototypeName(stmt string) string {
	fields := strings.Fields(stmt)
	if len(fields) < 2 {
		return ""
	}
	norm := strings.Join(fields, " ")
	if strings.Contains(norm, "=") {
		return ""
	}
	for _, f := range fields {
		if f == "typedef" || f == "static" || f == "inline" || f == "__inline__" {
			return ""
		}
	}
	openIdx := strings.IndexByte(norm, '(')
	if openIdx <= 0 {
		return ""
	}
	// Skip function pointer variables like `int (*fp)(int)`.
	afterOpen := strings.TrimSpace(norm[openIdx+1:])
	if strings.HasPrefix(afterOpen, "*") {
		return ""
	}
	// Ensure matching closing paren exists.
	depth := 0
	closeIdx := -1
	for i := openIdx; i < len(norm); i++ {
		switch norm[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return ""
	}
	prefix := strings.TrimSpace(norm[:openIdx])
	m := cIdentTailRe.FindStringSubmatchIndex(prefix)
	if m == nil {
		return ""
	}
	name := prefix[m[2]:m[3]]
	retType := strings.TrimSpace(prefix[:m[2]])
	if retType == "" || cKeywords[name] {
		return ""
	}
	return name
}

// checkBufferAndTicketUsage enforces AST-only local rules across non-test Go
// files compiled under ctx in dirs:
//   - NewBuffer / CallBuffer results must be freed (e.g., defer b.Free()) unless returned.
//   - Buffer.Bytes() must not be called after a non-deferred Buffer.Free().
//   - Submit(ctx, in) calls must not ignore their returned ticket.
func checkBufferAndTicketUsage(ctx *build.Context, dirs []string) ([]string, error) {
	fset := token.NewFileSet()
	var violations []string

	for _, dir := range dirs {
		filenames, err := packageFiles(ctx, dir)
		if err != nil {
			return nil, err
		}
		for _, filename := range filenames {
			file, err := parser.ParseFile(fset, filename, nil, 0)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", filename, err)
			}
			importedPkgs := fileImportNames(file)
			gussetPkg := gussetImportName(file)
			isGussetPkg := file.Name.Name == "gusset"

			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				knownBufs := bufferParams(fn.Type, gussetPkg, isGussetPkg)
				v := checkFuncBody(fset, filename, fn.Body, knownBufs, importedPkgs, gussetPkg, isGussetPkg)
				violations = append(violations, v...)
			}
		}
	}
	return violations, nil
}

func fileImportNames(file *ast.File) map[string]bool {
	names := make(map[string]bool)
	for _, imp := range file.Imports {
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				names[imp.Name.Name] = true
			}
			continue
		}
		p := strings.Trim(imp.Path.Value, `"`)
		if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
			p = p[idx+1:]
		}
		if p != "" {
			names[p] = true
		}
	}
	return names
}

func gussetImportName(file *ast.File) string {
	for _, imp := range file.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if p == "github.com/bharathvbcr/gusset" || strings.HasSuffix(p, "/gusset") {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return "gusset"
		}
	}
	return ""
}

func bufferParams(ft *ast.FuncType, gussetPkg string, isGussetPkg bool) map[string]bool {
	bufs := make(map[string]bool)
	if ft == nil || ft.Params == nil {
		return bufs
	}
	for _, field := range ft.Params.List {
		if isBufferTypeExpr(field.Type, gussetPkg, isGussetPkg) {
			for _, name := range field.Names {
				if name.Name != "_" {
					bufs[name.Name] = true
				}
			}
		}
	}
	return bufs
}

func isBufferTypeExpr(expr ast.Expr, gussetPkg string, isGussetPkg bool) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch t := star.X.(type) {
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok && t.Sel.Name == "Buffer" {
			return gussetPkg != "" && id.Name == gussetPkg
		}
	case *ast.Ident:
		return isGussetPkg && t.Name == "Buffer"
	}
	return false
}

func checkFuncBody(
	fset *token.FileSet,
	filename string,
	body *ast.BlockStmt,
	knownBufs map[string]bool,
	importedPkgs map[string]bool,
	gussetPkg string,
	isGussetPkg bool,
) []string {
	freedAnywhere := make(map[string]bool)
	returnedVars := make(map[string]bool)

	// Collect all Free() calls (including inside defer closures) and returned vars
	// in this function scope.
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if name, ok := methodCallOnIdent(node, "Free", 0); ok {
				freedAnywhere[name] = true
			}
		case *ast.ReturnStmt:
			for _, res := range node.Results {
				if id, ok := res.(*ast.Ident); ok {
					returnedVars[id.Name] = true
				}
			}
		}
		return true
	})

	var violations []string
	var walkStmts func(stmts []ast.Stmt, bufs map[string]bool, freedNow map[string]int)

	copyBufs := func(m map[string]bool) map[string]bool {
		c := make(map[string]bool, len(m))
		for k, v := range m {
			c[k] = v
		}
		return c
	}
	copyFreed := func(m map[string]int) map[string]int {
		c := make(map[string]int, len(m))
		for k, v := range m {
			c[k] = v
		}
		return c
	}

	checkExprForBytesAfterFree := func(node ast.Node, freedNow map[string]int) {
		if node == nil || len(freedNow) == 0 {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if name, ok := methodCallOnIdent(call, "Bytes", 0); ok {
				if freeLine, isFreed := freedNow[name]; isFreed {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: Buffer.Bytes() called on %s after %s.Free() at line %d",
						filename, fset.Position(call.Pos()).Line, name, name, freeLine))
				}
			}
			return true
		})
	}

	checkAssignOrExpr := func(stmt ast.Stmt, bufs map[string]bool, freedNow map[string]int) {
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			checkExprForBytesAfterFree(s.X, freedNow)
			if isSubmitCall(s.X, importedPkgs) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: Submit ticket ignored; collect with Wait, WaitBuffer, or Discard",
					filename, fset.Position(s.Pos()).Line))
			}
			if kind, ok := isBufferAllocCall(s.X, importedPkgs); ok {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: %s result ignored without Free()",
					filename, fset.Position(s.Pos()).Line, kind))
			}
			if name, ok := methodCallOnIdent(s.X, "Free", 0); ok && bufs[name] {
				freedNow[name] = fset.Position(s.Pos()).Line
			}
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				checkExprForBytesAfterFree(rhs, freedNow)
			}
			// Reassigning a previously freed buffer variable resets its freed state.
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
					delete(freedNow, id.Name)
				}
			}
			if len(s.Rhs) == 1 {
				if isSubmitCall(s.Rhs[0], importedPkgs) && len(s.Lhs) > 0 {
					if id, ok := s.Lhs[0].(*ast.Ident); ok && id.Name == "_" {
						violations = append(violations, fmt.Sprintf(
							"%s:%d: Submit ticket ignored ('_'); collect with Wait, WaitBuffer, or Discard",
							filename, fset.Position(s.Pos()).Line))
					}
				}
				if kind, ok := isBufferAllocCall(s.Rhs[0], importedPkgs); ok && len(s.Lhs) > 0 {
					if id, ok := s.Lhs[0].(*ast.Ident); ok {
						if id.Name == "_" {
							violations = append(violations, fmt.Sprintf(
								"%s:%d: %s result assigned to '_' without Free()",
								filename, fset.Position(s.Pos()).Line, kind))
						} else {
							bufs[id.Name] = true
							delete(freedNow, id.Name)
							if !freedAnywhere[id.Name] && !returnedVars[id.Name] {
								violations = append(violations, fmt.Sprintf(
									"%s:%d: %s result %q is never freed (add defer %s.Free())",
									filename, fset.Position(s.Pos()).Line, kind, id.Name, id.Name))
							}
						}
					}
				}
			}
		}
	}

	walkStmts = func(stmts []ast.Stmt, bufs map[string]bool, freedNow map[string]int) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *ast.ExprStmt, *ast.AssignStmt:
				checkAssignOrExpr(s, bufs, freedNow)
			case *ast.DeferStmt:
				// defer b.Free() runs on function return, so it does not mark b freed now.
				checkExprForBytesAfterFree(s.Call, freedNow)
			case *ast.BlockStmt:
				walkStmts(s.List, copyBufs(bufs), copyFreed(freedNow))
			case *ast.IfStmt:
				branchBufs := copyBufs(bufs)
				branchFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, branchBufs, branchFreed)
				}
				checkExprForBytesAfterFree(s.Cond, branchFreed)
				walkStmts(s.Body.List, copyBufs(branchBufs), copyFreed(branchFreed))
				if s.Else != nil {
					walkStmts([]ast.Stmt{s.Else}, copyBufs(branchBufs), copyFreed(branchFreed))
				}
			case *ast.ForStmt:
				loopBufs := copyBufs(bufs)
				loopFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, loopBufs, loopFreed)
				}
				checkExprForBytesAfterFree(s.Cond, loopFreed)
				walkStmts(s.Body.List, loopBufs, loopFreed)
				if s.Post != nil {
					checkAssignOrExpr(s.Post, loopBufs, loopFreed)
				}
			case *ast.RangeStmt:
				checkExprForBytesAfterFree(s.X, freedNow)
				walkStmts(s.Body.List, copyBufs(bufs), copyFreed(freedNow))
			case *ast.SwitchStmt:
				swBufs := copyBufs(bufs)
				swFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, swBufs, swFreed)
				}
				checkExprForBytesAfterFree(s.Tag, swFreed)
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CaseClause); ok {
						for _, expr := range cc.List {
							checkExprForBytesAfterFree(expr, swFreed)
						}
						walkStmts(cc.Body, copyBufs(swBufs), copyFreed(swFreed))
					}
				}
			case *ast.TypeSwitchStmt:
				swBufs := copyBufs(bufs)
				swFreed := copyFreed(freedNow)
				if s.Init != nil {
					checkAssignOrExpr(s.Init, swBufs, swFreed)
				}
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CaseClause); ok {
						walkStmts(cc.Body, copyBufs(swBufs), copyFreed(swFreed))
					}
				}
			case *ast.SelectStmt:
				for _, clause := range s.Body.List {
					if cc, ok := clause.(*ast.CommClause); ok {
						walkStmts(cc.Body, copyBufs(bufs), copyFreed(freedNow))
					}
				}
			case *ast.ReturnStmt:
				for _, res := range s.Results {
					checkExprForBytesAfterFree(res, freedNow)
				}
			default:
				checkExprForBytesAfterFree(stmt, freedNow)
			}

			// Independently check any nested function literals inside this statement.
			ast.Inspect(stmt, func(n ast.Node) bool {
				lit, ok := n.(*ast.FuncLit)
				if !ok || lit.Body == nil {
					return true
				}
				litBufs := bufferParams(lit.Type, gussetPkg, isGussetPkg)
				v := checkFuncBody(fset, filename, lit.Body, litBufs, importedPkgs, gussetPkg, isGussetPkg)
				violations = append(violations, v...)
				return false
			})
		}
	}

	walkStmts(body.List, copyBufs(knownBufs), make(map[string]int))
	return violations
}

func methodCallOnIdent(expr ast.Expr, method string, wantArgs int) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != wantArgs {
		return "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return "", false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

func isBufferAllocCall(expr ast.Expr, importedPkgs map[string]bool) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	// Exclude package-qualified calls like bytes.NewBuffer(b).
	if id, ok := sel.X.(*ast.Ident); ok && importedPkgs[id.Name] {
		return "", false
	}
	switch sel.Sel.Name {
	case "NewBuffer":
		if len(call.Args) == 1 {
			return "NewBuffer", true
		}
	case "CallBuffer":
		if len(call.Args) == 2 {
			return "CallBuffer", true
		}
	}
	return "", false
}

func isSubmitCall(expr ast.Expr, importedPkgs map[string]bool) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Submit" {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok && importedPkgs[id.Name] {
		return false
	}
	return true
}
