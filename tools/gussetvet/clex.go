package main

import (
	"go/ast"
	"go/token"
	"strings"
)

// cViolation describes a forbidden allocator symbol found by the pure-Go C
// lexical scanner.
type cViolation struct {
	line   int    // 1-based physical line number
	symbol string // "free" or "realloc"
}

// scanPreamble extracts the C preamble attached to each `import "C"` in file
// and scans it with the pure-Go C lexical scanner, mapping reported lines back
// to exact 1-based Go source file line numbers.
func scanPreamble(fset *token.FileSet, file *ast.File) []cViolation {
	var all []cViolation
	for _, doc := range cgoPreambles(file) {
		var lines []string
		var lineMap []int
		for _, c := range doc.List {
			startLine := fset.Position(c.Pos()).Line
			if strings.HasPrefix(c.Text, "//") {
				lines = append(lines, strings.TrimPrefix(c.Text, "//"))
				lineMap = append(lineMap, startLine)
				continue
			}
			body := c.Text
			if strings.HasPrefix(body, "/*") && strings.HasSuffix(body, "*/") && len(body) >= 4 {
				body = body[2 : len(body)-2]
			}
			parts := strings.Split(body, "\n")
			for i, p := range parts {
				lines = append(lines, p)
				lineMap = append(lineMap, startLine+i)
			}
		}
		if len(lines) == 0 {
			continue
		}
		hits := scanCSource(strings.Join(lines, "\n"))
		for _, h := range hits {
			srcLine := h.line
			if h.line >= 1 && h.line <= len(lineMap) {
				srcLine = lineMap[h.line-1]
			}
			all = append(all, cViolation{line: srcLine, symbol: h.symbol})
		}
	}
	return all
}

// cTokKind classifies the small subset of C tokens needed for R4 enforcement.
type cTokKind int

const (
	cTokNone cTokKind = iota
	cTokIdent
	cTokDot
	cTokArrow
	cTokOther
)

// scanCSource is a pure-Go C lexical scanner for R4 allocator-symmetry checks.
//
// It strips C line comments (// ...), block comments (/* ... */), string
// literals ("..."), character literals ('...'), #cgo directive lines, and
// #include <...> header names, while tracking exact 1-based physical line
// numbers across backslash-newline line splices.
//
// It flags any standalone `free` or `realloc` identifier reference (catching
// direct calls, multi-line `free\n(p)`, parenthesized `(free)(p)`, and
// function-pointer aliases such as `void (*fp)(void*) = free;`), while
// ignoring struct member accesses (`.free`, `->free`, `.realloc`, `->realloc`)
// and distinct identifiers such as `gusset_buf_free` or `gusset_status_free`.
//
// Known boundary: C preprocessor macro expansion of obfuscated macros (for
// example `#define DROP free` expanded elsewhere, or token-pasting `##`
// macros) is out of scope for this lexical scanner.
func scanCSource(src string) []cViolation {
	var violations []cViolation
	n := len(src)
	i := 0
	line := 1
	atLineStart := true
	prevTok := cTokNone

	// advanceLine moves past a '\n' (or "\r\n") and updates line tracking.
	skipLineSplice := func() bool {
		if i+1 < n && src[i] == '\\' && src[i+1] == '\n' {
			i += 2
			line++
			return true
		}
		if i+2 < n && src[i] == '\\' && src[i+1] == '\r' && src[i+2] == '\n' {
			i += 3
			line++
			return true
		}
		return false
	}

	// skipToEOL advances until an unescaped newline (leaving '\n' unconsumed).
	skipToEOL := func() {
		for i < n {
			if skipLineSplice() {
				continue
			}
			if src[i] == '\n' {
				return
			}
			i++
		}
	}

	for i < n {
		if skipLineSplice() {
			continue
		}
		ch := src[i]

		// Newline
		if ch == '\n' {
			i++
			line++
			atLineStart = true
			continue
		}

		// Horizontal whitespace
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\f' || ch == '\v' {
			i++
			continue
		}

		// C line comment: // ...
		if ch == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			skipToEOL()
			continue
		}

		// C block comment: /* ... */
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i < n {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// Preprocessor directive at start of line
		if ch == '#' && atLineStart {
			atLineStart = false
			i++ // consume '#'
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
			// Read directive name.
			dirStart := i
			for i < n && isCIdentCont(src[i]) {
				i++
			}
			dir := src[dirStart:i]
			switch dir {
			case "cgo":
				// Go cgo directive (#cgo CFLAGS:, #cgo noescape, etc.): skip line.
				skipToEOL()
				prevTok = cTokOther
				continue
			case "include", "include_next":
				// Skip <header.h> angle-bracket header names so `#include <free.h>`
				// is not tokenized as identifier `free`. Quoted headers are handled
				// by the string-literal branch below.
				for i < n && (src[i] == ' ' || src[i] == '\t') {
					i++
				}
				if i < n && src[i] == '<' {
					i++
					for i < n && src[i] != '>' && src[i] != '\n' {
						i++
					}
					if i < n && src[i] == '>' {
						i++
					}
				}
				prevTok = cTokOther
				continue
			default:
				prevTok = cTokOther
				continue
			}
		}

		atLineStart = false

		// String literal: "..." (including L"...", u"...", U"...", u8"...")
		if ch == '"' {
			i++
			for i < n {
				if skipLineSplice() {
					continue
				}
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '"' {
					i++
					break
				}
				if src[i] == '\n' {
					line++
					i++
					break
				}
				i++
			}
			prevTok = cTokOther
			continue
		}

		// Char literal: '...'
		if ch == '\'' {
			i++
			for i < n {
				if skipLineSplice() {
					continue
				}
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\'' {
					i++
					break
				}
				if src[i] == '\n' {
					line++
					i++
					break
				}
				i++
			}
			prevTok = cTokOther
			continue
		}

		// Identifier
		if isCIdentStart(ch) {
			tokLine := line
			var b strings.Builder
			for i < n {
				if skipLineSplice() {
					continue
				}
				if !isCIdentCont(src[i]) {
					break
				}
				b.WriteByte(src[i])
				i++
			}
			ident := b.String()
			if (ident == "free" || ident == "realloc") && prevTok != cTokDot && prevTok != cTokArrow {
				violations = append(violations, cViolation{line: tokLine, symbol: ident})
			}
			prevTok = cTokIdent
			continue
		}

		// Member access operators: '->' and '.'
		if ch == '-' && i+1 < n && src[i+1] == '>' {
			i += 2
			prevTok = cTokArrow
			continue
		}
		if ch == '.' {
			i++
			prevTok = cTokDot
			continue
		}

		// Any other byte / punctuator / digit
		i++
		prevTok = cTokOther
	}

	return violations
}

func isCIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isCIdentCont(b byte) bool {
	return isCIdentStart(b) || (b >= '0' && b <= '9')
}

// isCSourceExt reports whether path has a C/C++ source or header extension
// scanned under R4.
func isCSourceExt(path string) bool {
	switch strings.ToLower(filepathExt(path)) {
	case ".c", ".h", ".cc", ".cpp", ".hh":
		return true
	}
	return false
}

func filepathExt(path string) string {
	for i := len(path) - 1; i >= 0 && path[i] != '/' && path[i] != '\\'; i-- {
		if path[i] == '.' {
			return path[i:]
		}
	}
	return ""
}
