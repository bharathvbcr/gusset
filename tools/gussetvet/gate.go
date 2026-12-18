package main

import (
	"fmt"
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

// runGate implements the `-toolexec="<gussetvet> -gate"` protocol.
//
// It forwards `-V*` version queries verbatim, intercepts `cgo` and `compile`
// invocations on non-GOROOT compilation units, runs Gusset's R1, R4, and R5
// checks on the original Go source files, and exits with status 3 before
// object emission when any violation is found.
func runGate(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: gussetvet -gate <tool> [args...]")
		os.Exit(exitUsage)
	}

	tool := args[0]
	toolArgs := args[1:]

	// 1. Toolchain version queries must be forwarded verbatim without modifying stdout.
	if isVersionQuery(toolArgs) {
		execTool(tool, toolArgs)
	}

	// 2. Intercept cgo and compile; transparently pass through asm, link, buildid, etc.
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")
	switch toolName {
	case "cgo":
		goFiles := extractCgoGoFiles(toolArgs)
		if len(goFiles) == 0 || isStandardLibraryCgo(goFiles) {
			execTool(tool, toolArgs)
		}
		if err := enforceGateOnFiles(goFiles); err != nil {
			os.Exit(exitFindings)
		}
	case "compile":
		goFiles := extractCompileGoFiles(toolArgs)
		if len(goFiles) == 0 || isStandardLibraryCompile(toolArgs, goFiles) {
			execTool(tool, toolArgs)
		}
		origFiles := resolveCompileOrigFiles(goFiles)
		if err := enforceGateOnFiles(origFiles); err != nil {
			os.Exit(exitFindings)
		}
	default:
		execTool(tool, toolArgs)
	}

	execTool(tool, toolArgs)
}

func enforceGateOnFiles(origFiles []string) error {
	diagnostics, err := checkOriginalFiles(origFiles)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gussetvet-gate: %v\n", err)
		return err
	}
	if len(diagnostics) > 0 {
		for _, d := range diagnostics {
			fmt.Fprintln(os.Stderr, d)
		}
		return fmt.Errorf("gussetvet-gate: %d violation(s) found", len(diagnostics))
	}
	return nil
}

func isVersionQuery(args []string) bool {
	for _, a := range args {
		if a == "-V=full" || a == "-V" || strings.HasPrefix(a, "-V=") {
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

// extractCgoGoFiles returns the .go source files passed to cmd/cgo.
// cmd/go invokes cgo in two modes:
//   - source preprocessing: cgo [cgo-flags...] -- [cc-flags...] file1.go ...
//   - dynimport generation: cgo -dynpackage ... -dynimport ... -dynout _cgo_import.go
//
// Only source preprocessing (which separates Go inputs after "--") reads user .go files.
func extractCgoGoFiles(args []string) []string {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep == -1 {
		return nil
	}
	var goFiles []string
	for _, a := range args[sep+1:] {
		if strings.HasSuffix(a, ".go") && !strings.HasPrefix(a, "-") {
			goFiles = append(goFiles, a)
		}
	}
	return goFiles
}

func extractCompileGoFiles(args []string) []string {
	var goFiles []string
	for _, a := range args {
		if strings.HasSuffix(a, ".go") && !strings.HasPrefix(a, "-") {
			goFiles = append(goFiles, a)
		}
	}
	return goFiles
}

func resolveCompileOrigFiles(goFiles []string) []string {
	seen := make(map[string]bool)
	var orig []string
	for _, f := range goFiles {
		base := filepath.Base(f)
		if strings.HasPrefix(base, "_cgo_") || base == "_testmain.go" {
			continue
		}
		if strings.HasSuffix(f, ".cgo1.go") {
			for _, target := range cgoLineTargets(f) {
				if !seen[target] {
					seen[target] = true
					orig = append(orig, target)
				}
			}
			continue
		}
		if !seen[f] {
			seen[f] = true
			orig = append(orig, f)
		}
	}
	return orig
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

	// Furthermore, the resolved target of the file must also remain within dir.
	evalAbs, errAbs := filepath.EvalSymlinks(abs)
	if errAbs != nil {
		return false
	}
	return isUnderDir(evalAbs, cleanDir) || (errDir == nil && isUnderDir(evalAbs, evalDir))
}

func isStandardLibraryCgo(goFiles []string) bool {
	goroot := runtime.GOROOT()
	if goroot == "" || len(goFiles) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(goroot)
	for _, f := range goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			return false
		}
	}
	return true
}

func isStandardLibraryCompile(args []string, goFiles []string) bool {
	// Genuine standard library compiles always have -std set by cmd/go.
	if !hasStdFlag(args) {
		return false
	}

	goroot := runtime.GOROOT()
	if goroot == "" || len(goFiles) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	// 1. Pure Go standard library: ALL source files must originate in GOROOT.
	allInGoroot := true
	for _, f := range goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			allInGoroot = false
			break
		}
	}
	if allInGoroot {
		return true
	}

	// 2. Cgo standard library packages: verify -p is a standard import path
	// existing in $GOROOT/src, and every file is either in GOROOT, a cgo
	// generated helper, or a *.cgo1.go whose //line targets all originate in
	// GOROOT. Requiring every file to pass prevents mixed stdlib+user evasion.
	pkgPath := getPkgPath(args)
	if pkgPath == "" || !isStandardImportPath(pkgPath) {
		return false
	}
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(pkgPath))
	fi, err := os.Stat(stdDir)
	if err != nil || !fi.IsDir() {
		return false
	}
	sawGorootSource := false
	for _, f := range goFiles {
		base := filepath.Base(f)
		switch {
		case fileOriginatesInDir(f, cleanRoot):
			sawGorootSource = true
		case strings.HasPrefix(base, "_cgo_"):
			continue
		case strings.HasSuffix(f, ".cgo1.go"):
			if !cgoFileOriginatesFromGoroot(f, cleanRoot) {
				return false
			}
			sawGorootSource = true
		default:
			return false
		}
	}
	return sawGorootSource
}

func getPkgPath(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-p" && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], "-p=") {
			return strings.TrimPrefix(args[i], "-p=")
		}
	}
	return ""
}

func isStandardImportPath(path string) bool {
	i := strings.Index(path, "/")
	if i < 0 {
		i = len(path)
	}
	elem := path[:i]
	return !strings.Contains(elem, ".")
}

func cgoFileOriginatesFromGoroot(file, cleanRoot string) bool {
	targets := cgoLineTargets(file)
	if len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		if !fileOriginatesInDir(target, cleanRoot) {
			return false
		}
	}
	return true
}

// cleanEnv returns os.Environ() with any `-toolexec` flag stripped from GOFLAGS
// to prevent recursive gate invocation in child go commands.
func cleanEnv() []string {
	return stripToolexecFromEnv(os.Environ())
}

func stripToolexecFromEnv(environ []string) []string {
	var env []string
	for _, e := range environ {
		if strings.HasPrefix(e, "GOFLAGS=") {
			val := strings.TrimPrefix(e, "GOFLAGS=")
			fields := strings.Fields(val)
			var kept []string
			for i := 0; i < len(fields); i++ {
				f := fields[i]
				if f == "-toolexec" {
					i++ // skip flag value
					continue
				}
				if strings.HasPrefix(f, "-toolexec=") {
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

func execTool(tool string, args []string) {
	cmd := exec.Command(tool, args...)
	cmd.Env = cleanEnv()
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "gussetvet-gate: failed to execute %s: %v\n", tool, err)
		os.Exit(exitFailed)
	}
	os.Exit(exitClean)
}
