package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
)

type preambleSource struct {
	text  string
	lines []int // 1-based Go source line for each byte in text
}

type cTokenKind int

const (
	tokIdent cTokenKind = iota
	tokNumber
	tokString
	tokChar
	tokPunct
)

type cToken struct {
	kind cTokenKind
	text string
	line int
}

// buildPreambleSource joins all cgo preamble comment groups attached to
// `import "C"` in file, stripping the outer Go comment delimiters (`//` or
// `/* ... */`) while keeping an exact byte-offset-to-Go-source-line map.
func buildPreambleSource(fset *token.FileSet, file *ast.File) preambleSource {
	var buf strings.Builder
	var lines []int

	appendChunk := func(inner string, startPos token.Pos) {
		lastLine := fset.Position(startPos).Line
		for i := 0; i < len(inner); i++ {
			line := fset.Position(startPos + token.Pos(i)).Line
			buf.WriteByte(inner[i])
			lines = append(lines, line)
			lastLine = line
		}
		buf.WriteByte('\n')
		lines = append(lines, lastLine)
	}

	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := importDoc(file, imp)
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			switch {
			case strings.HasPrefix(c.Text, "//"):
				appendChunk(c.Text[2:], c.Pos()+2)
			case strings.HasPrefix(c.Text, "/*") && strings.HasSuffix(c.Text, "*/"):
				appendChunk(c.Text[2:len(c.Text)-2], c.Pos()+2)
			default:
				appendChunk(c.Text, c.Pos())
			}
		}
	}
	return preambleSource{text: buf.String(), lines: lines}
}

// spliceLineContinuations performs C translation phase 2 backslash-newline
// splicing while preserving each remaining byte's original Go source line.
func spliceLineContinuations(src preambleSource) preambleSource {
	var buf strings.Builder
	buf.Grow(len(src.text))
	lines := make([]int, 0, len(src.lines))
	for i := 0; i < len(src.text); {
		if src.text[i] == '\\' {
			if i+1 < len(src.text) && src.text[i+1] == '\n' {
				i += 2
				continue
			}
			if i+2 < len(src.text) && src.text[i+1] == '\r' && src.text[i+2] == '\n' {
				i += 3
				continue
			}
		}
		buf.WriteByte(src.text[i])
		lines = append(lines, src.lines[i])
		i++
	}
	return preambleSource{text: buf.String(), lines: lines}
}

// lexCPreamble tokenizes C preamble text with comments stripped, string and
// character literals parsed, and #cgo directive lines skipped.
func lexCPreamble(raw preambleSource) []cToken {
	src := spliceLineContinuations(raw)
	s := src.text
	n := len(s)
	var toks []cToken
	atLineStart := true

	for i := 0; i < n; {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\v' || ch == '\f' {
			i++
			continue
		}
		if ch == '\n' {
			atLineStart = true
			i++
			continue
		}
		// Skip #cgo directive lines (not C code).
		if atLineStart && strings.HasPrefix(s[i:], "#cgo") &&
			(i+4 == n || s[i+4] == ' ' || s[i+4] == '\t' || s[i+4] == '\n' || s[i+4] == '\r') {
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		atLineStart = false

		// C line comment.
		if ch == '/' && i+1 < n && s[i+1] == '/' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// C block comment.
		if ch == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// String literal.
		if ch == '"' {
			start := i
			line := src.lines[start]
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				i++
			}
			toks = append(toks, cToken{kind: tokString, text: s[start:i], line: line})
			continue
		}
		// Character literal.
		if ch == '\'' {
			start := i
			line := src.lines[start]
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '\'' {
					i++
					break
				}
				i++
			}
			toks = append(toks, cToken{kind: tokChar, text: s[start:i], line: line})
			continue
		}
		// Identifier.
		if isIdentStart(ch) {
			start := i
			line := src.lines[start]
			i++
			for i < n && isIdentCont(s[i]) {
				i++
			}
			toks = append(toks, cToken{kind: tokIdent, text: s[start:i], line: line})
			continue
		}
		// Number literal.
		if ch >= '0' && ch <= '9' {
			start := i
			line := src.lines[start]
			i++
			for i < n && (isIdentCont(s[i]) || s[i] == '.') {
				i++
			}
			toks = append(toks, cToken{kind: tokNumber, text: s[start:i], line: line})
			continue
		}
		// Two-char arrow operator for struct field access detection.
		if ch == '-' && i+1 < n && s[i+1] == '>' {
			toks = append(toks, cToken{kind: tokPunct, text: "->", line: src.lines[i]})
			i += 2
			continue
		}
		toks = append(toks, cToken{kind: tokPunct, text: s[i : i+1], line: src.lines[i]})
		i++
	}
	return toks
}

func isIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// buildCFileSource builds a preambleSource with 1-based line numbers for a
// standalone .c or .h file.
func buildCFileSource(text string) preambleSource {
	lines := make([]int, len(text))
	line := 1
	for i := 0; i < len(text); i++ {
		lines[i] = line
		if text[i] == '\n' {
			line++
		}
	}
	return preambleSource{text: text, lines: lines}
}

// scanPreambleR4 inspects the tokenized cgo preamble for R4 allocator
// violations: any reference or call to free (across comments, parentheses,
// newlines, line splices, or function-pointer aliases) and any realloc(..., 0).
func scanPreambleR4(rel string, fset *token.FileSet, file *ast.File) []string {
	src := buildPreambleSource(fset, file)
	if src.text == "" {
		return nil
	}
	return scanTokensR4(rel, lexCPreamble(src), "in a cgo preamble")
}

// scanCFileR4 inspects a standalone .c or .h file for R4 allocator violations
// using the same token-based rules as scanPreambleR4.
func scanCFileR4(rel, text string) []string {
	if text == "" {
		return nil
	}
	return scanTokensR4(rel, lexCPreamble(buildCFileSource(text)), "in C source")
}

func scanTokensR4(rel string, toks []cToken, where string) []string {
	var violations []string
	for i, tok := range toks {
		if tok.kind != tokIdent {
			continue
		}
		if i > 0 && isFieldOrTagContext(toks, i) {
			continue
		}
		switch tok.text {
		case "free":
			if isCallFollowing(toks, i) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R4: free() %s; Rust memory is released only by its own *_free export",
					rel, tok.line, where))
			} else {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R4: free reference %s; Rust memory is released only by its own *_free export",
					rel, tok.line, where))
			}
		case "realloc":
			args, ok := callArgsAfter(toks, i)
			if ok && len(args) == 2 && isZeroExpr(args[1]) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R4: realloc(..., 0) %s; Rust memory is released only by its own *_free export",
					rel, tok.line, where))
			}
		}
	}
	return violations
}

func isFieldOrTagContext(toks []cToken, idx int) bool {
	prev := toks[idx-1]
	if prev.kind == tokPunct && (prev.text == "." || prev.text == "->") {
		return true
	}
	if prev.kind == tokIdent && (prev.text == "struct" || prev.text == "union" || prev.text == "enum") {
		return true
	}
	// Field or variable declaration such as `int free;` (never a call or
	// function-pointer reference to libc free).
	if prev.kind == tokIdent && isExemptCSymbol(prev.text) &&
		idx+1 < len(toks) && toks[idx+1].kind == tokPunct && toks[idx+1].text == ";" {
		return true
	}
	return false
}

// isCallFollowing reports whether the identifier at idx is directly or
// parenthetically invoked, e.g. free(p) or (free)(p).
func isCallFollowing(toks []cToken, idx int) bool {
	j := idx + 1
	for j < len(toks) && toks[j].kind == tokPunct && toks[j].text == ")" {
		j++
	}
	return j < len(toks) && toks[j].kind == tokPunct && toks[j].text == "("
}

// callArgsAfter parses the top-level comma-separated argument token slices of a
// call expression following the identifier at idx (allowing closing parens for
// parenthesized callees like `(realloc)(p, 0)`).
func callArgsAfter(toks []cToken, idx int) ([][]cToken, bool) {
	j := idx + 1
	for j < len(toks) && toks[j].kind == tokPunct && toks[j].text == ")" {
		j++
	}
	if j >= len(toks) || toks[j].kind != tokPunct || toks[j].text != "(" {
		return nil, false
	}
	j++ // consume '('
	depth := 1
	var args [][]cToken
	var cur []cToken
	for j < len(toks) && depth > 0 {
		t := toks[j]
		if t.kind == tokPunct {
			switch t.text {
			case "(":
				depth++
				cur = append(cur, t)
			case ")":
				depth--
				if depth == 0 {
					if len(cur) > 0 || len(args) > 0 {
						args = append(args, cur)
					}
					return args, true
				}
				cur = append(cur, t)
			case ",":
				if depth == 1 {
					args = append(args, cur)
					cur = nil
				} else {
					cur = append(cur, t)
				}
			default:
				cur = append(cur, t)
			}
		} else {
			cur = append(cur, t)
		}
		j++
	}
	return nil, false
}

// isZeroExpr reports whether a C expression token slice is a constant zero
// size (including parenthesized forms like `(0)` and casts like `(size_t)0`).
func isZeroExpr(toks []cToken) bool {
	for len(toks) > 0 {
		// Strip matching outer parentheses: ( expr ).
		if len(toks) >= 2 && toks[0].kind == tokPunct && toks[0].text == "(" &&
			matchingCloseParen(toks, 0) == len(toks)-1 {
			toks = toks[1 : len(toks)-1]
			continue
		}
		// Strip leading C cast: ( type ) expr.
		if len(toks) >= 4 && toks[0].kind == tokPunct && toks[0].text == "(" {
			closeIdx := matchingCloseParen(toks, 0)
			if closeIdx > 1 && closeIdx < len(toks)-1 && isTypeTokens(toks[1:closeIdx]) {
				toks = toks[closeIdx+1:]
				continue
			}
		}
		// Strip leading unary + or -.
		if len(toks) >= 2 && toks[0].kind == tokPunct && (toks[0].text == "+" || toks[0].text == "-") {
			toks = toks[1:]
			continue
		}
		break
	}
	return len(toks) == 1 && toks[0].kind == tokNumber && isZeroNumber(toks[0].text)
}

func matchingCloseParen(toks []cToken, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == tokPunct {
			if toks[i].text == "(" {
				depth++
			} else if toks[i].text == ")" {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func isTypeTokens(toks []cToken) bool {
	for _, t := range toks {
		if t.kind == tokIdent {
			continue
		}
		if t.kind == tokPunct && t.text == "*" {
			continue
		}
		return false
	}
	return len(toks) > 0
}

func isZeroNumber(raw string) bool {
	s := strings.ToLower(raw)
	// Strip standard C integer suffixes (u, l, ll, ul, ull, lu, llu).
	for len(s) > 0 && (s[len(s)-1] == 'u' || s[len(s)-1] == 'l') {
		s = s[:len(s)-1]
	}
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0b") {
		s = s[2:]
		if s == "" {
			return false
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}
