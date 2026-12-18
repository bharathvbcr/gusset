package main

import (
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

const (
	exitClean    = 0
	exitFailed   = 1
	exitUsage    = 2
	exitFindings = 3
)

const envExports = "GUSSETVET_EXPORTS"

// runGate implements `gussetvet -gate [-exports file] <tool> [args...]` for use
// with `go build -toolexec="gussetvet -gate"` and `go test -toolexec=...`.
//
// It intercepts `cgo` and `compile` invocations before object files or binaries
// are emitted, skips verified standard library builds, enforces Gusset's R1,
// R4, and R5 rules on the active compilation unit, and delegates execution to
// the underlying toolchain binary when clean.
func runGate(tool string, args []string, exportsFlag string, stdin io.Reader, stdout, stderr io.Writer) int {
	// 1. Toolchain version queries must be forwarded verbatim so cmd/go
	// build-cache identity remains valid.
	if isVersionQuery(args) {
		return execTool(tool, args, stdin, stdout, stderr)
	}

	// 2. Intercept only cgo and compile; pass asm, link, buildid, pack, etc.
	// through unchanged.
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")
	if toolName != "cgo" && toolName != "compile" {
		return execTool(tool, args, stdin, stdout, stderr)
	}

	// 3. Extract the active Go source files for this invocation.
	var goFiles []string
	if toolName == "cgo" {
		goFiles = extractCgoFiles(args)
	} else {
		goFiles = extractCompileFiles(args)
	}
	if len(goFiles) == 0 {
		return execTool(tool, args, stdin, stdout, stderr)
	}

	// 4. Skip genuine standard library compilations using symlink-hardened
	// GOROOT verification.
	if toolName == "compile" && isStandardLibraryCompile(args, goFiles) {
		return execTool(tool, args, stdin, stdout, stderr)
	}
	if toolName == "cgo" && isStandardLibraryCgo(args, goFiles) {
		return execTool(tool, args, stdin, stdout, stderr)
	}

	// 5. Run Gusset R1, R4, and R5 checks against the intercepted files.
	if code := checkGateFiles(toolName, goFiles, exportsFlag, stderr); code != exitClean {
		return code
	}

	// 6. Clean: delegate transparently to the underlying Go tool.
	return execTool(tool, args, stdin, stdout, stderr)
}

func isVersionQuery(args []string) bool {
	for _, a := range args {
		if a == "-V" || a == "-V=full" || strings.HasPrefix(a, "-V=") {
			return true
		}
	}
	return false
}

func hasStdFlag(args []string) bool {
	for _, a := range args {
		if a == "-std" {
			return true
		}
	}
	return false
}

func getFlagValue(args []string, name string) string {
	prefix := name + "="
	for i := 0; i < len(args); i++ {
		if args[i] == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], prefix) {
			return strings.TrimPrefix(args[i], prefix)
		}
	}
	return ""
}

// extractCgoFiles extracts the Go input files passed to cmd/cgo.
// Phase-2 dynamic import invocations (-dynimport / -dynout) have no source
// files to check and return nil.
func extractCgoFiles(args []string) []string {
	var srcdir string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-dynimport" || strings.HasPrefix(a, "-dynimport=") ||
			a == "-dynout" || strings.HasPrefix(a, "-dynout=") {
			return nil
		}
		if a == "-srcdir" && i+1 < len(args) {
			srcdir = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "-srcdir=") {
			srcdir = strings.TrimPrefix(a, "-srcdir=")
			continue
		}
		if a == "--" {
			break
		}
	}

	var files []string
	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDash {
			if a == "--" {
				afterDash = true
				continue
			}
			// Skip flags that consume a separate argument before "--".
			if strings.HasPrefix(a, "-") && !strings.Contains(a, "=") && i+1 < len(args) && cgoFlagTakesValue(a) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			// Skip C compiler flags that take a separate path argument (e.g. -I, -isystem, -o).
			if (a == "-I" || a == "-isystem" || a == "-o" || a == "-include") && i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasSuffix(a, ".go") {
			p := a
			if srcdir != "" && !filepath.IsAbs(p) {
				p = filepath.Join(srcdir, p)
			}
			files = append(files, p)
		}
	}
	return files
}

func cgoFlagTakesValue(f string) bool {
	switch f {
	case "-objdir", "-srcdir", "-importpath", "-gccgo", "-gccgoprefix",
		"-gccgopkgpath", "-gccgo_define_cgoincomplete", "-dynpackage",
		"-dynimport", "-dynout", "-ldflags", "-exportheader", "-trimpath":
		return true
	}
	return false
}

// extractCompileFiles extracts the Go source files passed to cmd/compile.
func extractCompileFiles(args []string) []string {
	var files []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && i+1 < len(args) && compileFlagTakesValue(a) {
				i++
			}
			continue
		}
		if strings.HasSuffix(a, ".go") {
			files = append(files, a)
		}
	}
	return files
}

func compileFlagTakesValue(f string) bool {
	switch f {
	case "-o", "-p", "-D", "-I", "-importcfg", "-importmap", "-trimpath",
		"-buildid", "-goversion", "-lang", "-symabis", "-asmhdr",
		"-installsuffix", "-linkobj", "-embedcfg", "-pgoprofile",
		"-cpuprofile", "-memprofile", "-blockprofile", "-mutexprofile",
		"-traceprofile", "-c", "-d", "-spectre":
		return true
	}
	return false
}

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func fileOriginatesInDir(filePath, dir string) bool {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	evalDir, errDir := filepath.EvalSymlinks(cleanDir)

	// The literal path abs (prior to symlink evaluation) must reside within dir
	// (cleanDir or its canonical symlink-evaluated path evalDir). A user symlink
	// outside dir pointing into dir does NOT originate in dir.
	literalUnderDir := isUnderDir(abs, cleanDir) || (errDir == nil && isUnderDir(abs, evalDir))
	if !literalUnderDir {
		return false
	}

	// The resolved target of the file must also remain within dir.
	evalAbs, errAbs := filepath.EvalSymlinks(abs)
	if errAbs != nil {
		return false
	}
	return isUnderDir(evalAbs, cleanDir) || (errDir == nil && isUnderDir(evalAbs, evalDir))
}

func isStandardImportPath(path string) bool {
	if path == "" {
		return false
	}
	i := strings.Index(path, "/")
	if i < 0 {
		i = len(path)
	}
	elem := path[:i]
	return !strings.Contains(elem, ".")
}

func isStandardLibraryCompile(args []string, goFiles []string) bool {
	// Genuine standard library compiles always have -std set by cmd/go.
	if !hasStdFlag(args) {
		return false
	}

	goroot := runtime.GOROOT()
	if goroot == "" {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	// 1. Pure Go standard library: ALL source files must originate in GOROOT.
	allInGoroot := len(goFiles) > 0
	for _, f := range goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			allInGoroot = false
			break
		}
	}
	if allInGoroot {
		return true
	}

	// 2. Cgo standard library packages where generated files reside in $WORK
	// (*.cgo1.go, _cgo_gotypes.go, _cgo_import.go): verify -p is a standard
	// import path existing under GOROOT/src, verify *.cgo1.go //line directives
	// originate in GOROOT, and verify every file in goFiles is either in GOROOT
	// or a cgo-generated companion in the same work dir as a verified *.cgo1.go.
	pkgPath := getFlagValue(args, "-p")
	if pkgPath == "" || !isStandardImportPath(pkgPath) {
		return false
	}
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(pkgPath))
	fi, err := os.Stat(stdDir)
	if err != nil || !fi.IsDir() {
		return false
	}

	verifiedWorkDirs := make(map[string]bool)
	for _, f := range goFiles {
		if strings.HasSuffix(f, ".cgo1.go") {
			if !cgoFileOriginatesFromGoroot(f, cleanRoot) {
				return false
			}
			verifiedWorkDirs[filepath.Dir(filepath.Clean(f))] = true
		}
	}
	if len(verifiedWorkDirs) == 0 {
		return false
	}

	for _, f := range goFiles {
		if fileOriginatesInDir(f, cleanRoot) {
			continue
		}
		if strings.HasSuffix(f, ".cgo1.go") {
			continue
		}
		base := filepath.Base(f)
		if (base == "_cgo_gotypes.go" || base == "_cgo_import.go") &&
			verifiedWorkDirs[filepath.Dir(filepath.Clean(f))] {
			continue
		}
		return false
	}
	return true
}

func isStandardLibraryCgo(args []string, goFiles []string) bool {
	goroot := runtime.GOROOT()
	if goroot == "" || len(goFiles) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	if importPath := getFlagValue(args, "-importpath"); importPath != "" {
		if !isStandardImportPath(importPath) {
			return false
		}
		stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(importPath))
		if fi, err := os.Stat(stdDir); err != nil || !fi.IsDir() {
			return false
		}
	}

	for _, f := range goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			return false
		}
	}
	return true
}

func cgoFileOriginatesFromGoroot(file, cleanRoot string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	sawLine := false
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "//line ") {
			target := strings.TrimPrefix(l, "//line ")
			if colon := strings.IndexByte(target, ':'); colon != -1 {
				target = target[:colon]
			}
			target = strings.TrimSpace(target)
			if target == "" {
				continue
			}
			sawLine = true
			if !fileOriginatesInDir(target, cleanRoot) {
				return false
			}
		}
	}
	return sawLine
}

// checkGateFiles enforces R4 and R5 //export on all intercepted files, and on
// cgo invocations also enforces R5 (#cgo noescape / nocallback) and R1
// (Go wrapper coverage) when an export list applies.
//
// Exit code contract:
//   - exitFailed (1) on parse or configuration errors (outranks findings)
//   - exitFindings (3) on rule violations
//   - exitClean (0) when clean
func checkGateFiles(toolName string, goFiles []string, exportsFlag string, stderr io.Writer) int {
	fset := token.NewFileSet()
	var violations []string
	var errs []string

	// Resolve module root once if possible so crossFreeAllowed matches
	// module-relative paths (e.g. tests/cgoprobe/probe.go).
	var modRoot string
	var pkgDir string
	if len(goFiles) > 0 {
		if abs, err := filepath.Abs(goFiles[0]); err == nil {
			pkgDir = filepath.Dir(abs)
			if root, rerr := moduleRoot(pkgDir); rerr == nil {
				modRoot = root
			}
		} else {
			pkgDir = filepath.Dir(goFiles[0])
		}
	}

	var parsedFiles []parsedGoFile
	for _, filename := range goFiles {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			errs = append(errs, fmt.Sprintf("parse %s: %v", filename, err))
			continue
		}
		rel := filename
		if modRoot != "" {
			if abs, err := filepath.Abs(filename); err == nil {
				if r, rerr := filepath.Rel(modRoot, abs); rerr == nil {
					rel = r
				}
			}
		}
		parsedFiles = append(parsedFiles, parsedGoFile{
			filename: filename,
			rel:      rel,
			file:     file,
		})
		violations = append(violations, checkAllocatorSymmetryFile(rel, fset, file)...)
		violations = append(violations, checkNoCallbacksFile(rel, fset, file)...)
	}

	if toolName == "cgo" && len(parsedFiles) > 0 {
		exportsPath, hasExports := resolveGateExports(pkgDir, exportsFlag)
		if hasExports {
			exports, err := readExports(exportsPath)
			if err != nil {
				errs = append(errs, err.Error())
			} else {
				dirViolations, derr := checkDirectivesParsed(pkgDir, parsedFiles, exports)
				if derr != nil {
					errs = append(errs, derr.Error())
				} else {
					violations = append(violations, dirViolations...)
				}
				violations = append(violations, checkWrappersParsed(pkgDir, parsedFiles, exports)...)
			}
		}
	}

	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(stderr, "gussetvet: %s\n", e)
		}
		if len(violations) > 0 {
			fmt.Fprintln(stderr, "gussetvet: violations found:")
			for _, v := range violations {
				fmt.Fprintf(stderr, "  - %s\n", v)
			}
		}
		return exitFailed
	}

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitFindings
	}

	return exitClean
}

type parsedGoFile struct {
	filename string
	rel      string
	file     *ast.File
}

// resolveGateExports resolves the export list for a cgo package in gate mode:
// explicit -exports flag > GUSSETVET_EXPORTS env var > <pkgDir>/exports.txt if present.
func resolveGateExports(pkgDir, exportsFlag string) (string, bool) {
	if exportsFlag != "" {
		return exportsFlag, true
	}
	if env := os.Getenv(envExports); env != "" {
		return env, true
	}
	if pkgDir != "" {
		candidate := filepath.Join(pkgDir, "exports.txt")
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// cleanEnv strips -toolexec flags from GOFLAGS in environ to prevent recursive
// gate invocations in child processes.
func cleanEnv(environ []string) []string {
	env := make([]string, 0, len(environ))
	for _, e := range environ {
		if strings.HasPrefix(e, "GOFLAGS=") {
			val := strings.TrimPrefix(e, "GOFLAGS=")
			fields := strings.Fields(val)
			var kept []string
			for i := 0; i < len(fields); i++ {
				f := fields[i]
				if f == "-toolexec" || f == "--toolexec" {
					i++ // skip value token as well
					continue
				}
				if strings.HasPrefix(f, "-toolexec=") || strings.HasPrefix(f, "--toolexec=") {
					continue
				}
				kept = append(kept, f)
			}
			if len(kept) > 0 {
				env = append(env, "GOFLAGS="+strings.Join(kept, " "))
			}
		} else {
			env = append(env, e)
		}
	}
	return env
}

func execTool(tool string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := exec.Command(tool, args...)
	cmd.Env = cleanEnv(os.Environ())
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(stderr, "gussetvet: failed to execute %s: %v\n", tool, err)
		return exitFailed
	}
	return exitClean
}
