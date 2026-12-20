package main

import (
	"go/ast"
	"go/token"
	"strings"
)

type cTokenKind int

const (
	cTokIdent cTokenKind = iota
	cTokNumber
	cTokString
	cTokPunct
)

type cToken struct {
	kind         cTokenKind
	text         string
	line         int
	inDefineBody bool
}

type cViolation struct {
	line int
	sym  string
}

// preambleCSource extracts the C source text from comments attached to
// `import "C"` in file, stripping Go's comment delimiters and replacing `#cgo`
// directive lines with blank lines so line numbers stay aligned. It returns the
// assembled C source and a 0-based lineMap mapping each logical line index to
// its 1-based line number in the Go file.
func preambleCSource(fset *token.FileSet, file *ast.File) (string, []int) {
	var b strings.Builder
	var lineMap []int
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := importDoc(file, imp)
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			pos := c.Pos()
			raw := c.Text
			if strings.HasPrefix(raw, "/*") && strings.HasSuffix(raw, "*/") {
				inner := raw[2 : len(raw)-2]
				lines := strings.Split(inner, "\n")
				for i, l := range lines {
					lineNum := fset.Position(pos).Line
					lineMap = append(lineMap, lineNum)
					if isCgoDirectiveLine(l) {
						b.WriteByte('\n')
					} else {
						b.WriteString(l)
						b.WriteByte('\n')
					}
					if i == 0 {
						// Account for the leading "/*" on the first line.
						pos += token.Pos(2 + len(l) + 1)
					} else if i+1 < len(lines) {
						pos += token.Pos(len(l) + 1)
					}
				}
			} else if strings.HasPrefix(raw, "//") {
				l := strings.TrimPrefix(raw, "//")
				lineMap = append(lineMap, fset.Position(pos).Line)
				if isCgoDirectiveLine(l) {
					b.WriteByte('\n')
				} else {
					b.WriteString(l)
					b.WriteByte('\n')
				}
			}
		}
	}
	return b.String(), lineMap
}

func isCgoDirectiveLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "#cgo ") || strings.HasPrefix(trimmed, "#cgo\t")
}

// tokenizeC lexes C source into identifiers, numbers, string placeholders, and
// punctuation, stripping C line comments, block comments, string literal
// contents, and character literals. When lineMap is non-nil, logical line index
// i is mapped to lineMap[i]; otherwise 1-based line numbers are used.
func tokenizeC(src string, lineMap []int) []cToken {
	lineOf := func(idx int) int {
		if lineMap != nil && idx >= 0 && idx < len(lineMap) {
			return lineMap[idx]
		}
		return idx + 1
	}

	var tokens []cToken
	n := len(src)
	i := 0
	lineIdx := 0
	atLineStart := true
	inDefineBody := false

	skipToLogicalEOL := func() {
		for i < n {
			if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
				i += 2
				lineIdx++
				continue
			}
			if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
				i += 3
				lineIdx++
				continue
			}
			if src[i] == '/' && i+1 < n && src[i+1] == '*' {
				i += 2
				for i < n {
					if src[i] == '\n' {
						lineIdx++
					}
					if src[i] == '*' && i+1 < n && src[i+1] == '/' {
						i += 2
						break
					}
					i++
				}
				continue
			}
			if src[i] == '\n' {
				return
			}
			i++
		}
	}

	skipWSInline := func() {
		for i < n {
			if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\f' || src[i] == '\v' {
				i++
				continue
			}
			if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
				i += 2
				lineIdx++
				continue
			}
			if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
				i += 3
				lineIdx++
				continue
			}
			if src[i] == '/' && i+1 < n && src[i+1] == '*' {
				i += 2
				for i < n {
					if src[i] == '\n' {
						lineIdx++
					}
					if src[i] == '*' && i+1 < n && src[i+1] == '/' {
						i += 2
						break
					}
					i++
				}
				continue
			}
			break
		}
	}

	for i < n {
		c := src[i]

		// Backslash-newline line continuation.
		if c == '\\' && i+1 < n && src[i+1] == '\n' {
			i += 2
			lineIdx++
			continue
		}
		if c == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
			i += 3
			lineIdx++
			continue
		}

		// Newline resets line-start state and ends any active #define body.
		if c == '\n' {
			i++
			lineIdx++
			atLineStart = true
			inDefineBody = false
			continue
		}

		// Horizontal whitespace.
		if c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		// C line comment: // ...
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n {
				if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
					i += 2
					lineIdx++
					continue
				}
				if src[i] == '\\' && i+2 < n && src[i+1] == '\r' && src[i+2] == '\n' {
					i += 3
					lineIdx++
					continue
				}
				if src[i] == '\n' {
					break
				}
				i++
			}
			continue
		}

		// C block comment: /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i < n {
				if src[i] == '\n' {
					lineIdx++
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// Preprocessor directive at start of logical line.
		if c == '#' && atLineStart {
			atLineStart = false
			i++
			skipWSInline()
			start := i
			for i < n && isCIdentPart(src[i]) {
				i++
			}
			directive := src[start:i]
			switch directive {
			case "define":
				skipWSInline()
				// Skip the macro name itself.
				for i < n && isCIdentPart(src[i]) {
					i++
				}
				// In C, a function-like macro has '(' immediately following
				// the macro name with no whitespace. Skip its parameter list.
				if i < n && src[i] == '(' {
					depth := 0
					for i < n {
						if src[i] == '\n' {
							break
						}
						if src[i] == '\\' && i+1 < n && src[i+1] == '\n' {
							i += 2
							lineIdx++
							continue
						}
						if src[i] == '(' {
							depth++
						} else if src[i] == ')' {
							depth--
							i++
							if depth == 0 {
								break
							}
							continue
						}
						i++
					}
				}
				inDefineBody = true
			default:
				// Skip #include <...>, #ifdef, #endif, #error, #pragma, etc.
				skipToLogicalEOL()
			}
			continue
		}

		atLineStart = false

		// String literal: emit placeholder token with empty text so string
		// contents are never matched as identifiers, while extern "C" { can
		// still be recognized.
		if c == '"' {
			tokLine := lineOf(lineIdx)
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						lineIdx++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					break
				}
				if src[i] == '"' {
					i++
					break
				}
				i++
			}
			tokens = append(tokens, cToken{kind: cTokString, line: tokLine, inDefineBody: inDefineBody})
			continue
		}

		// Character literal: skip contents.
		if c == '\'' {
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						lineIdx++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					break
				}
				if src[i] == '\'' {
					i++
					break
				}
				i++
			}
			continue
		}

		// Identifier.
		if isCIdentStart(c) {
			tokLine := lineOf(lineIdx)
			start := i
			i++
			for i < n && isCIdentPart(src[i]) {
				i++
			}
			tokens = append(tokens, cToken{
				kind:         cTokIdent,
				text:         src[start:i],
				line:         tokLine,
				inDefineBody: inDefineBody,
			})
			continue
		}

		// Numeric literal.
		if c >= '0' && c <= '9' {
			tokLine := lineOf(lineIdx)
			start := i
			i++
			for i < n && (isCIdentPart(src[i]) || src[i] == '.') {
				i++
			}
			tokens = append(tokens, cToken{
				kind:         cTokNumber,
				text:         src[start:i],
				line:         tokLine,
				inDefineBody: inDefineBody,
			})
			continue
		}

		// Multi-character arrow operator -> for struct pointer member access.
		if c == '-' && i+1 < n && src[i+1] == '>' {
			tokens = append(tokens, cToken{
				kind:         cTokPunct,
				text:         "->",
				line:         lineOf(lineIdx),
				inDefineBody: inDefineBody,
			})
			i += 2
			continue
		}

		// Single-character punctuation.
		tokens = append(tokens, cToken{
			kind:         cTokPunct,
			text:         src[i : i+1],
			line:         lineOf(lineIdx),
			inDefineBody: inDefineBody,
		})
		i++
	}

	return tokens
}

func isCIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isCIdentPart(c byte) bool {
	return isCIdentStart(c) || (c >= '0' && c <= '9')
}

// findCAllocatorViolations reports every reference to libc free or realloc in
// tokenized C source, excluding struct member accesses (.free, ->free,
// .realloc, ->realloc). Symbols such as gusset_buf_free or gusset_status_free
// are distinct identifiers and never match.
func findCAllocatorViolations(tokens []cToken) []cViolation {
	var out []cViolation
	for i, tok := range tokens {
		if tok.kind != cTokIdent || (tok.text != "free" && tok.text != "realloc") {
			continue
		}
		if i > 0 && tokens[i-1].kind == cTokPunct && (tokens[i-1].text == "." || tokens[i-1].text == "->") {
			continue
		}
		out = append(out, cViolation{line: tok.line, sym: tok.text})
	}
	return out
}

// findCExportTrampolines reports every reference to an exported Rust symbol
// inside a C function body, a #define macro body, or a file-scope initializer.
// File-scope forward declarations (including inside `extern "C" { ... }`) are
// allowed.
func findCExportTrampolines(tokens []cToken, exportSet map[string]bool) []cViolation {
	var out []cViolation
	// braceStack records true for `extern "C" {` linkage blocks and false for
	// regular `{ ... }` blocks (function bodies, compound initializers, etc.).
	var braceStack []bool
	codeBraceDepth := 0
	afterAssign := false

	for i, tok := range tokens {
		if tok.kind == cTokPunct {
			switch tok.text {
			case "{":
				isExternBlock := false
				if i >= 2 && tokens[i-1].kind == cTokString && tokens[i-2].kind == cTokIdent && tokens[i-2].text == "extern" {
					isExternBlock = true
				}
				braceStack = append(braceStack, isExternBlock)
				if !isExternBlock {
					codeBraceDepth++
				}
			case "}":
				if len(braceStack) > 0 {
					isExternBlock := braceStack[len(braceStack)-1]
					braceStack = braceStack[:len(braceStack)-1]
					if !isExternBlock && codeBraceDepth > 0 {
						codeBraceDepth--
					}
				}
				if codeBraceDepth == 0 {
					afterAssign = false
				}
			case "=":
				if codeBraceDepth == 0 {
					afterAssign = true
				}
			case ";":
				if codeBraceDepth == 0 {
					afterAssign = false
				}
			}
			continue
		}

		if tok.kind != cTokIdent || !exportSet[tok.text] {
			continue
		}
		if i > 0 && tokens[i-1].kind == cTokPunct && (tokens[i-1].text == "." || tokens[i-1].text == "->") {
			continue
		}
		if tok.inDefineBody || codeBraceDepth > 0 || afterAssign {
			out = append(out, cViolation{line: tok.line, sym: tok.text})
		}
	}
	return out
}
