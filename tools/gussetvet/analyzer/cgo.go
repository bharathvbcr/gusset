package analyzer

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// crossFreeAllowedSuffixes lists the repository-relative paths permitted to
// call C.free or preamble free() (deliberate ASan negative test and cgocheck2
// probe).
var crossFreeAllowedSuffixes = []string{
	"tests/cgoprobe/probe.go",
	"tests/cgoprobe/crossfree.go",
}

func isCrossFreeAllowed(filename string) bool {
	slashed := filepath.ToSlash(filename)
	for _, suf := range crossFreeAllowedSuffixes {
		if slashed == suf || strings.HasSuffix(slashed, "/"+suf) {
			return true
		}
	}
	return false
}

// preambleFree matches a call to free( in C code, not gusset_buf_free( or
// gusset_status_free(.
var preambleFree = regexp.MustCompile(`(^|[^A-Za-z0-9_])free\s*\(`)

type sourceFile struct {
	filename string
	file     *ast.File
	hasCgo   bool
}

// collectSourceFiles recovers the original Go ASTs for pass.Files.
// When invoked via `go vet -vettool`, cmd/cgo rewrites files that import "C"
// into *.cgo1.go and _cgo_gotypes.go with //line directives pointing back to
// the original .go source files. Re-parsing those original files into pass.Fset
// lets us inspect the real `import "C"` preambles, #cgo directives, C.<sym>
// references, and //export comments with exact original file:line positions.
func collectSourceFiles(pass *analysis.Pass) ([]sourceFile, error) {
	seen := make(map[string]bool)
	var out []sourceFile

	addOriginal := func(path string) error {
		if path == "" || seen[path] {
			return nil
		}
		base := filepath.Base(path)
		if strings.HasPrefix(base, "_cgo") || strings.HasSuffix(base, ".cgo1.go") {
			return nil
		}
		if _, err := os.Stat(path); err != nil {
			return nil
		}
		seen[path] = true
		f, err := parser.ParseFile(pass.Fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		out = append(out, sourceFile{
			filename: path,
			file:     f,
			hasCgo:   fileImportsC(f),
		})
		return nil
	}

	for _, f := range pass.Files {
		rawName := pass.Fset.PositionFor(f.Pos(), false).Filename
		base := filepath.Base(rawName)
		isGenerated := strings.HasPrefix(base, "_cgo") || strings.HasSuffix(base, ".cgo1.go")

		// Check whether //line directives point to a different original .go file
		// (go/packages and go vet store cgo-generated files in the build cache
		// under hashed filenames like <cache>/xx/<hash>-d, not *.cgo1.go).
		var origPaths []string
		checkPos := func(p token.Pos) {
			if !p.IsValid() {
				return
			}
			if lp := pass.Fset.PositionFor(p, true).Filename; lp != "" && lp != rawName && strings.HasSuffix(lp, ".go") {
				origPaths = append(origPaths, lp)
			}
		}
		checkPos(f.Package)
		for _, d := range f.Decls {
			checkPos(d.Pos())
		}
		for _, imp := range f.Imports {
			checkPos(imp.Pos())
		}

		if isGenerated || len(origPaths) > 0 {
			for _, p := range origPaths {
				if err := addOriginal(p); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !seen[rawName] {
			seen[rawName] = true
			out = append(out, sourceFile{
				filename: rawName,
				file:     f,
				hasCgo:   fileImportsC(f),
			})
		}
	}
	return out, nil
}

func fileImportsC(f *ast.File) bool {
	for _, imp := range f.Imports {
		if imp.Path != nil && imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

func runCgoChecks(pass *analysis.Pass, exportsFile string) error {
	files, err := collectSourceFiles(pass)
	if err != nil {
		return err
	}

	// R4 (allocator symmetry) and R5 (no //export callbacks) apply to every
	// file in every package.
	hasAnyCgo := false
	for _, sf := range files {
		if sf.hasCgo {
			hasAnyCgo = true
		}
		checkFileCallbacks(pass, sf.file)
		if !isCrossFreeAllowed(sf.filename) {
			checkFileAllocatorSymmetry(pass, sf.file)
		}
	}

	if !hasAnyCgo {
		return nil
	}

	// Collect package-wide #cgo directives, C.<sym> references, and
	// auto-discovered C function declarations across all cgo files in this package.
	packageDirectives := make(map[string]bool)
	discovered := make(map[string]token.Pos)
	usedRefs := make(map[string]token.Pos)
	type fileRef struct {
		name string
		pos  token.Pos
	}
	var allRefs []fileRef
	var firstCgoPos token.Pos

	for _, sf := range files {
		if !sf.hasCgo {
			continue
		}
		if !firstCgoPos.IsValid() {
			firstCgoPos = cgoImportPos(sf.file)
		}
		lines := preambleLines(sf.file)
		var includeDirs []string
		fileDir := filepath.Dir(sf.filename)
		if fileDir != "" {
			includeDirs = append(includeDirs, fileDir)
		}
		for _, line := range lines {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[normalizeCgoDirective(text)] = true
				for _, inc := range extractCgoIncludeDirs(text, fileDir) {
					includeDirs = append(includeDirs, inc)
				}
			}
		}

		// Auto-discover external C function declarations from this preamble
		// and any local #include "..." headers it references.
		for _, decl := range discoverPreambleDecls(lines, includeDirs) {
			if _, ok := discovered[decl.name]; !ok {
				discovered[decl.name] = decl.pos
			}
		}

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
			if _, ok := usedRefs[name]; !ok {
				usedRefs[name] = sel.Pos()
			}
			allRefs = append(allRefs, fileRef{name: name, pos: sel.Pos()})
			return true
		})
	}

	var exports []string
	exportPos := make(map[string]token.Pos)
	if exportsFile != "" {
		var err error
		exports, err = readExports(exportsFile)
		if err != nil {
			return err
		}
		for _, fn := range exports {
			exportPos[fn] = firstCgoPos
		}
	} else {
		for fn, pos := range discovered {
			exports = append(exports, fn)
			exportPos[fn] = pos
		}
		sort.Strings(exports)
	}

	if len(exports) == 0 {
		return nil
	}

	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		exportSet[fn] = true
	}

	// R5: every referenced export must carry #cgo noescape and #cgo nocallback.
	reportedMissing := make(map[string]bool)
	for _, ref := range allRefs {
		if !exportSet[ref.name] {
			continue
		}
		for _, kind := range []string{"noescape", "nocallback"} {
			want := fmt.Sprintf("#cgo %s %s", kind, ref.name)
			if !packageDirectives[want] && !reportedMissing[want] {
				reportedMissing[want] = true
				pass.Reportf(ref.pos, "R5: missing '%s' for C.%s", want, ref.name)
			}
		}
	}

	// R1: every export must have at least one Go wrapper (C.<name> reference).
	for _, fn := range exports {
		if _, ok := usedRefs[fn]; !ok {
			pos := exportPos[fn]
			if !pos.IsValid() {
				pos = firstCgoPos
			}
			pass.Reportf(pos, "R1: export %s has no Go wrapper (no C.%s reference)", fn, fn)
		}
	}

	return nil
}

func cgoImportPos(f *ast.File) token.Pos {
	for _, imp := range f.Imports {
		if imp.Path != nil && imp.Path.Value == `"C"` {
			return imp.Pos()
		}
	}
	return f.Pos()
}

// normalizeCgoDirective collapses internal whitespace in `#cgo noescape foo`
// while preserving exact symbol matching (never prefix matching).
func normalizeCgoDirective(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 3 && fields[0] == "#cgo" && (fields[1] == "noescape" || fields[1] == "nocallback") {
		return fields[0] + " " + fields[1] + " " + fields[2]
	}
	return line
}

func extractCgoIncludeDirs(line, srcDir string) []string {
	idx := strings.Index(line, "CFLAGS:")
	if idx < 0 {
		return nil
	}
	rest := line[idx+len("CFLAGS:"):]
	var dirs []string
	fields := strings.Fields(rest)
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		var dir string
		if strings.HasPrefix(f, "-I") {
			if len(f) > 2 {
				dir = f[2:]
			} else if i+1 < len(fields) {
				i++
				dir = fields[i]
			}
		}
		if dir == "" {
			continue
		}
		if srcDir != "" {
			dir = strings.ReplaceAll(dir, "${SRCDIR}", srcDir)
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func checkFileCallbacks(pass *analysis.Pass, file *ast.File) {
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//export ") {
				pass.Reportf(c.Pos(), "R5: //export makes Go callable from C; Gusset exports must never call back into Go")
			}
		}
	}
}

func checkFileAllocatorSymmetry(pass *analysis.Pass, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
			pass.Reportf(sel.Pos(), "R4: C.free on Rust-owned memory; use gusset_buf_free / Buffer.Free")
		}
		return true
	})

	// Check cgo preamble for free(...) calls, ignoring C comments.
	inBlockComment := false
	for _, line := range preambleLines(file) {
		cleaned, stillInBlock := stripCCommentsLine(line.text, inBlockComment)
		inBlockComment = stillInBlock
		if preambleFree.MatchString(cleaned) {
			pass.Reportf(line.pos, "R4: free() in a cgo preamble; Rust memory is released only by its own *_free export")
		}
	}
}

type preambleLine struct {
	text string
	pos  token.Pos
}

// preambleLines returns the lines of the comment attached to `import "C"`.
func preambleLines(file *ast.File) []preambleLine {
	var out []preambleLine
	for _, imp := range file.Imports {
		if imp.Path == nil || imp.Path.Value != `"C"` {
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
			text := c.Text
			if strings.HasPrefix(text, "/*") {
				lines := strings.Split(text, "\n")
				for i, l := range lines {
					if i == 0 {
						l = strings.TrimPrefix(l, "/*")
					}
					if i == len(lines)-1 {
						l = strings.TrimSuffix(l, "*/")
					}
					out = append(out, preambleLine{text: l, pos: pos})
					if i+1 < len(lines) {
						pos += token.Pos(len(lines[i]) + 1)
					}
				}
			} else if strings.HasPrefix(text, "//") {
				out = append(out, preambleLine{text: strings.TrimPrefix(text, "//"), pos: pos})
			}
		}
	}
	return out
}

type cFuncDecl struct {
	name string
	pos  token.Pos
}

var (
	localIncludeRe = regexp.MustCompile(`^\s*#\s*include\s+"([^"]+)"`)
	cIdentRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

var cKeywords = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "do": true,
	"switch": true, "case": true, "return": true, "sizeof": true,
	"typeof": true, "defined": true, "typedef": true, "struct": true,
	"union": true, "enum": true, "static": true, "inline": true,
	"__attribute__": true,
}

// discoverPreambleDecls parses non-static external C function prototypes from
// a cgo preamble and any local `#include "..."` headers it references.
func discoverPreambleDecls(lines []preambleLine, includeDirs []string) []cFuncDecl {
	var out []cFuncDecl
	seen := make(map[string]bool)
	add := func(name string, pos token.Pos) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, cFuncDecl{name: name, pos: pos})
	}

	var cLines []preambleLine
	for _, l := range lines {
		text := l.text
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "//") {
			// Go // preamble line: strip one leading // if it's a #cgo/#include or C decl,
			// or treat `// ...` inside /* ... */ as a C comment.
			inner := strings.TrimSpace(strings.TrimPrefix(trimmed, "//"))
			if strings.HasPrefix(inner, "#cgo ") || strings.HasPrefix(inner, "#include") {
				text = inner
				trimmed = inner
			}
		}
		if m := localIncludeRe.FindStringSubmatch(trimmed); m != nil {
			headerName := m[1]
			if content, ok := readLocalHeader(headerName, includeDirs); ok {
				for _, fn := range extractCPrototypes(content) {
					add(fn, l.pos)
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		cLines = append(cLines, preambleLine{text: text, pos: l.pos})
	}

	// Build preamble text with line -> pos tracking.
	var sb strings.Builder
	var lineStarts []int
	var linePositions []token.Pos
	for _, cl := range cLines {
		lineStarts = append(lineStarts, sb.Len())
		linePositions = append(linePositions, cl.pos)
		sb.WriteString(cl.text)
		sb.WriteByte('\n')
	}
	raw := sb.String()
	for _, hit := range extractCPrototypesWithOffset(raw) {
		pos := token.NoPos
		for i := len(lineStarts) - 1; i >= 0; i-- {
			if hit.offset >= lineStarts[i] {
				pos = linePositions[i]
				break
			}
		}
		add(hit.name, pos)
	}
	return out
}

func readLocalHeader(name string, includeDirs []string) (string, bool) {
	for _, dir := range includeDirs {
		p := filepath.Join(dir, name)
		data, err := os.ReadFile(p)
		if err == nil {
			return string(data), true
		}
	}
	return "", false
}

type protoHit struct {
	name   string
	offset int
}

func extractCPrototypes(src string) []string {
	hits := extractCPrototypesWithOffset(src)
	names := make([]string, 0, len(hits))
	for _, h := range hits {
		names = append(names, h.name)
	}
	return names
}

// extractCPrototypesWithOffset scans C source text (header or preamble) and
// returns non-static external C function prototype names with their byte offset.
func extractCPrototypesWithOffset(src string) []protoHit {
	// Replace comments and preprocessor directives with spaces (preserving
	// byte offsets so positions map back to the exact source line).
	buf := []byte(src)
	n := len(buf)
	i := 0
	inCppGuard := false
	for i < n {
		// Line start preprocessor check
		if i == 0 || buf[i-1] == '\n' {
			j := i
			for j < n && (buf[j] == ' ' || buf[j] == '\t') {
				j++
			}
			if j < n && buf[j] == '#' {
				lineEnd := j
				for lineEnd < n && buf[lineEnd] != '\n' {
					lineEnd++
				}
				directive := strings.TrimSpace(string(buf[j:lineEnd]))
				if strings.HasPrefix(directive, "#ifdef __cplusplus") || strings.HasPrefix(directive, "#if defined(__cplusplus)") {
					inCppGuard = true
				} else if inCppGuard && strings.HasPrefix(directive, "#endif") {
					inCppGuard = false
				}
				for k := i; k < lineEnd; k++ {
					buf[k] = ' '
				}
				i = lineEnd
				continue
			}
			if inCppGuard {
				lineEnd := i
				for lineEnd < n && buf[lineEnd] != '\n' {
					lineEnd++
				}
				for k := i; k < lineEnd; k++ {
					buf[k] = ' '
				}
				i = lineEnd
				continue
			}
		}
		// C line comment //
		if i+1 < n && buf[i] == '/' && buf[i+1] == '/' {
			for i < n && buf[i] != '\n' {
				buf[i] = ' '
				i++
			}
			continue
		}
		// C block comment /* ... */
		if i+1 < n && buf[i] == '/' && buf[i+1] == '*' {
			buf[i] = ' '
			buf[i+1] = ' '
			i += 2
			for i < n {
				if i+1 < n && buf[i] == '*' && buf[i+1] == '/' {
					buf[i] = ' '
					buf[i+1] = ' '
					i += 2
					break
				}
				if buf[i] != '\n' {
					buf[i] = ' '
				}
				i++
			}
			continue
		}
		// String literal
		if buf[i] == '"' {
			buf[i] = ' '
			i++
			for i < n {
				if buf[i] == '\\' && i+1 < n {
					buf[i] = ' '
					buf[i+1] = ' '
					i += 2
					continue
				}
				c := buf[i]
				if c != '\n' {
					buf[i] = ' '
				}
				i++
				if c == '"' {
					break
				}
			}
			continue
		}
		i++
	}

	cleaned := string(buf)
	var hits []protoHit
	depth := 0
	stmtStart := 0
	hadBrace := false
	for idx := 0; idx < len(cleaned); idx++ {
		switch cleaned[idx] {
		case '{':
			depth++
			hadBrace = true
		case '}':
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				// End of a function definition or struct/enum body.
				// If it was a function definition (not followed by `;` typedef),
				// reset statement boundary.
				stmtStart = idx + 1
				hadBrace = false
			}
		case ';':
			if depth == 0 {
				stmt := cleaned[stmtStart:idx]
				if !hadBrace {
					if name, relOff, ok := parseCPrototype(stmt); ok {
						hits = append(hits, protoHit{name: name, offset: stmtStart + relOff})
					}
				}
				stmtStart = idx + 1
				hadBrace = false
			}
		}
	}
	return hits
}

// parseCPrototype extracts the function name from a single top-level C
// declaration statement (without trailing ';'). Returns false for typedefs,
// static declarations, variable declarations, or non-prototypes.
func parseCPrototype(stmt string) (string, int, bool) {
	trimmed := strings.TrimSpace(stmt)
	if trimmed == "" {
		return "", 0, false
	}
	// Must contain '(' and end with ')'.
	parenIdx := strings.IndexByte(stmt, '(')
	if parenIdx < 0 || !strings.HasSuffix(trimmed, ")") {
		return "", 0, false
	}
	// Reject typedefs and static declarations.
	prefix := strings.TrimSpace(stmt[:parenIdx])
	if prefix == "" {
		return "", 0, false
	}
	fields := tokenizeCDeclPrefix(prefix)
	if len(fields) < 2 {
		// Need at least a return type and a function name.
		return "", 0, false
	}
	for _, f := range fields {
		if f == "typedef" || f == "static" {
			return "", 0, false
		}
	}
	name := fields[len(fields)-1]
	if !cIdentRe.MatchString(name) || cKeywords[name] {
		return "", 0, false
	}
	// Reject function-pointer variables like `int (*fp)(int)`.
	if strings.Contains(stmt[parenIdx:], ")(") {
		return "", 0, false
	}
	relOff := strings.LastIndex(stmt[:parenIdx], name)
	if relOff < 0 {
		relOff = 0
	}
	return name, relOff, true
}

func tokenizeCDeclPrefix(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			cur.WriteByte(c)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func stripCCommentsLine(s string, inBlock bool) (string, bool) {
	var out strings.Builder
	i := 0
	for i < len(s) {
		if inBlock {
			if i+1 < len(s) && s[i] == '*' && s[i+1] == '/' {
				inBlock = false
				i += 2
			} else {
				i++
			}
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '/' {
			break
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			inBlock = true
			i += 2
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String(), inBlock
}

func readExports(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read exports file %s: %w", path, err)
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
		return nil, fmt.Errorf("failed to read exports file %s: %w", path, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}
