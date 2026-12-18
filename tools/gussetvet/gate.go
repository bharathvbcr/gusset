package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// runGate implements `gussetvet -gate [-exports file] <tool> [args...]`,
// acting as a hardened Go `-toolexec` compile gate.
//
// It intercepts both `cgo` and `compile` invocations before object emission,
// transparently passes through version queries (-V, -V=full), non-intercepted
// tools (asm, link, buildid, etc.), and strictly verified standard library
// compilation units, and fails closed on parse errors, unreadable files,
// missing export lists (for cgo packages), or malformed tool arguments.
func runGate(args []string, explicitExports string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gussetvet: -gate requires <tool> [args...]")
		return 2
	}
	tool := args[0]
	toolArgs := args[1:]
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")

	switch toolName {
	case "compile":
		inv, err := parseCompileArgs(toolArgs)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: gate refused compile invocation: %v\n", err)
			return 1
		}
		if inv.version {
			return execTool(tool, toolArgs, stdout, stderr)
		}
		if len(inv.goFiles) == 0 {
			fmt.Fprintln(stderr, "gussetvet: gate refused compile invocation with no Go source files")
			return 1
		}
		if isStdlibCompile(inv) {
			return execTool(tool, toolArgs, stdout, stderr)
		}
		if err := checkCompileUnit(inv, explicitExports); err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return 1
		}
		return execTool(tool, toolArgs, stdout, stderr)

	case "cgo":
		inv, err := parseCgoArgs(toolArgs)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: gate refused cgo invocation: %v\n", err)
			return 1
		}
		if inv.version || inv.dynimport != "" {
			return execTool(tool, toolArgs, stdout, stderr)
		}
		if len(inv.goFiles) == 0 {
			fmt.Fprintln(stderr, "gussetvet: gate refused cgo invocation with no Go source files")
			return 1
		}
		resolved, err := resolveCgoFiles(inv.srcdir, inv.goFiles)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: gate refused cgo invocation: %v\n", err)
			return 1
		}
		if isStdlibCgo(inv, resolved) {
			return execTool(tool, toolArgs, stdout, stderr)
		}
		if err := checkCgoUnit(resolved, explicitExports); err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return 1
		}
		return execTool(tool, toolArgs, stdout, stderr)

	default:
		return execTool(tool, toolArgs, stdout, stderr)
	}
}

// compileInvocation holds parsed flags and source files for `go tool compile`.
type compileInvocation struct {
	version bool
	std     bool
	pkgPath string
	outFile string
	goFiles []string
}

// compileValueFlags lists `go tool compile` flags that take a separate value
// argument when not written in `-flag=value` form.
var compileValueFlags = map[string]bool{
	"-D":              true,
	"-I":              true,
	"-asmhdr":         true,
	"-bench":          true,
	"-blockprofile":   true,
	"-buildid":        true,
	"-c":              true,
	"-coveragecfg":    true,
	"-cpuprofile":     true,
	"-d":              true,
	"-embedcfg":       true,
	"-env":            true,
	"-gendwarfinl":    true,
	"-goversion":      true,
	"-importcfg":      true,
	"-installsuffix":  true,
	"-json":           true,
	"-lang":           true,
	"-linkobj":        true,
	"-memprofile":     true,
	"-memprofilerate": true,
	"-mutexprofile":   true,
	"-o":              true,
	"-p":              true,
	"-pgoprofile":     true,
	"-spectre":        true,
	"-symabis":        true,
	"-traceprofile":   true,
	"-trimpath":       true,
}

// compileBoolFlags lists `go tool compile` flags that do not take a separate
// value argument.
var compileBoolFlags = map[string]bool{
	"-%":                  true,
	"-+":                  true,
	"-B":                  true,
	"-C":                  true,
	"-E":                  true,
	"-K":                  true,
	"-L":                  true,
	"-N":                  true,
	"-S":                  true,
	"-V":                  true,
	"-W":                  true,
	"-asan":               true,
	"-clobberdead":        true,
	"-clobberdeadreg":     true,
	"-complete":           true,
	"-dwarf":              true,
	"-dwarfbasentries":    true,
	"-dwarflocationlists": true,
	"-dynlink":            true,
	"-e":                  true,
	"-errorurl":           true,
	"-h":                  true,
	"-j":                  true,
	"-l":                  true,
	"-linkshared":         true,
	"-live":               true,
	"-m":                  true,
	"-msan":               true,
	"-nolocalimports":     true,
	"-pack":               true,
	"-r":                  true,
	"-race":               true,
	"-shared":             true,
	"-smallframes":        true,
	"-std":                true,
	"-t":                  true,
	"-v":                  true,
	"-w":                  true,
	"-wb":                 true,
}

func normalizeFlag(arg string) string {
	if strings.HasPrefix(arg, "--") && len(arg) > 2 {
		return arg[1:]
	}
	return arg
}

// parseCompileArgs parses `go tool compile` arguments in a flag-aware manner.
// It tracks value-taking flags, respects `--`, never treats `-V` after a
// value-taking flag as a version query, never misclassifies `-o foo.go` as a
// source input, and never drops dash-prefixed source filenames after `--`.
func parseCompileArgs(args []string) (compileInvocation, error) {
	var inv compileInvocation
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			inv.goFiles = append(inv.goFiles, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			// Go's flag package stops flag parsing at the first non-flag argument.
			inv.goFiles = append(inv.goFiles, args[i:]...)
			break
		}
		norm := normalizeFlag(a)
		if eq := strings.IndexByte(norm, '='); eq != -1 {
			name := norm[:eq]
			val := norm[eq+1:]
			switch name {
			case "-V":
				inv.version = true
			case "-std":
				if val != "false" && val != "0" {
					inv.std = true
				}
			case "-p":
				inv.pkgPath = val
			case "-o":
				inv.outFile = val
			}
			continue
		}
		if compileValueFlags[norm] {
			if i+1 >= len(args) {
				return inv, fmt.Errorf("missing value for compile flag %s", a)
			}
			val := args[i+1]
			i++
			switch norm {
			case "-p":
				inv.pkgPath = val
			case "-o":
				inv.outFile = val
			}
			continue
		}
		if compileBoolFlags[norm] {
			switch norm {
			case "-V":
				inv.version = true
			case "-std":
				inv.std = true
			}
			continue
		}
		return inv, fmt.Errorf("unrecognized compile flag %q", a)
	}
	return inv, nil
}

// cgoInvocation holds parsed flags and source files for `go tool cgo`.
type cgoInvocation struct {
	version    bool
	importpath string
	srcdir     string
	objdir     string
	dynimport  string
	goFiles    []string
}

var cgoValueFlags = map[string]bool{
	"-dynimport":    true,
	"-dynout":       true,
	"-dynpackage":   true,
	"-exportheader": true,
	"-gccgopkgpath": true,
	"-gccgoprefix":  true,
	"-importpath":   true,
	"-ldflags":      true,
	"-objdir":       true,
	"-srcdir":       true,
	"-trimpath":     true,
}

var cgoBoolFlags = map[string]bool{
	"-V":                          true,
	"-debug-define":               true,
	"-debug-gcc":                  true,
	"-dynlinker":                  true,
	"-gccgo":                      true,
	"-gccgo_define_cgoincomplete": true,
	"-godefs":                     true,
	"-import_runtime_cgo":         true,
	"-import_syscall":             true,
}

// gccValueFlags lists C compiler options passed after `--` in `cgo` invocations
// that consume the following argument as their value.
var gccValueFlags = map[string]bool{
	"-I":                 true,
	"-D":                 true,
	"-U":                 true,
	"-L":                 true,
	"-l":                 true,
	"-F":                 true,
	"-o":                 true,
	"-x":                 true,
	"-include":           true,
	"-imacros":           true,
	"-isystem":           true,
	"-iquote":            true,
	"-idirafter":         true,
	"-iprefix":           true,
	"-iwithprefix":       true,
	"-iwithprefixbefore": true,
	"-isysroot":          true,
	"-arch":              true,
	"-target":            true,
	"-MT":                true,
	"-MQ":                true,
	"-MF":                true,
	"-Xclang":            true,
	"-Xpreprocessor":     true,
	"-Xassembler":        true,
	"-Xlinker":           true,
	"-mllvm":             true,
	"-param":             true,
	"--param":            true,
	"-framework":         true,
}

// parseCgoArgs parses `go tool cgo` arguments in a flag-aware manner.
// Format: `cgo [cgo flags] [-- [compiler options] [--] file.go ...]`.
func parseCgoArgs(args []string) (cgoInvocation, error) {
	var inv cgoInvocation
	i := 0
	sawDashDash := false
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			sawDashDash = true
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			inv.goFiles = append(inv.goFiles, args[i:]...)
			return inv, nil
		}
		norm := normalizeFlag(a)
		if eq := strings.IndexByte(norm, '='); eq != -1 {
			name := norm[:eq]
			val := norm[eq+1:]
			switch name {
			case "-V":
				inv.version = true
			case "-importpath":
				inv.importpath = val
			case "-srcdir":
				inv.srcdir = val
			case "-objdir":
				inv.objdir = val
			case "-dynimport":
				inv.dynimport = val
			}
			continue
		}
		if cgoValueFlags[norm] {
			if i+1 >= len(args) {
				return inv, fmt.Errorf("missing value for cgo flag %s", a)
			}
			val := args[i+1]
			i++
			switch norm {
			case "-importpath":
				inv.importpath = val
			case "-srcdir":
				inv.srcdir = val
			case "-objdir":
				inv.objdir = val
			case "-dynimport":
				inv.dynimport = val
			}
			continue
		}
		if cgoBoolFlags[norm] {
			if norm == "-V" {
				inv.version = true
			}
			continue
		}
		return inv, fmt.Errorf("unrecognized cgo flag %q", a)
	}

	if sawDashDash {
		for ; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				inv.goFiles = append(inv.goFiles, args[i+1:]...)
				break
			}
			if strings.HasPrefix(a, "-") && a != "-" {
				if gccValueFlags[a] {
					if i+1 >= len(args) {
						return inv, fmt.Errorf("missing value for cgo compiler flag %s", a)
					}
					i++
				}
				continue
			}
			inv.goFiles = append(inv.goFiles, a)
		}
	}
	return inv, nil
}

func resolveCgoFiles(srcdir string, files []string) ([]string, error) {
	resolved := make([]string, 0, len(files))
	for _, f := range files {
		p := f
		if !filepath.IsAbs(p) && srcdir != "" {
			p = filepath.Join(srcdir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %s: %w", f, err)
		}
		resolved = append(resolved, abs)
	}
	return resolved, nil
}

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// fileOriginatesInDir verifies that filePath resides within dir both literally
// (before symlink resolution) and canonically (after filepath.EvalSymlinks).
func fileOriginatesInDir(filePath, dir string) bool {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	evalDir, errDir := filepath.EvalSymlinks(cleanDir)

	literalUnderDir := isUnderDir(abs, cleanDir) || (errDir == nil && isUnderDir(abs, evalDir))
	if !literalUnderDir {
		return false
	}

	evalAbs, errAbs := filepath.EvalSymlinks(abs)
	if errAbs != nil {
		return false
	}
	return isUnderDir(evalAbs, cleanDir) || (errDir == nil && isUnderDir(evalAbs, evalDir))
}

// isStandardImportPath reports whether path is a valid Go standard-library
// import path (no dot in the first path element, clean relative path, no
// traversal).
func isStandardImportPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "\\") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	i := strings.IndexByte(path, '/')
	if i < 0 {
		i = len(path)
	}
	return !strings.Contains(path[:i], ".")
}

// isStdlibCgo strictly verifies that a `cgo` invocation is compiling a genuine
// standard library package from $GOROOT/src/<importpath>.
func isStdlibCgo(inv cgoInvocation, resolvedFiles []string) bool {
	if len(resolvedFiles) == 0 || !isStandardImportPath(inv.importpath) {
		return false
	}
	goroot := runtime.GOROOT()
	if goroot == "" {
		return false
	}
	cleanRoot := filepath.Clean(goroot)
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(inv.importpath))
	fi, err := os.Stat(stdDir)
	if err != nil || !fi.IsDir() || !fileOriginatesInDir(stdDir, cleanRoot) {
		return false
	}
	for _, f := range resolvedFiles {
		if !fileOriginatesInDir(f, stdDir) {
			return false
		}
	}
	return true
}

// isStdlibCompile strictly verifies that a `compile` invocation is compiling a
// genuine standard library package.
//
// It requires `-std`, checks literal and symlink-resolved containment inside
// runtime.GOROOT(), and for cgo stdlib work files ($WORK/bXXX/_cgo_gotypes.go,
// _cgo_import.go, <stem>.cgo1.go) verifies every file against $GOROOT/src/<pkg>
// and the `-o` work directory without trusting user-controlled `//line`
// directives.
func isStdlibCompile(inv compileInvocation) bool {
	if !inv.std || len(inv.goFiles) == 0 {
		return false
	}
	goroot := runtime.GOROOT()
	if goroot == "" {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	// Fast path: every source file originates inside GOROOT.
	allInGoroot := true
	for _, f := range inv.goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			allInGoroot = false
			break
		}
	}
	if allInGoroot {
		return true
	}

	// Cgo stdlib path: requires a valid standard import path whose directory
	// exists inside $GOROOT/src and an explicit `-o` output file identifying
	// the build work directory.
	if !isStandardImportPath(inv.pkgPath) || inv.outFile == "" {
		return false
	}
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(inv.pkgPath))
	fi, err := os.Stat(stdDir)
	if err != nil || !fi.IsDir() || !fileOriginatesInDir(stdDir, cleanRoot) {
		return false
	}
	absOut, err := filepath.Abs(inv.outFile)
	if err != nil {
		return false
	}
	outDir := filepath.Dir(absOut)

	sawStdSource := false
	for _, f := range inv.goFiles {
		if fileOriginatesInDir(f, cleanRoot) {
			sawStdSource = true
			continue
		}
		if !isVerifiedStdlibCgoWorkFile(f, outDir, stdDir, cleanRoot, inv.pkgPath) {
			return false
		}
		if strings.HasSuffix(filepath.Base(f), ".cgo1.go") {
			sawStdSource = true
		}
	}
	return sawStdSource
}

// isVerifiedStdlibCgoWorkFile checks that a non-GOROOT file passed to `compile`
// for a stdlib cgo package is a genuine cmd/cgo output file in outDir matching
// a real source file in stdDir ($GOROOT/src/<pkg>), contains no `import "C"`,
// `C.free`, or `//export`, and has no `//line` directive pointing to a
// non-stdlib file.
func isVerifiedStdlibCgoWorkFile(file, outDir, stdDir, cleanRoot, pkgPath string) bool {
	absFile, err := filepath.Abs(file)
	if err != nil {
		return false
	}
	// Must live directly inside outDir ($WORK/bXXX) both literally and after
	// symlink resolution.
	if !fileOriginatesInDir(absFile, outDir) || filepath.Dir(absFile) != outDir {
		return false
	}
	base := filepath.Base(absFile)
	var stem string
	switch {
	case base == "_cgo_gotypes.go" || base == "_cgo_import.go":
		// Allowed cgo-generated auxiliary files.
	case strings.HasSuffix(base, ".cgo1.go"):
		stem = strings.TrimSuffix(base, ".cgo1.go")
		orig := filepath.Join(stdDir, stem+".go")
		fi, err := os.Stat(orig)
		if err != nil || fi.IsDir() || !fileOriginatesInDir(orig, stdDir) {
			return false
		}
	default:
		return false
	}

	data, err := os.ReadFile(absFile)
	if err != nil {
		return false
	}
	src := string(data)

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, absFile, data, parser.ParseComments)
	if err != nil {
		return false
	}

	// Verify AST contains neither `import "C"`, `C.free`, nor `//export`.
	if importsC(parsed) {
		return false
	}
	if len(checkParsedNoCallbacks(absFile, fset, parsed)) > 0 {
		return false
	}
	if len(checkParsedAllocatorSymmetry(absFile, fset, parsed)) > 0 {
		return false
	}

	switch {
	case base == "_cgo_import.go":
		// Generated by `cgo -dynimport`: package clause + //go:cgo_* pragmas only.
		if len(parsed.Decls) != 0 {
			return false
		}
	case base == "_cgo_gotypes.go":
		// Generated by cmd/cgo (may have leading //go:cgo_ldflag lines).
		if !strings.Contains(src, "// Code generated by cmd/cgo") && !strings.Contains(src, "// Created by cgo") {
			return false
		}
	default:
		// <stem>.cgo1.go starts with the cmd/cgo generated header.
		if !strings.HasPrefix(src, "// Code generated by cmd/cgo") && !strings.HasPrefix(src, "// Created by cgo") {
			return false
		}
		// Verify every //line directive matches either GOROOT or the expected
		// stdlib package file suffix (`/src/<pkgPath>/<stem>.go` when the
		// toolchain was built with a trimmed GOROOT_FINAL such as /usr/local/go).
		wantRel := stem + ".go"
		wantSuffix := "/src/" + pkgPath + "/" + stem + ".go"
		for _, line := range strings.Split(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "//line ") {
				continue
			}
			target := stripLineCol(strings.TrimSpace(strings.TrimPrefix(trimmed, "//line ")))
			if target == "" {
				return false
			}
			if target == wantRel || target == "./"+wantRel {
				continue
			}
			if strings.HasSuffix(filepath.ToSlash(target), wantSuffix) {
				continue
			}
			if !fileOriginatesInDir(target, cleanRoot) {
				return false
			}
		}
	}

	return true
}

func stripLineCol(s string) string {
	// Go //line format is `file:line` or `file:line:col`.
	for step := 0; step < 2; step++ {
		idx := strings.LastIndexByte(s, ':')
		if idx == -1 {
			break
		}
		tail := s[idx+1:]
		if tail == "" {
			break
		}
		allDigits := true
		for i := 0; i < len(tail); i++ {
			if tail[i] < '0' || tail[i] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			break
		}
		s = s[:idx]
	}
	return s
}

// checkCgoUnit validates a non-stdlib `cgo` compilation unit (R4, R5, and R1
// when the package directory has its own exports.txt).
func checkCgoUnit(goFiles []string, explicitExports string) error {
	pkgDir := filepath.Dir(goFiles[0])
	modRoot, modErr := moduleRoot(pkgDir)

	exports, pkgExports, err := loadGateExports(pkgDir, modRoot, modErr == nil, explicitExports)
	if err != nil {
		return err
	}

	fset := token.NewFileSet()
	parsed := make([]*ast.File, 0, len(goFiles))
	for _, filename := range goFiles {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse error in %s: %w", filename, err)
		}
		parsed = append(parsed, file)
	}

	var violations []string

	// R5: directives across the cgo compilation unit.
	violations = append(violations, checkParsedDirectives(goFiles, parsed, exports)...)

	// R5: no //export callbacks.
	for i, file := range parsed {
		violations = append(violations, checkParsedNoCallbacks(goFiles[i], fset, file)...)
	}

	// R4: Go C.free, C preamble lexer, and sibling C/C++ files in pkgDir.
	for i, file := range parsed {
		rel := relToRoot(modRoot, modErr == nil, goFiles[i])
		if crossFreeAllowed[rel] {
			continue
		}
		violations = append(violations, checkParsedAllocatorSymmetry(rel, fset, file)...)
	}
	cViolations, err := checkSiblingCFiles(pkgDir, modRoot, modErr == nil)
	if err != nil {
		return fmt.Errorf("R4 C/C++ scan failed: %w", err)
	}
	violations = append(violations, cViolations...)

	// R1: when the package owns an exports.txt, every listed export must have
	// a Go C.<name> wrapper in this compilation unit.
	if len(pkgExports) > 0 {
		violations = append(violations, checkParsedWrappers(pkgDir, parsed, pkgExports)...)
	}

	if len(violations) > 0 {
		return formatViolations(violations)
	}
	return nil
}

// checkCompileUnit validates a non-stdlib `compile` compilation unit (R4 and
// R5, including R5 directives whenever any file imports "C").
func checkCompileUnit(inv compileInvocation, explicitExports string) error {
	fset := token.NewFileSet()
	parsed := make([]*ast.File, 0, len(inv.goFiles))
	hasCgoImport := false
	for _, filename := range inv.goFiles {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse error in %s: %w", filename, err)
		}
		if importsC(file) {
			hasCgoImport = true
		}
		parsed = append(parsed, file)
	}

	var violations []string
	var absOutDir string
	if inv.outFile != "" {
		if absOut, err := filepath.Abs(inv.outFile); err == nil {
			absOutDir = filepath.Dir(absOut)
		}
	}

	scannedDirs := make(map[string]bool)
	for i, filename := range inv.goFiles {
		file := parsed[i]
		absFile, err := filepath.Abs(filename)
		if err != nil {
			absFile = filename
		}
		dir := filepath.Dir(absFile)
		modRoot, modErr := moduleRoot(dir)
		rel := relToRoot(modRoot, modErr == nil, absFile)

		// R5: no //export callbacks.
		violations = append(violations, checkParsedNoCallbacks(rel, fset, file)...)

		// R4: Go C.free and C preamble lexer.
		if !crossFreeAllowed[rel] {
			violations = append(violations, checkParsedAllocatorSymmetry(rel, fset, file)...)
		}

		// R4: sibling C/C++ files in user source directories (skip the
		// ephemeral `-o` work directory where cmd/cgo writes _cgo_export.h).
		if absOutDir == "" || dir != absOutDir {
			if !scannedDirs[dir] {
				scannedDirs[dir] = true
				cViolations, err := checkSiblingCFiles(dir, modRoot, modErr == nil)
				if err != nil {
					return fmt.Errorf("R4 C/C++ scan failed in %s: %w", dir, err)
				}
				violations = append(violations, cViolations...)
			}
		}
	}

	// If any file passed directly to `compile` still imports "C" (e.g. a
	// direct `gussetvet -gate compile ...` invocation), enforce R5 directives
	// and fail closed if the export list is missing.
	if hasCgoImport {
		pkgDir := filepath.Dir(inv.goFiles[0])
		if absFirst, err := filepath.Abs(inv.goFiles[0]); err == nil {
			pkgDir = filepath.Dir(absFirst)
		}
		modRoot, modErr := moduleRoot(pkgDir)
		exports, _, err := loadGateExports(pkgDir, modRoot, modErr == nil, explicitExports)
		if err != nil {
			return err
		}
		violations = append(violations, checkParsedDirectives(inv.goFiles, parsed, exports)...)
	}

	if len(violations) > 0 {
		return formatViolations(violations)
	}
	return nil
}

// loadGateExports resolves the export list(s) for a cgo compilation unit in
// `-gate` mode. It fails closed if an explicit `-exports` file is unreadable or
// empty, if an existing `exports.txt` is unreadable or empty, or if no export
// list can be found at all.
func loadGateExports(pkgDir, modRoot string, hasModRoot bool, explicitExports string) (allExports []string, pkgExports []string, err error) {
	if explicitExports != "" {
		list, err := readExports(explicitExports)
		if err != nil {
			return nil, nil, err
		}
		return list, nil, nil
	}

	seen := make(map[string]bool)
	addList := func(path string) ([]string, error) {
		list, err := readExports(path)
		if err != nil {
			return nil, err
		}
		for _, fn := range list {
			if !seen[fn] {
				seen[fn] = true
				allExports = append(allExports, fn)
			}
		}
		return list, nil
	}

	pkgListPath := filepath.Join(pkgDir, "exports.txt")
	if _, statErr := os.Stat(pkgListPath); statErr == nil {
		list, err := addList(pkgListPath)
		if err != nil {
			return nil, nil, err
		}
		pkgExports = list
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("cannot stat %s: %w", pkgListPath, statErr)
	}

	if hasModRoot {
		modListPath := filepath.Join(modRoot, "internal", "ffi", "exports.txt")
		if modListPath != pkgListPath {
			if _, statErr := os.Stat(modListPath); statErr == nil {
				if _, err := addList(modListPath); err != nil {
					return nil, nil, err
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("cannot stat %s: %w", modListPath, statErr)
			}
		}
	}

	if len(allExports) == 0 {
		return nil, nil, fmt.Errorf("no exports.txt found for cgo package in %s (pass -exports or provide exports.txt)", pkgDir)
	}
	return allExports, pkgExports, nil
}

func checkSiblingCFiles(dir, modRoot string, hasModRoot bool) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var violations []string
	for _, entry := range entries {
		if entry.IsDir() || !isCSourceExt(entry.Name()) {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		rel := relToRoot(modRoot, hasModRoot, fullPath)
		if crossFreeAllowed[rel] {
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", fullPath, err)
		}
		for _, hit := range scanCSource(string(data)) {
			violations = append(violations, fmt.Sprintf(
				"%s:%d: R4: %s in C/C++ source; Rust memory is released only by its own *_free export",
				rel, hit.line, hit.symbol))
		}
	}
	return violations, nil
}

func relToRoot(modRoot string, hasModRoot bool, path string) string {
	if !hasModRoot {
		return path
	}
	rel, err := filepath.Rel(modRoot, path)
	if err != nil {
		return path
	}
	return rel
}

func formatViolations(violations []string) error {
	var b strings.Builder
	b.WriteString("violations found:")
	for _, v := range violations {
		b.WriteString("\n  - ")
		b.WriteString(v)
	}
	return errors.New(b.String())
}

// sanitizeGOFLAGS parses GOFLAGS using shell-style tokenization (handling
// single quotes, double quotes, and backslash escapes outside single quotes)
// and removes both `-toolexec=<val>` / `--toolexec=<val>` and space-separated
// `-toolexec <val>` / `--toolexec <val>` pairs.
func sanitizeGOFLAGS(val string) string {
	tokens := splitShellTokens(val)
	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "-toolexec" || tok == "--toolexec" {
			// Skip the flag and its paired value token, if any.
			if i+1 < len(tokens) {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "-toolexec=") || strings.HasPrefix(tok, "--toolexec=") {
			continue
		}
		kept = append(kept, quoteGOFLAGSToken(tok))
	}
	return strings.Join(kept, " ")
}

func splitShellTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' || next == '\n' {
					cur.WriteByte(next)
					i++
				} else {
					cur.WriteByte(ch)
				}
			} else {
				cur.WriteByte(ch)
			}
		default:
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
				if inToken {
					tokens = append(tokens, cur.String())
					cur.Reset()
					inToken = false
				}
			} else if ch == '\'' {
				inSingle = true
				inToken = true
			} else if ch == '"' {
				inDouble = true
				inToken = true
			} else if ch == '\\' && i+1 < len(s) {
				inToken = true
				cur.WriteByte(s[i+1])
				i++
			} else {
				inToken = true
				cur.WriteByte(ch)
			}
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func quoteGOFLAGSToken(tok string) string {
	needsQuote := tok == ""
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\'' || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return tok
	}
	if !strings.ContainsRune(tok, '\'') {
		return "'" + tok + "'"
	}
	// Double-quote with escapes for '"' and '\'.
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(tok); i++ {
		if tok[i] == '"' || tok[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(tok[i])
	}
	b.WriteByte('"')
	return b.String()
}

// cleanEnv returns a copy of environ with any `-toolexec` option stripped from
// GOFLAGS so child processes never recurse or fail on orphaned arguments.
func cleanEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, e := range environ {
		if strings.HasPrefix(e, "GOFLAGS=") {
			sanitized := sanitizeGOFLAGS(strings.TrimPrefix(e, "GOFLAGS="))
			if sanitized != "" {
				out = append(out, "GOFLAGS="+sanitized)
			}
			continue
		}
		out = append(out, e)
	}
	return out
}

func execTool(tool string, args []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(tool, args...)
	cmd.Env = cleanEnv(os.Environ())
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(stderr, "gussetvet: failed to execute %s: %v\n", tool, err)
		return 1
	}
	return 0
}
