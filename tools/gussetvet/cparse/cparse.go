// Package cparse parses cgo preambles and sibling .c files using modernc.org/cc/v4
// (a pure-Go C99/C11 preprocessor and parser with no native libclang or C compiler
// runtime dependency). It expands local #define macros, builds a C call/reference
// graph across translation units, and detects R4 allocator violations (free/realloc)
// and R5 direct/transitive C trampolines to exported Rust symbols.
package cparse

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing/fstest"

	"modernc.org/cc/v4"
)

// RefKind describes how a C identifier is used.
type RefKind int

const (
	RefCall  RefKind = iota // Direct or parenthesized call: foo(...), (foo)(...)
	RefValue                // Value/function-pointer reference: fn = foo, &foo, return foo
	RefMacro                // Macro replacement list referencing a symbol: #define M free
)

// Ref records a reference to a C symbol at a specific source location.
type Ref struct {
	Symbol   string
	Caller   string // Enclosing C function name, or "" for file-scope / macro
	Filename string
	Line     int // 1-based line number in Filename
	Column   int // 1-based column number (may be 0 if unavailable)
	Kind     RefKind
}

// FuncDef records a C function definition in a preamble or .c file.
type FuncDef struct {
	Name     string
	Filename string
	Line     int
	Column   int
}

// Unit holds the extracted C AST facts from a single preamble or .c file.
type Unit struct {
	Filename     string
	Functions    map[string]FuncDef // defined C functions
	Edges        map[string][]Ref   // caller (func name or macro name) -> referenced symbols
	AllocRefs    []Ref              // R4: all references to free or realloc
	GlobalRefs   []Ref              // file-scope references (e.g. function pointer initializers)
	MacroDefs    map[string]FuncDef // local #define macro definitions
	UsedFallback bool               // true if strict C parse failed and token fallback ran
	ParseErr     error              // error from modernc.org/cc/v4 if UsedFallback is true
}

// Graph merges one or more Units (all preambles and sibling .c files in a package)
// so transitive trampolines across files/preambles are resolved together.
type Graph struct {
	Functions  map[string]FuncDef
	Edges      map[string][]Ref
	AllocRefs  []Ref
	GlobalRefs []Ref
	MacroDefs  map[string]FuncDef
}

// Trampoline describes a C function or macro that directly or transitively
// calls/references an exported Rust symbol.
type Trampoline struct {
	Name   string   // C function or macro name
	Def    FuncDef  // where the trampoline is defined
	Export string   // the reached export symbol
	Chain  []string // call chain from Name to Export, e.g. ["wrapper", "helper", "gusset_submit"]
	Site   Ref      // the call/ref site along the first hop (or export call)
}

// Merge combines multiple parsed Units into a single package-level Graph.
func Merge(units ...*Unit) *Graph {
	g := &Graph{
		Functions: make(map[string]FuncDef),
		Edges:     make(map[string][]Ref),
		MacroDefs: make(map[string]FuncDef),
	}
	for _, u := range units {
		if u == nil {
			continue
		}
		for k, v := range u.Functions {
			if _, exists := g.Functions[k]; !exists {
				g.Functions[k] = v
			}
		}
		for k, v := range u.MacroDefs {
			if _, exists := g.MacroDefs[k]; !exists {
				g.MacroDefs[k] = v
			}
		}
		for caller, refs := range u.Edges {
			g.Edges[caller] = append(g.Edges[caller], refs...)
		}
		g.AllocRefs = append(g.AllocRefs, u.AllocRefs...)
		g.GlobalRefs = append(g.GlobalRefs, u.GlobalRefs...)
	}
	return g
}

// FindTrampolines returns all C functions and macros in g that directly or
// transitively call or reference any symbol in exports.
func (g *Graph) FindTrampolines(exports map[string]bool) []Trampoline {
	if g == nil || len(exports) == 0 {
		return nil
	}
	// Collect all candidate roots: defined functions and local macros.
	type candidate struct {
		name string
		def  FuncDef
	}
	var roots []candidate
	for name, def := range g.Functions {
		if !exports[name] {
			roots = append(roots, candidate{name: name, def: def})
		}
	}
	for name, def := range g.MacroDefs {
		if !exports[name] {
			if _, isFn := g.Functions[name]; !isFn {
				roots = append(roots, candidate{name: name, def: def})
			}
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].def.Filename != roots[j].def.Filename {
			return roots[i].def.Filename < roots[j].def.Filename
		}
		if roots[i].def.Line != roots[j].def.Line {
			return roots[i].def.Line < roots[j].def.Line
		}
		return roots[i].name < roots[j].name
	})

	var out []Trampoline
	for _, root := range roots {
		// BFS to find shortest path from root.name to any export symbol.
		type queueItem struct {
			node  string
			chain []string
			site  Ref
		}
		visited := map[string]bool{root.name: true}
		queue := []queueItem{{node: root.name, chain: []string{root.name}}}
		found := false
		for len(queue) > 0 && !found {
			cur := queue[0]
			queue = queue[1:]
			for _, edge := range g.Edges[cur.node] {
				next := edge.Symbol
				site := cur.site
				if len(cur.chain) == 1 {
					site = edge
				}
				if exports[next] {
					chain := append(append([]string(nil), cur.chain...), next)
					out = append(out, Trampoline{
						Name:   root.name,
						Def:    root.def,
						Export: next,
						Chain:  chain,
						Site:   site,
					})
					found = true
					break
				}
				if !visited[next] {
					if _, hasEdges := g.Edges[next]; hasEdges {
						visited[next] = true
						chain := append(append([]string(nil), cur.chain...), next)
						queue = append(queue, queueItem{node: next, chain: chain, site: site})
					}
				}
			}
		}
	}
	return out
}

// ParseOptions configures C parsing for a preamble or .c file.
type ParseOptions struct {
	// IncludeDirs are local directories searched for #include "...".
	IncludeDirs []string
	// LineOffset is added to 1-based line numbers reported by the parser
	// (used to map cgo preamble lines back to the enclosing .go file).
	LineOffset int
}

// ParsePreamble parses the C source extracted from an `import "C"` preamble.
// Any `#cgo` directive lines are blanked out (preserving 1:1 line numbering)
// before preprocessing with modernc.org/cc/v4.
func ParsePreamble(filename, src string, opts ParseOptions) *Unit {
	cleaned := blankCgoDirectives(src)
	return parseC(filename, cleaned, opts)
}

// ParseFile parses a sibling .c file on disk.
func ParseFile(path string, opts ParseOptions) (*Unit, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	hasDir := false
	for _, d := range opts.IncludeDirs {
		if d == dir {
			hasDir = true
			break
		}
	}
	if !hasDir {
		opts.IncludeDirs = append([]string{dir}, opts.IncludeDirs...)
	}
	return parseC(path, string(data), opts), nil
}

// blankCgoDirectives replaces `#cgo ...` lines with empty lines so line numbers
// stay identical to the original preamble.
func blankCgoDirectives(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "#cgo ") || trimmed == "#cgo" {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// isAllocForbidden reports whether sym is a forbidden C allocator function (R4).
func isAllocForbidden(sym string) bool {
	return sym == "free" || sym == "realloc"
}

func parseC(filename, src string, opts ParseOptions) *Unit {
	u := &Unit{
		Filename:  filename,
		Functions: make(map[string]FuncDef),
		Edges:     make(map[string][]Ref),
		MacroDefs: make(map[string]FuncDef),
	}

	ast, err := parseWithCC(filename, src, opts.IncludeDirs, false)
	if err != nil {
		// Retry with unresolved #include lines blanked out (preserving line numbers).
		ast, err = parseWithCC(filename, blankUnresolvedIncludes(src, opts.IncludeDirs), opts.IncludeDirs, false)
	}
	if err != nil {
		// Retry with all #include lines blanked out in case a local header had vendor extensions.
		ast, err = parseWithCC(filename, blankAllIncludes(src), opts.IncludeDirs, true)
	}
	if err != nil || ast == nil {
		// Deterministic pure-Go fallback: expand local #define macros and scan C tokens/calls.
		u.UsedFallback = true
		u.ParseErr = err
		parseFallback(u, src, opts.LineOffset)
		return u
	}

	extractFromCC(u, ast, filename, opts.LineOffset)
	return u
}

func defaultABI() *cc.ABI {
	abi, err := cc.NewABI("linux", "amd64")
	if err != nil {
		return nil
	}
	return abi
}

func parseWithCC(filename, src string, includeDirs []string, onlyStubs bool) (*cc.AST, error) {
	vfs := newHybridFS(includeDirs, onlyStubs)
	cfg := &cc.Config{
		ABI:             defaultABI(),
		FS:              vfs,
		FSOnly:          true,
		IncludePaths:    []string{"@", "local", "sys"},
		SysIncludePaths: []string{"sys", "local"},
		ExpansionLimit:  1_000_000,
	}
	// Predefine standard types in a preamble source so snippets without #include <stdint.h>
	// or <stddef.h> still parse cleanly as valid C.
	sources := []cc.Source{
		{Name: "<predefined>", Value: predefinedMacros},
		{Name: "<prelude>", Value: builtinPrelude},
		{Name: filename, Value: src},
	}
	return cc.Parse(cfg, sources)
}

func extractFromCC(u *Unit, ast *cc.AST, filename string, lineOffset int) {
	// 1. Inspect local #define macros defined in filename.
	if ast.Macros != nil {
		// Sort macro names for determinism.
		names := make([]string, 0, len(ast.Macros))
		for name, m := range ast.Macros {
			if m == nil || m.Position().Filename != filename {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			m := ast.Macros[name]
			mpos := m.Position()
			line := mpos.Line + lineOffset
			u.MacroDefs[name] = FuncDef{
				Name:     name,
				Filename: filename,
				Line:     line,
				Column:   mpos.Column,
			}
			paramSet := make(map[string]bool, len(m.Params))
			for _, p := range m.Params {
				paramSet[p.SrcStr()] = true
			}
			seenInMacro := make(map[string]bool)
			for _, tok := range m.ReplacementList() {
				sym := tok.SrcStr()
				if !isCIdent(sym) || paramSet[sym] || isCKeyword(sym) || seenInMacro[sym] {
					continue
				}
				seenInMacro[sym] = true
				ref := Ref{
					Symbol:   sym,
					Caller:   name,
					Filename: filename,
					Line:     line,
					Column:   mpos.Column,
					Kind:     RefMacro,
				}
				u.Edges[name] = append(u.Edges[name], ref)
				if isAllocForbidden(sym) {
					u.AllocRefs = append(u.AllocRefs, ref)
				}
			}
		}
	}

	// 2. Walk external declarations in the translation unit.
	for tu := ast.TranslationUnit; tu != nil; tu = tu.TranslationUnit {
		ed := tu.ExternalDeclaration
		if ed == nil {
			continue
		}
		switch ed.Case {
		case cc.ExternalDeclarationFuncDef:
			fn := ed.FunctionDefinition
			if fn == nil || fn.Declarator == nil {
				continue
			}
			fnPos := fn.Position()
			if fnPos.Filename != filename {
				continue
			}
			fnName := fn.Declarator.Name()
			if fnName == "" {
				continue
			}
			u.Functions[fnName] = FuncDef{
				Name:     fnName,
				Filename: filename,
				Line:     fnPos.Line + lineOffset,
				Column:   fnPos.Column,
			}
			locals := collectLocalNames(fn)
			walkFunctionBody(u, fnName, fn.CompoundStatement, locals, filename, lineOffset)

		case cc.ExternalDeclarationDecl:
			decl := ed.Declaration
			if decl == nil || decl.Position().Filename != filename {
				continue
			}
			walkFileScopeDecl(u, decl, filename, lineOffset)
		}
	}
}

// collectLocalNames gathers parameter names and local variable names declared
// inside fn so local shadowing (e.g. `int free = 0;`) does not false-positive.
func collectLocalNames(fn *cc.FunctionDefinition) map[string]bool {
	locals := make(map[string]bool)
	// Parameter names from fn.Declarator
	walkReflect(fn.Declarator, func(n any) bool {
		if pd, ok := n.(*cc.ParameterDeclaration); ok && pd.Declarator != nil {
			if name := pd.Declarator.Name(); name != "" {
				locals[name] = true
			}
		}
		return true
	})
	// Local variable declarations inside body
	walkReflect(fn.CompoundStatement, func(n any) bool {
		if id, ok := n.(*cc.InitDeclarator); ok && id.Declarator != nil {
			if name := id.Declarator.Name(); name != "" {
				locals[name] = true
			}
		}
		return true
	})
	return locals
}

func walkFunctionBody(u *Unit, fnName string, body *cc.CompoundStatement, locals map[string]bool, filename string, lineOffset int) {
	if body == nil {
		return
	}
	// Track PrimaryExpressions that are the direct callee of a PostfixExpressionCall
	// so we can tag them RefCall vs RefValue.
	callIdents := make(map[*cc.PrimaryExpression]bool)
	walkReflect(body, func(n any) bool {
		pe, ok := n.(*cc.PostfixExpression)
		if !ok || pe.Case != cc.PostfixExpressionCall {
			return true
		}
		if ident := unwrapCalleeIdent(pe.PostfixExpression); ident != nil {
			callIdents[ident] = true
		}
		return true
	})

	walkReflect(body, func(n any) bool {
		pe, ok := n.(*cc.PrimaryExpression)
		if !ok || pe.Case != cc.PrimaryExpressionIdent {
			return true
		}
		sym := pe.Token.SrcStr()
		if sym == "" || locals[sym] {
			return true
		}
		pos := pe.Position()
		if pos.Filename != filename {
			// If expanded from a macro in filename, cc.Token.Position() is the
			// expansion site in filename; skip symbols purely inside included headers.
			return true
		}
		kind := RefValue
		if callIdents[pe] {
			kind = RefCall
		}
		ref := Ref{
			Symbol:   sym,
			Caller:   fnName,
			Filename: filename,
			Line:     pos.Line + lineOffset,
			Column:   pos.Column,
			Kind:     kind,
		}
		u.Edges[fnName] = append(u.Edges[fnName], ref)
		if isAllocForbidden(sym) {
			u.AllocRefs = append(u.AllocRefs, ref)
		}
		return true
	})
}

func walkFileScopeDecl(u *Unit, decl *cc.Declaration, filename string, lineOffset int) {
	walkReflect(decl, func(n any) bool {
		id, ok := n.(*cc.InitDeclarator)
		if !ok || id.Initializer == nil {
			return true
		}
		varName := ""
		if id.Declarator != nil {
			varName = id.Declarator.Name()
		}
		walkReflect(id.Initializer, func(inner any) bool {
			pe, ok := inner.(*cc.PrimaryExpression)
			if !ok || pe.Case != cc.PrimaryExpressionIdent {
				return true
			}
			sym := pe.Token.SrcStr()
			if sym == "" {
				return true
			}
			pos := pe.Position()
			if pos.Filename != filename {
				return true
			}
			ref := Ref{
				Symbol:   sym,
				Caller:   varName,
				Filename: filename,
				Line:     pos.Line + lineOffset,
				Column:   pos.Column,
				Kind:     RefValue,
			}
			u.GlobalRefs = append(u.GlobalRefs, ref)
			if varName != "" {
				u.Edges[varName] = append(u.Edges[varName], ref)
			}
			if isAllocForbidden(sym) {
				u.AllocRefs = append(u.AllocRefs, ref)
			}
			return true
		})
		return false
	})
}

// unwrapCalleeIdent extracts the underlying PrimaryExpressionIdent from a call
// target, peeling off arbitrary parentheses like `(free)(p)` or `((fn))(p)` and
// unary `*` / `&` like `(*free)(p)`.
func unwrapCalleeIdent(expr cc.ExpressionNode) *cc.PrimaryExpression {
	for expr != nil {
		switch e := expr.(type) {
		case *cc.PostfixExpression:
			if e.Case == cc.PostfixExpressionPrimary {
				expr = e.PrimaryExpression
				continue
			}
			return nil
		case *cc.PrimaryExpression:
			switch e.Case {
			case cc.PrimaryExpressionIdent:
				return e
			case cc.PrimaryExpressionExpr:
				expr = e.ExpressionList
				continue
			}
			return nil
		case *cc.ExpressionList:
			if e.ExpressionList == nil {
				expr = e.AssignmentExpression
				continue
			}
			return nil
		case *cc.UnaryExpression:
			switch e.Case {
			case cc.UnaryExpressionPostfix:
				expr = e.PostfixExpression
				continue
			case cc.UnaryExpressionDeref, cc.UnaryExpressionAddrof:
				expr = e.CastExpression
				continue
			}
			return nil
		case *cc.CastExpression:
			if e.Case == cc.CastExpressionUnary {
				expr = e.UnaryExpression
				continue
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// walkReflect recursively visits every cc AST node reachable from root.
func walkReflect(root any, fn func(any) bool) {
	if root == nil {
		return
	}
	visited := make(map[uintptr]bool)
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				visit(v.Elem())
			}
		case reflect.Pointer:
			if v.IsNil() {
				return
			}
			ptr := v.Pointer()
			if visited[ptr] {
				return
			}
			visited[ptr] = true
			if !fn(v.Interface()) {
				return
			}
			elem := v.Elem()
			if elem.Kind() == reflect.Struct {
				for i := 0; i < elem.NumField(); i++ {
					f := elem.Field(i)
					if !f.CanInterface() {
						continue
					}
					// Skip Token values (no child AST nodes) and Scope/Type metadata.
					ft := f.Type()
					if ft == tokenType || ft == scopePtrType {
						continue
					}
					visit(f)
				}
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				visit(v.Index(i))
			}
		}
	}
	visit(reflect.ValueOf(root))
}

var (
	tokenType    = reflect.TypeOf(cc.Token{})
	scopePtrType = reflect.TypeOf((*cc.Scope)(nil))
)

// hybridFS resolves #include headers from local includeDirs first and then
// from built-in standard C stub headers so no host C toolchain is required.
type hybridFS struct {
	includeDirs []string
	onlyStubs   bool
	stubs       fstest.MapFS
}

func newHybridFS(includeDirs []string, onlyStubs bool) *hybridFS {
	return &hybridFS{
		includeDirs: includeDirs,
		onlyStubs:   onlyStubs,
		stubs:       stdStubHeaders,
	}
}

func (h *hybridFS) Open(name string) (fs.File, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	// Strip virtual search path prefixes added by cc.Config.IncludePaths.
	rel := clean
	for _, prefix := range []string{"local/", "sys/", "@/"} {
		if strings.HasPrefix(rel, prefix) {
			rel = strings.TrimPrefix(rel, prefix)
			break
		}
	}

	if !h.onlyStubs {
		// Direct path if absolute or relative to any includeDir.
		if filepath.IsAbs(name) {
			if f, err := os.Open(name); err == nil {
				return f, nil
			}
		}
		for _, dir := range h.includeDirs {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, filepath.FromSlash(rel))
			if f, err := os.Open(candidate); err == nil {
				return f, nil
			}
		}
	}

	if f, err := h.stubs.Open(rel); err == nil {
		return f, nil
	}
	return nil, fs.ErrNotExist
}

func blankUnresolvedIncludes(src string, includeDirs []string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if !strings.HasPrefix(trimmed, "#include") {
			continue
		}
		hdr := extractIncludePath(trimmed)
		if hdr == "" {
			continue
		}
		if _, ok := stdStubHeaders[hdr]; ok {
			continue
		}
		found := false
		for _, dir := range includeDirs {
			if dir != "" {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(hdr))); err == nil {
					found = true
					break
				}
			}
		}
		if !found {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func blankAllIncludes(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#include") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func extractIncludePath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "#include"))
	if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '<') {
		end := byte('"')
		if rest[0] == '<' {
			end = '>'
		}
		if idx := strings.IndexByte(rest[1:], end); idx >= 0 {
			return rest[1 : 1+idx]
		}
	}
	return ""
}

const predefinedMacros = `
#define __SIZE_TYPE__ unsigned long
#define __PTRDIFF_TYPE__ long
#define __WCHAR_TYPE__ int
#define __CHAR_BIT__ 8
#define __SIZEOF_POINTER__ 8
#define __SIZEOF_LONG__ 8
#define __SIZEOF_INT__ 4
#define __STDC__ 1
#define __STDC_VERSION__ 201112L
`

const builtinPrelude = `
typedef int __predefined_declarator;
typedef unsigned char uint8_t;
typedef signed char int8_t;
typedef unsigned short uint16_t;
typedef short int16_t;
typedef unsigned int uint32_t;
typedef int int32_t;
typedef unsigned long long uint64_t;
typedef long long int64_t;
typedef unsigned long size_t;
typedef long ssize_t;
typedef long ptrdiff_t;
typedef unsigned long uintptr_t;
typedef long intptr_t;
typedef _Bool bool;
#define true 1
#define false 0
#ifndef NULL
#define NULL ((void*)0)
#endif
void *malloc(size_t size);
void *calloc(size_t nmemb, size_t size);
void *realloc(void *ptr, size_t size);
void free(void *ptr);
void *memcpy(void *dst, const void *src, size_t n);
void *memset(void *s, int c, size_t n);
`

var stdStubHeaders = fstest.MapFS{
	"stdlib.h":    {Data: []byte("/* stub stdlib.h */\n")},
	"stdint.h":    {Data: []byte("/* stub stdint.h */\n")},
	"stddef.h":    {Data: []byte("/* stub stddef.h */\n")},
	"stdbool.h":   {Data: []byte("/* stub stdbool.h */\n")},
	"stdio.h":     {Data: []byte("typedef struct _IO_FILE FILE;\nint printf(const char *fmt, ...);\n")},
	"string.h":    {Data: []byte("size_t strlen(const char *s);\nint strcmp(const char *a, const char *b);\n")},
	"errno.h":     {Data: []byte("extern int errno;\n")},
	"limits.h":    {Data: []byte("#define INT_MAX 2147483647\n")},
	"inttypes.h":  {Data: []byte("/* stub inttypes.h */\n")},
	"sys/types.h": {Data: []byte("typedef int pid_t;\n")},
	"unistd.h":    {Data: []byte("int close(int fd);\n")},
	"pthread.h":   {Data: []byte("typedef unsigned long pthread_t;\n")},
	"assert.h":    {Data: []byte("#define assert(x) ((void)0)\n")},
}

func isCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
	}
	return true
}

var cKeywords = map[string]bool{
	"auto": true, "break": true, "case": true, "char": true, "const": true,
	"continue": true, "default": true, "do": true, "double": true, "else": true,
	"enum": true, "extern": true, "float": true, "for": true, "goto": true,
	"if": true, "inline": true, "int": true, "long": true, "register": true,
	"restrict": true, "return": true, "short": true, "signed": true, "sizeof": true,
	"static": true, "struct": true, "switch": true, "typedef": true, "union": true,
	"unsigned": true, "void": true, "volatile": true, "while": true,
	"_Bool": true, "_Complex": true, "_Imaginary": true, "NULL": true,
	"true": true, "false": true, "bool": true,
	"uint8_t": true, "int8_t": true, "uint16_t": true, "int16_t": true,
	"uint32_t": true, "int32_t": true, "uint64_t": true, "int64_t": true,
	"size_t": true, "ssize_t": true, "uintptr_t": true, "intptr_t": true,
}

func isCKeyword(s string) bool { return cKeywords[s] }

// parseFallback is a deterministic pure-Go fallback used only when a C file
// cannot be parsed by modernc.org/cc/v4 (e.g. unresolvable vendor typedefs).
// It strips comments/strings, expands simple #define macros, tracks brace depth
// to identify function definitions, and records free/realloc and call-graph refs.
func parseFallback(u *Unit, src string, lineOffset int) {
	type macro struct {
		body string
		line int
	}
	macros := make(map[string]macro)
	lines := strings.Split(src, "\n")
	for idx, raw := range lines {
		lineNo := idx + 1 + lineOffset
		t := strings.TrimSpace(raw)
		if !strings.HasPrefix(t, "#define ") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "#define "))
		// Extract macro name (stopping at space or '(')
		end := 0
		for end < len(rest) && (isIdentByte(rest[end])) {
			end++
		}
		name := rest[:end]
		if !isCIdent(name) {
			continue
		}
		body := strings.TrimSpace(rest[end:])
		if strings.HasPrefix(body, "(") {
			if closeIdx := strings.IndexByte(body, ')'); closeIdx >= 0 {
				body = strings.TrimSpace(body[closeIdx+1:])
			}
		}
		macros[name] = macro{body: body, line: lineNo}
		u.MacroDefs[name] = FuncDef{Name: name, Filename: u.Filename, Line: lineNo}
		for _, tok := range scanIdents(body) {
			if isCKeyword(tok) {
				continue
			}
			ref := Ref{Symbol: tok, Caller: name, Filename: u.Filename, Line: lineNo, Kind: RefMacro}
			u.Edges[name] = append(u.Edges[name], ref)
			if isAllocForbidden(tok) {
				u.AllocRefs = append(u.AllocRefs, ref)
			}
		}
	}

	// Strip comments and string literals while keeping newlines intact.
	stripped := stripCCommentsAndStrings(src)
	sLines := strings.Split(stripped, "\n")
	braceDepth := 0
	curFunc := ""
	for idx, l := range sLines {
		lineNo := idx + 1 + lineOffset
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") {
			continue
		}
		if braceDepth == 0 && strings.Contains(l, "(") && strings.Contains(l, "{") {
			if fn := guessFuncName(l); fn != "" {
				curFunc = fn
				u.Functions[fn] = FuncDef{Name: fn, Filename: u.Filename, Line: lineNo}
			}
		}
		// Scan identifiers on this line (avoiding member accesses `.ident` / `->ident`).
		for _, tok := range scanNonMemberIdents(l) {
			if isCKeyword(tok) || tok == curFunc {
				continue
			}
			// Expand macro one level if defined locally.
			targets := []string{tok}
			if m, ok := macros[tok]; ok {
				targets = append(targets, scanIdents(m.body)...)
			}
			for _, sym := range targets {
				if isCKeyword(sym) {
					continue
				}
				ref := Ref{Symbol: sym, Caller: curFunc, Filename: u.Filename, Line: lineNo, Kind: RefValue}
				if curFunc != "" {
					u.Edges[curFunc] = append(u.Edges[curFunc], ref)
				} else {
					u.GlobalRefs = append(u.GlobalRefs, ref)
				}
				if isAllocForbidden(sym) {
					u.AllocRefs = append(u.AllocRefs, ref)
				}
			}
		}
		for i := 0; i < len(l); i++ {
			if l[i] == '{' {
				braceDepth++
			} else if l[i] == '}' {
				braceDepth--
				if braceDepth <= 0 {
					braceDepth = 0
					curFunc = ""
				}
			}
		}
	}
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func scanIdents(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if isIdentByte(s[i]) && !(s[i] >= '0' && s[i] <= '9') {
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			out = append(out, s[i:j])
			i = j
		} else {
			i++
		}
	}
	return out
}

func scanNonMemberIdents(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if isIdentByte(s[i]) && !(s[i] >= '0' && s[i] <= '9') {
			prev := i - 1
			for prev >= 0 && (s[prev] == ' ' || s[prev] == '\t') {
				prev--
			}
			isMember := false
			if prev >= 0 && s[prev] == '.' {
				isMember = true
			} else if prev >= 1 && s[prev] == '>' && s[prev-1] == '-' {
				isMember = true
			}
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			if !isMember {
				out = append(out, s[i:j])
			}
			i = j
		} else {
			i++
		}
	}
	return out
}

func guessFuncName(line string) string {
	paren := strings.IndexByte(line, '(')
	if paren <= 0 {
		return ""
	}
	before := strings.TrimSpace(line[:paren])
	parts := scanIdents(before)
	if len(parts) == 0 {
		return ""
	}
	cand := parts[len(parts)-1]
	if isCKeyword(cand) {
		return ""
	}
	return cand
}

func stripCCommentsAndStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); i++ {
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				b.WriteByte('\n')
			}
			continue
		}
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			i++ // skip '/'
			continue
		}
		if src[i] == '"' || src[i] == '\'' {
			q := src[i]
			b.WriteByte(' ')
			i++
			for i < len(src) && src[i] != q {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			continue
		}
		b.WriteByte(src[i])
	}
	return b.String()
}

// FormatChain formats a trampoline call chain like "a -> b -> gusset_submit".
func FormatChain(chain []string) string {
	return strings.Join(chain, " -> ")
}

// String formats a Ref for diagnostic messages.
func (r Ref) String() string {
	return fmt.Sprintf("%s:%d: %s", r.Filename, r.Line, r.Symbol)
}
