package vetcore

import (
	"fmt"
	"go/ast"
	"go/token"
	"runtime"
	"strings"
)

// PreambleLine is a single physical line from a cgo preamble comment with its
// exact token.Pos in the Go source file.
type PreambleLine struct {
	Text string
	Pos  token.Pos
}

// cgoImportDoc returns the *ast.CommentGroup attached to `import "C"` in file,
// matching cmd/cgo's exact rule: imp.Doc always applies; otherwise the
// enclosing GenDecl's Doc applies ONLY when len(g.Specs) == 1. Grouped imports
// such as `/* preamble */ import ("unsafe"; "C")` have len(g.Specs) > 1, so
// cmd/cgo silently ignores g.Doc.
func cgoImportDocs(file *ast.File) []*ast.CommentGroup {
	var docs []*ast.CommentGroup
	for _, imp := range file.Imports {
		if imp.Path == nil || imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.IMPORT || len(g.Specs) != 1 {
					continue
				}
				if g.Specs[0] == imp {
					doc = g.Doc
				}
			}
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs
}

// ImportsC reports whether file has an `import "C"` spec.
func ImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path != nil && imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

// PreambleLines returns the physical lines of the comment attached to `import "C"`.
func PreambleLines(file *ast.File) []PreambleLine {
	var out []PreambleLine
	for _, doc := range cgoImportDocs(file) {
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

// ExtractPreambleC extracts the C source from `import "C"` preamble comments
// with #line directives mapping back to virtualFile and exact Go line numbers.
// `#cgo` directive lines are stripped (replaced with blank lines so line
// numbers are preserved), and any -I / -D flags from `#cgo CFLAGS:` or
// `#cgo CPPFLAGS:` are returned with `${SRCDIR}` expanded to pkgDir.
func ExtractPreambleC(fset *token.FileSet, file *ast.File, virtualFile, pkgDir string) (cSrc string, extraFlags []string, hasCode bool) {
	docs := cgoImportDocs(file)
	if len(docs) == 0 {
		return "", nil, false
	}
	var sb strings.Builder
	escapedFile := escapeCString(virtualFile)
	for _, doc := range docs {
		for _, c := range doc.List {
			startLine := fset.Position(c.Pos()).Line
			if startLine <= 0 {
				startLine = 1
			}
			fmt.Fprintf(&sb, "#line %d \"%s\"\n", startLine, escapedFile)

			body := c.Text
			if strings.HasPrefix(body, "/*") {
				body = strings.TrimPrefix(body, "/*")
				body = strings.TrimSuffix(body, "*/")
			} else if strings.HasPrefix(body, "//") {
				body = strings.TrimPrefix(body, "//")
			}

			lines := strings.Split(body, "\n")
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "#cgo ") || strings.HasPrefix(trimmed, "#cgo\t") {
					extraFlags = append(extraFlags, parseCgoPreprocessorFlags(trimmed, pkgDir)...)
					sb.WriteByte('\n')
					continue
				}
				if trimmed != "" {
					hasCode = true
				}
				sb.WriteString(line)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String(), extraFlags, hasCode
}

// parseCgoPreprocessorFlags extracts -I and -D flags from `#cgo [tags] CFLAGS:`
// or `#cgo [tags] CPPFLAGS:` lines, expanding ${SRCDIR} to pkgDir.
func parseCgoPreprocessorFlags(line, pkgDir string) []string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "#cgo"))
	colon := strings.IndexByte(rest, ':')
	if colon < 0 {
		return nil
	}
	left := strings.Fields(rest[:colon])
	if len(left) == 0 {
		return nil
	}
	kind := left[len(left)-1]
	if kind != "CFLAGS" && kind != "CPPFLAGS" {
		return nil
	}
	// Check simple OS constraints if present before CFLAGS/CPPFLAGS.
	if len(left) > 1 && !cgoConstraintMatchesHost(left[:len(left)-1]) {
		return nil
	}
	val := strings.ReplaceAll(rest[colon+1:], "${SRCDIR}", pkgDir)
	fields := strings.Fields(val)
	var out []string
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "-I" || f == "-D" || f == "-isystem":
			if i+1 < len(fields) {
				out = append(out, f, fields[i+1])
				i++
			}
		case strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-D"):
			out = append(out, f)
		}
	}
	return out
}

func cgoConstraintMatchesHost(terms []string) bool {
	knownOS := map[string]bool{
		"linux": true, "darwin": true, "windows": true, "freebsd": true,
		"openbsd": true, "netbsd": true, "dragonfly": true, "solaris": true,
		"android": true, "ios": true, "aix": true, "plan9": true,
	}
	for _, term := range terms {
		// Comma-separated within a term is AND; multiple terms are OR.
		parts := strings.Split(term, ",")
		ok := true
		for _, p := range parts {
			neg := strings.HasPrefix(p, "!")
			name := strings.TrimPrefix(p, "!")
			if knownOS[name] {
				match := name == runtime.GOOS
				if neg {
					match = !match
				}
				if !match {
					ok = false
					break
				}
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func escapeCString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}
