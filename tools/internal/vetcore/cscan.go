package vetcore

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// ResolveCC returns the active C compiler command (from CC env var, `go env CC`,
// or fallback `cc`). It fails closed if the compiler binary cannot be found.
func ResolveCC() ([]string, error) {
	ccEnv := strings.TrimSpace(os.Getenv("CC"))
	if ccEnv == "" {
		cmd := exec.Command("go", "env", "CC")
		cmd.Env = CleanEnv()
		if out, err := cmd.Output(); err == nil {
			ccEnv = strings.TrimSpace(string(out))
		}
	}
	if ccEnv == "" {
		ccEnv = "cc"
	}
	parts := strings.Fields(ccEnv)
	if len(parts) == 0 {
		return nil, fmt.Errorf("C preprocessor command is empty")
	}
	if _, err := exec.LookPath(parts[0]); err != nil {
		return nil, fmt.Errorf("C preprocessor %q not found: %w", parts[0], err)
	}
	return parts, nil
}

// PreprocessC runs the C compiler in preprocess-only mode (-E) on src (fed via
// stdin as C source) with -I<includeDir> and extraFlags. Fails closed on
// non-zero exit (including unresolved #include paths).
func PreprocessC(cc []string, src string, includeDir string, extraFlags []string) (string, error) {
	if len(cc) == 0 {
		return "", fmt.Errorf("C preprocessor command is empty")
	}
	args := make([]string, 0, len(cc)+len(extraFlags)+6)
	args = append(args, cc[1:]...)
	args = append(args, "-E", "-x", "c")
	if includeDir != "" {
		args = append(args, "-I"+includeDir)
	}
	args = append(args, extraFlags...)
	args = append(args, "-")

	cmd := exec.Command(cc[0], args...)
	cmd.Stdin = strings.NewReader(src)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s -E failed: %w: %s", cc[0], err, msg)
		}
		return "", fmt.Errorf("%s -E failed: %w", cc[0], err)
	}
	return stdout.String(), nil
}

// PreprocessCFile runs the C compiler in preprocess-only mode (-E) on a C/H
// file on disk. Fails closed on non-zero exit or unresolved #include paths.
func PreprocessCFile(cc []string, absPath string, includeDir string, extraFlags []string) (string, error) {
	if len(cc) == 0 {
		return "", fmt.Errorf("C preprocessor command is empty")
	}
	args := make([]string, 0, len(cc)+len(extraFlags)+6)
	args = append(args, cc[1:]...)
	args = append(args, "-E", "-x", "c")
	if includeDir != "" {
		args = append(args, "-I"+includeDir)
	}
	args = append(args, extraFlags...)
	args = append(args, absPath)

	cmd := exec.Command(cc[0], args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s -E %s failed: %w: %s", cc[0], absPath, err, msg)
		}
		return "", fmt.Errorf("%s -E %s failed: %w", cc[0], absPath, err)
	}
	return stdout.String(), nil
}

// cHit represents a forbidden allocator identifier in preprocessed C output.
type cHit struct {
	file string
	line int
	name string
}

// ScanPreprocessedC scans the output of `cc -E` (with #line / GCC linemarkers),
// ignoring system headers and non-user files, and returns any `free` or
// `realloc` identifier references (not preceded by `.` or `->`, and not inside
// string or character literals).
func ScanPreprocessedC(preprocessed string, isUserFile func(file string) bool) []cHit {
	var hits []cHit
	var currentFile string
	currentLine := 1
	inSystemHeader := false
	prevPunct := ""

	lines := strings.Split(preprocessed, "\n")
	for _, line := range lines {
		if file, lineNum, sysHdr, ok := parseLineMarker(line); ok {
			currentLine = lineNum
			if file != "" {
				currentFile = file
			}
			inSystemHeader = sysHdr
			continue
		}

		if !inSystemHeader && currentFile != "" && isUserFile(currentFile) {
			lineHits, nextPrev := scanCLineTokens(line, prevPunct)
			prevPunct = nextPrev
			for _, name := range lineHits {
				hits = append(hits, cHit{
					file: currentFile,
					line: currentLine,
					name: name,
				})
			}
		} else {
			prevPunct = ""
		}
		currentLine++
	}
	return hits
}

// parseLineMarker parses GCC/Clang linemarkers (`# 123 "file" 1 3 4`) and
// standard `#line 123 "file"` directives.
func parseLineMarker(line string) (file string, lineNum int, isSystemHeader bool, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "#") {
		return "", 0, false, false
	}
	rest := strings.TrimLeft(trimmed[1:], " \t")
	if strings.HasPrefix(rest, "line") && len(rest) > 4 && (rest[4] == ' ' || rest[4] == '\t') {
		rest = strings.TrimLeft(rest[4:], " \t")
	}
	// Parse line number.
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return "", 0, false, false
	}
	n, err := strconv.Atoi(rest[:i])
	if err != nil {
		return "", 0, false, false
	}
	rest = strings.TrimLeft(rest[i:], " \t")
	if len(rest) == 0 {
		return "", n, false, true
	}
	if rest[0] != '"' {
		return "", 0, false, false
	}
	// Parse quoted filename.
	var fb strings.Builder
	j := 1
	for j < len(rest) {
		if rest[j] == '\\' && j+1 < len(rest) {
			fb.WriteByte(rest[j+1])
			j += 2
			continue
		}
		if rest[j] == '"' {
			j++
			break
		}
		fb.WriteByte(rest[j])
		j++
	}
	flagsStr := rest[j:]
	for _, flag := range strings.Fields(flagsStr) {
		if flag == "3" {
			isSystemHeader = true
		}
	}
	return fb.String(), n, isSystemHeader, true
}

// scanCLineTokens tokenizes a single preprocessed C line, skipping string and
// character literals, and returns any `free` or `realloc` identifier tokens
// that are not struct/union member accesses (preceded by `.` or `->`).
func scanCLineTokens(line string, prevPunct string) (hits []string, lastPunct string) {
	lastPunct = prevPunct
	i := 0
	n := len(line)
	for i < n {
		c := line[i]
		// Skip whitespace.
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		// Skip string or char literals.
		if c == '"' || c == '\'' {
			quote := c
			i++
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == quote {
					i++
					break
				}
				i++
			}
			lastPunct = ""
			continue
		}
		// Identifier.
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentContinue(line[i]) {
				i++
			}
			ident := line[start:i]
			if (ident == "free" || ident == "realloc") && lastPunct != "." && lastPunct != "->" {
				hits = append(hits, ident)
			}
			lastPunct = ""
			continue
		}
		// Arrow operator `->`.
		if c == '-' && i+1 < n && line[i+1] == '>' {
			lastPunct = "->"
			i += 2
			continue
		}
		if c == '.' {
			lastPunct = "."
			i++
			continue
		}
		// Numbers or other punctuation.
		lastPunct = ""
		i++
	}
	return hits, lastPunct
}

func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isIdentContinue(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// CheckGoFileR4 checks a single Go AST for C.free / C.realloc references and
// preprocesses + scans its cgo preamble (if present) for free / realloc.
func CheckGoFileR4(rel, absPath, root string, fset *token.FileSet, file *ast.File, cc []string) ([]string, error) {
	if IsCrossFreeAllowed(rel) {
		return nil, nil
	}
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && (sel.Sel.Name == "free" || sel.Sel.Name == "realloc") {
			violations = append(violations, fmt.Sprintf(
				"%s:%d: R4: C.%s on Rust-owned memory; use gusset_buf_free / Buffer.Free",
				rel, fset.Position(sel.Pos()).Line, sel.Sel.Name))
		}
		return true
	})

	pkgDir := filepath.Dir(absPath)
	cSrc, extraFlags, hasCode := ExtractPreambleC(fset, file, absPath, pkgDir)
	if !hasCode {
		return violations, nil
	}
	preprocessed, err := PreprocessC(cc, cSrc, pkgDir, extraFlags)
	if err != nil {
		return nil, fmt.Errorf("preprocess cgo preamble in %s: %w", rel, err)
	}
	isUser := makeUserFilePredicate(absPath, root)
	for _, hit := range ScanPreprocessedC(preprocessed, isUser) {
		hitRel := displayRel(hit.file, root, rel)
		if IsCrossFreeAllowed(hitRel) {
			continue
		}
		violations = append(violations, fmt.Sprintf(
			"%s:%d: R4: %s in cgo preamble or included header; Rust memory is released only by its own *_free export",
			hitRel, hit.line, hit.name))
	}
	return violations, nil
}

// CheckCFileR4 preprocesses and scans a sibling .c or .h file for free / realloc.
func CheckCFileR4(rel, absPath, root string, cc []string) ([]string, error) {
	if IsCrossFreeAllowed(rel) {
		return nil, nil
	}
	pkgDir := filepath.Dir(absPath)
	preprocessed, err := PreprocessCFile(cc, absPath, pkgDir, nil)
	if err != nil {
		return nil, fmt.Errorf("preprocess C file %s: %w", rel, err)
	}
	isUser := makeUserFilePredicate(absPath, root)
	var violations []string
	for _, hit := range ScanPreprocessedC(preprocessed, isUser) {
		hitRel := displayRel(hit.file, root, rel)
		if IsCrossFreeAllowed(hitRel) {
			continue
		}
		violations = append(violations, fmt.Sprintf(
			"%s:%d: R4: %s in C source; Rust memory is released only by its own *_free export",
			hitRel, hit.line, hit.name))
	}
	return violations, nil
}

func makeUserFilePredicate(primaryAbs, root string) func(string) bool {
	cleanPrimary := filepath.Clean(primaryAbs)
	evalPrimary, _ := filepath.EvalSymlinks(cleanPrimary)

	var cleanRoot, evalRoot string
	if root != "" {
		cleanRoot = filepath.Clean(root)
		evalRoot, _ = filepath.EvalSymlinks(cleanRoot)
	}
	return func(file string) bool {
		if file == "" || strings.HasPrefix(file, "<") {
			return false
		}
		clean := filepath.Clean(file)
		if clean == cleanPrimary || (evalPrimary != "" && clean == evalPrimary) {
			return true
		}
		if cleanRoot != "" && isUnderDir(clean, cleanRoot) {
			return true
		}
		if evalRoot != "" && isUnderDir(clean, evalRoot) {
			return true
		}
		return false
	}
}

func displayRel(file, root, fallback string) string {
	if root != "" {
		if rel, err := filepath.Rel(root, file); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
		if evalRoot, err := filepath.EvalSymlinks(root); err == nil {
			if rel, err := filepath.Rel(evalRoot, file); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return rel
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return file
}

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
