// Package clex provides a C-token lexer for cgo preambles.
//
// It preserves exact go/token.Pos byte coordinates for every token inside
// `//` and `/* ... */` comments attached to `import "C"`, enabling accurate,
// comment- and string-aware R4 and R5 static checks without fragile regexes.
package clex

import (
	"go/ast"
	"go/token"
	"strings"
)

// Kind identifies the syntactic class of a C token.
type Kind int

const (
	TokEOF Kind = iota
	TokIdent
	TokNumber
	TokString
	TokChar
	TokPunct
	TokComment
	TokNewline
	TokHash // '#' starting a preprocessor directive
)

// Token is a single lexed C token with its exact start position in the Go FileSet.
type Token struct {
	Kind Kind
	Text string
	Pos  token.Pos
}

// Finding describes an R4 allocator-symmetry violation detected in a cgo preamble.
type Finding struct {
	Pos     token.Pos
	Message string
}

// Directive describes a single `#cgo` directive extracted from a cgo preamble.
type Directive struct {
	Pos  token.Pos
	Text string // normalized "#cgo ..." line
}

// segment is a contiguous slice of C source extracted from a Go comment,
// where byte i of text corresponds to basePos + token.Pos(i).
type segment struct {
	text    string
	basePos token.Pos
}

// preambleSegments extracts the raw C text segments from the doc comment(s)
// attached to `import "C"` in file, preserving exact Go token.Pos offsets.
func preambleSegments(file *ast.File) []segment {
	var segs []segment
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
			if strings.HasPrefix(c.Text, "//") {
				// Strip leading "//"; keep the rest of the line plus a synthetic newline.
				body := c.Text[2:]
				segs = append(segs, segment{
					text:    body,
					basePos: c.Pos() + 2,
				})
				segs = append(segs, segment{
					text:    "\n",
					basePos: c.Pos() + token.Pos(len(c.Text)),
				})
			} else if strings.HasPrefix(c.Text, "/*") && strings.HasSuffix(c.Text, "*/") && len(c.Text) >= 4 {
				body := c.Text[2 : len(c.Text)-2]
				segs = append(segs, segment{
					text:    body,
					basePos: c.Pos() + 2,
				})
				segs = append(segs, segment{
					text:    "\n",
					basePos: c.Pos() + token.Pos(len(c.Text)-2),
				})
			}
		}
	}
	return segs
}

// charPos holds one byte of logical C source along with its exact Go token.Pos.
type charPos struct {
	b   byte
	pos token.Pos
}

// flatten converts segments into a flat slice of (byte, token.Pos) pairs,
// splicing C backslash-newline line continuations as C phase 2 does.
func flatten(segs []segment) []charPos {
	total := 0
	for _, s := range segs {
		total += len(s.text)
	}
	raw := make([]charPos, 0, total)
	for _, s := range segs {
		for i := 0; i < len(s.text); i++ {
			raw = append(raw, charPos{b: s.text[i], pos: s.basePos + token.Pos(i)})
		}
	}
	// Phase 2: splice backslash followed by \n or \r\n.
	out := make([]charPos, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i].b == '\\' {
			if i+1 < len(raw) && raw[i+1].b == '\n' {
				i++
				continue
			}
			if i+2 < len(raw) && raw[i+1].b == '\r' && raw[i+2].b == '\n' {
				i += 2
				continue
			}
		}
		out = append(out, raw[i])
	}
	return out
}

// LexPreamble tokenizes all `import "C"` preambles in file into C tokens.
func LexPreamble(file *ast.File) []Token {
	return lexChars(flatten(preambleSegments(file)))
}

// LexString tokenizes raw C source starting at basePos (useful for unit tests).
func LexString(src string, basePos token.Pos) []Token {
	return lexChars(flatten([]segment{{text: src, basePos: basePos}}))
}

func lexChars(chars []charPos) []Token {
	var tokens []Token
	n := len(chars)
	i := 0
	atLineStart := true

	for i < n {
		c := chars[i].b
		pos := chars[i].pos

		// Horizontal whitespace.
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		// Newline.
		if c == '\n' {
			tokens = append(tokens, Token{Kind: TokNewline, Text: "\n", Pos: pos})
			atLineStart = true
			i++
			continue
		}

		// C line comment // ...
		if c == '/' && i+1 < n && chars[i+1].b == '/' {
			start := i
			i += 2
			for i < n && chars[i].b != '\n' {
				i++
			}
			tokens = append(tokens, Token{Kind: TokComment, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// C block comment /* ... */
		if c == '/' && i+1 < n && chars[i+1].b == '*' {
			start := i
			i += 2
			for i < n {
				if chars[i].b == '*' && i+1 < n && chars[i+1].b == '/' {
					i += 2
					break
				}
				i++
			}
			tokens = append(tokens, Token{Kind: TokComment, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// Preprocessor '#' at start of logical line.
		if c == '#' && atLineStart {
			tokens = append(tokens, Token{Kind: TokHash, Text: "#", Pos: pos})
			atLineStart = false
			i++
			continue
		}

		atLineStart = false

		// String literal "..."
		if c == '"' {
			start := i
			i++
			for i < n {
				if chars[i].b == '\\' && i+1 < n {
					i += 2
					continue
				}
				if chars[i].b == '"' {
					i++
					break
				}
				if chars[i].b == '\n' {
					break
				}
				i++
			}
			tokens = append(tokens, Token{Kind: TokString, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// Character literal '...'
		if c == '\'' {
			start := i
			i++
			for i < n {
				if chars[i].b == '\\' && i+1 < n {
					i += 2
					continue
				}
				if chars[i].b == '\'' {
					i++
					break
				}
				if chars[i].b == '\n' {
					break
				}
				i++
			}
			tokens = append(tokens, Token{Kind: TokChar, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// Identifier [A-Za-z_][A-Za-z0-9_]*
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentPart(chars[i].b) {
				i++
			}
			tokens = append(tokens, Token{Kind: TokIdent, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// Number literal [0-9][A-Za-z0-9_.]*
		if isDigit(c) {
			start := i
			i++
			for i < n && (isIdentPart(chars[i].b) || chars[i].b == '.') {
				i++
			}
			tokens = append(tokens, Token{Kind: TokNumber, Text: sliceText(chars[start:i]), Pos: pos})
			continue
		}

		// Two-character punctuation tokens relevant to C expressions.
		if i+1 < n {
			two := string([]byte{c, chars[i+1].b})
			switch two {
			case "->", "::", "##", "==", "!=", "<=", ">=", "&&", "||", "<<", ">>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=":
				tokens = append(tokens, Token{Kind: TokPunct, Text: two, Pos: pos})
				i += 2
				continue
			}
		}

		// Single-character punctuation.
		tokens = append(tokens, Token{Kind: TokPunct, Text: string(c), Pos: pos})
		i++
	}

	return tokens
}

func sliceText(chars []charPos) string {
	b := make([]byte, len(chars))
	for i, ch := range chars {
		b[i] = ch.b
	}
	return string(b)
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || isDigit(c)
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// ExtractDirectives returns all `#cgo ...` directives from `import "C"` preambles in file.
func ExtractDirectives(file *ast.File) []Directive {
	segs := preambleSegments(file)
	chars := flatten(segs)
	var out []Directive

	i := 0
	n := len(chars)
	for i < n {
		// Find start of line and skip leading horizontal whitespace.
		lineStart := i
		for i < n && (chars[i].b == ' ' || chars[i].b == '\t' || chars[i].b == '\r') {
			i++
		}
		if i >= n {
			break
		}
		// Find end of line.
		lineEnd := i
		for lineEnd < n && chars[lineEnd].b != '\n' {
			lineEnd++
		}
		if i < lineEnd {
			line := strings.TrimSpace(sliceText(chars[i:lineEnd]))
			// Strip optional leading "//" inside block comments? No: a "// #cgo ..."
			// inside a /* ... */ block comment is a C comment, NOT a #cgo directive!
			// cmd/cgo only accepts `#cgo ` directly (after Go comment stripping).
			if strings.HasPrefix(line, "#cgo ") {
				out = append(out, Directive{
					Pos:  chars[i].pos,
					Text: normalizeSpaces(line),
				})
			}
		}
		_ = lineStart
		i = lineEnd + 1
	}
	return out
}

func normalizeSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// ExtractTypedefs returns C typedef names declared in `import "C"` preambles.
// This allows syntax-only R5 checks to recognize user-defined C type conversions
// (e.g. `C.MyHandle(x)`) without needing cgo type-checking.
func ExtractTypedefs(file *ast.File) map[string]bool {
	tokens := filterCodeTokens(LexPreamble(file))
	typedefs := make(map[string]bool)
	for i := 0; i < len(tokens); i++ {
		if tokens[i].Kind != TokIdent || tokens[i].Text != "typedef" {
			continue
		}
		// Walk to the matching ';' at brace/paren depth 0, tracking the last identifier
		// before ';' (or inside a function-pointer typedef `(*Name)`).
		depthBrace := 0
		depthParen := 0
		lastIdent := ""
		for j := i + 1; j < len(tokens); j++ {
			t := tokens[j]
			if t.Kind == TokPunct {
				switch t.Text {
				case "{":
					depthBrace++
				case "}":
					if depthBrace > 0 {
						depthBrace--
					}
				case "(":
					depthParen++
				case ")":
					if depthParen > 0 {
						depthParen--
					}
				case ";":
					if depthBrace == 0 && depthParen == 0 {
						if lastIdent != "" {
							typedefs[lastIdent] = true
						}
						i = j
						goto nextTypedef
					}
				}
			} else if t.Kind == TokIdent && depthBrace == 0 {
				lastIdent = t.Text
			}
		}
	nextTypedef:
	}
	return typedefs
}

// ScanPreambleR4 inspects all `import "C"` preambles in file for R4 violations:
//   - any reference to `free` (direct calls, commented calls, parenthesized calls,
//     multi-line calls, function-pointer aliases, or `#define` macros)
//   - any zero-size `realloc(..., 0)` call
//
// C comments, string/char literals, `#cgo` directives, `#include` directives,
// struct member accesses (`x.free`, `x->free`), and distinct identifiers
// (`gusset_buf_free`) are not flagged.
func ScanPreambleR4(file *ast.File) []Finding {
	return ScanTokensR4(LexPreamble(file))
}

// ScanTokensR4 runs the R4 detector over a pre-lexed C token stream.
func ScanTokensR4(raw []Token) []Finding {
	code := filterCodeTokens(raw)
	var findings []Finding

	// Track whether we are inside a struct/union body so field declarations like
	// `struct Holder { int free; };` are not flagged as references to libc free.
	var braceStack []bool // true if this '{' opened a struct/union body
	pendingStruct := false

	for i := 0; i < len(code); i++ {
		tok := code[i]
		if tok.Kind == TokIdent && (tok.Text == "struct" || tok.Text == "union") {
			pendingStruct = true
			continue
		}
		if tok.Kind == TokPunct {
			switch tok.Text {
			case "{":
				braceStack = append(braceStack, pendingStruct)
				pendingStruct = false
			case "}":
				if len(braceStack) > 0 {
					braceStack = braceStack[:len(braceStack)-1]
				}
				pendingStruct = false
			case ";":
				pendingStruct = false
			}
			continue
		}
		if tok.Kind != TokIdent {
			continue
		}

		// Ignore struct/union member accesses: obj.free, obj->free.
		if i > 0 && code[i-1].Kind == TokPunct && (code[i-1].Text == "." || code[i-1].Text == "->") {
			continue
		}

		// Ignore struct/union field declarations: `struct S { int free; };`.
		inStruct := len(braceStack) > 0 && braceStack[len(braceStack)-1]
		if inStruct && i+1 < len(code) && code[i+1].Kind == TokPunct && code[i+1].Text == ";" {
			if i > 0 && ((code[i-1].Kind == TokIdent && code[i-1].Text != "return") ||
				(code[i-1].Kind == TokPunct && code[i-1].Text == "*")) {
				continue
			}
		}

		switch tok.Text {
		case "free":
			findings = append(findings, Finding{
				Pos:     tok.Pos,
				Message: "R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
			})
		case "realloc":
			if isZeroSizeRealloc(code, i) {
				findings = append(findings, Finding{
					Pos:     tok.Pos,
					Message: "R4: realloc(..., 0) in a cgo preamble acts as free(); Rust memory is released only by its own *_free export",
				})
			}
		}
	}

	return findings
}

// filterCodeTokens drops comments, newlines, and non-code preprocessor lines
// (`#cgo`, `#include`, `#pragma`, `#error`, `#warning`, `#line`, `#ifdef`,
// `#ifndef`, `#undef`, `#else`, `#endif`, `#if`, `#elif`).
// `#define` macro bodies ARE retained so macros expanding to `free` or
// `realloc(..., 0)` are analyzed just like C statements.
func filterCodeTokens(raw []Token) []Token {
	var out []Token
	n := len(raw)
	i := 0
	for i < n {
		tok := raw[i]
		if tok.Kind == TokComment || tok.Kind == TokNewline {
			i++
			continue
		}
		if tok.Kind == TokHash {
			// Find the directive keyword on this logical line.
			j := i + 1
			for j < n && raw[j].Kind == TokComment {
				j++
			}
			if j < n && raw[j].Kind == TokIdent && raw[j].Text == "define" {
				// Skip `#define <MACRO_NAME>` (and parameter list if function-like)
				// and keep the replacement list tokens!
				j++
				for j < n && raw[j].Kind == TokComment {
					j++
				}
				if j < n && raw[j].Kind == TokIdent {
					j++ // skip macro name
				}
				// Collect remaining tokens on this logical line (comments skipped).
				for j < n && raw[j].Kind != TokNewline {
					if raw[j].Kind != TokComment {
						out = append(out, raw[j])
					}
					j++
				}
				i = j + 1
				continue
			}
			// Skip the rest of non-define preprocessor directive line.
			for j < n && raw[j].Kind != TokNewline {
				j++
			}
			i = j + 1
			continue
		}
		out = append(out, tok)
		i++
	}
	return out
}

// isZeroSizeRealloc checks whether the `realloc` identifier at code[idx] is
// invoked (directly or parenthesized, e.g. `realloc(p, 0)` or `(realloc)(p, 0)`)
// with a second argument that is a zero constant expression (`0`, `0UL`, `0x0`,
// `(0)`, `(size_t)0`, etc.).
func isZeroSizeRealloc(code []Token, idx int) bool {
	// Advance past closing parens if `realloc` was parenthesized like `(realloc)(p, 0)`
	// or `(*realloc)(p, 0)`.
	j := idx + 1
	for j < len(code) && code[j].Kind == TokPunct && code[j].Text == ")" {
		j++
	}
	if j >= len(code) || code[j].Kind != TokPunct || code[j].Text != "(" {
		return false
	}
	// Parse arguments inside `(...)` at depth 1.
	depth := 1
	argStart := j + 1
	argIndex := 0
	var secondArg []Token
	for k := j + 1; k < len(code); k++ {
		t := code[k]
		if t.Kind == TokPunct {
			switch t.Text {
			case "(":
				depth++
			case ")":
				depth--
				if depth == 0 {
					if argIndex == 1 {
						secondArg = code[argStart:k]
					}
					return len(secondArg) > 0 && isZeroExpr(secondArg)
				}
			case ",":
				if depth == 1 {
					if argIndex == 1 {
						secondArg = code[argStart:k]
					}
					argIndex++
					argStart = k + 1
				}
			}
		}
	}
	return false
}

// isZeroExpr returns true if tokens represent an integer zero constant,
// optionally parenthesized or C-cast (e.g. `0`, `0u`, `0x0`, `(0)`, `(size_t)0`,
// `(unsigned long)(0)`).
func isZeroExpr(tokens []Token) bool {
	// Strip outer matching parentheses.
	for len(tokens) >= 2 && tokens[0].Kind == TokPunct && tokens[0].Text == "(" &&
		tokens[len(tokens)-1].Kind == TokPunct && tokens[len(tokens)-1].Text == ")" &&
		matchingCloseParen(tokens, 0) == len(tokens)-1 {
		tokens = tokens[1 : len(tokens)-1]
	}
	// Strip leading C casts like `(size_t)` or `(unsigned long)`.
	for len(tokens) >= 3 && tokens[0].Kind == TokPunct && tokens[0].Text == "(" {
		closeIdx := matchingCloseParen(tokens, 0)
		if closeIdx <= 1 || closeIdx >= len(tokens)-1 {
			break
		}
		if looksLikeTypeCast(tokens[1:closeIdx]) {
			tokens = tokens[closeIdx+1:]
			// Re-strip parens after cast, e.g. `(size_t)(0)`.
			for len(tokens) >= 2 && tokens[0].Kind == TokPunct && tokens[0].Text == "(" &&
				tokens[len(tokens)-1].Kind == TokPunct && tokens[len(tokens)-1].Text == ")" &&
				matchingCloseParen(tokens, 0) == len(tokens)-1 {
				tokens = tokens[1 : len(tokens)-1]
			}
			continue
		}
		break
	}
	// Optional unary `+` or `-` before zero.
	if len(tokens) == 2 && tokens[0].Kind == TokPunct && (tokens[0].Text == "+" || tokens[0].Text == "-") {
		tokens = tokens[1:]
	}
	if len(tokens) != 1 || tokens[0].Kind != TokNumber {
		return false
	}
	return isZeroNumberLiteral(tokens[0].Text)
}

func matchingCloseParen(tokens []Token, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(tokens); i++ {
		if tokens[i].Kind == TokPunct {
			if tokens[i].Text == "(" {
				depth++
			} else if tokens[i].Text == ")" {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func looksLikeTypeCast(inner []Token) bool {
	if len(inner) == 0 {
		return false
	}
	for _, t := range inner {
		if t.Kind == TokIdent {
			continue
		}
		if t.Kind == TokPunct && t.Text == "*" {
			continue
		}
		return false
	}
	return true
}

func isZeroNumberLiteral(s string) bool {
	// Strip integer suffixes (u, U, l, L).
	s = strings.TrimRight(s, "uUlL")
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		hex := s[2:]
		if hex == "" {
			return false
		}
		for i := 0; i < len(hex); i++ {
			if hex[i] != '0' {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(s, "0b") || strings.HasPrefix(s, "0B") {
		bin := s[2:]
		if bin == "" {
			return false
		}
		for i := 0; i < len(bin); i++ {
			if bin[i] != '0' {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}
