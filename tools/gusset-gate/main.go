// Command gusset-gate is a compiler gate interceptor for Go builds
// (go build -toolexec="gusset-gate" -a ./... and go test -toolexec="gusset-gate" -a ./...).
//
// It intercepts cgo and compile tool invocations before object files (.a / .o)
// are emitted. For non-standard-library compilation units, it enforces Gusset's
// R1, R4 (with host C preprocessor macro expansion over preambles and sibling
// .c/.h files), and R5 rules. Any violation or analysis failure writes
// diagnostics to stderr and exits with status 3, aborting the build before
// object emission.
package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/vetcore"
)

const (
	exitClean    = 0
	exitFailed   = 1
	exitUsage    = 2
	exitFindings = 3
)

const usage = `Usage: gusset-gate <tool> [args...]

Compiler gate for go build / go test via -toolexec:
  go build -toolexec="gusset-gate" -a ./...
  go test  -toolexec="gusset-gate" -a ./...

Intercepts cgo and compile invocations on non-stdlib packages and blocks
object emission (exit 3) on R1, R4 (including C preprocessor macro expansion
and sibling .c/.h files), or R5 violations.

Optional environment variables:
  GUSSET_EXPORTS  Path to exports.txt (overrides auto-discovery)
  CC              C compiler used for -E preprocessing (defaults to go env CC)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}
	if os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "-help" {
		fmt.Fprint(os.Stdout, usage)
		os.Exit(exitClean)
	}

	tool := os.Args[1]
	args := os.Args[2:]
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")

	// Only intercept compile and cgo invocations; pass through asm, link, etc.
	if toolName != "compile" && toolName != "cgo" {
		execTool(tool, args)
	}

	parsed := parseToolArgs(toolName, args)

	// 1. Toolchain version queries must be forwarded verbatim.
	if parsed.isVersionQuery {
		execTool(tool, args)
	}

	// 2. Skip cgo -dynimport pass (no Go source files) and invocations with no Go files.
	if parsed.isDynImport || len(parsed.goFiles) == 0 {
		execTool(tool, args)
	}

	// 3. Skip genuine standard library compilation units (strict GOROOT + EvalSymlinks,
	// never trusting //line directives).
	if isStandardLibrary(toolName, parsed, activeGOROOT(tool)) {
		execTool(tool, args)
	}

	// 4. Enforce Gusset rules on the compilation unit; fail closed on any error.
	if err := checkCompilationUnit(toolName, parsed); err != nil {
		fmt.Fprintf(os.Stderr, "gusset-gate: %v\n", err)
		os.Exit(exitFindings)
	}

	// 5. Clean: transparently delegate to the underlying tool.
	execTool(tool, args)
}

type parsedToolArgs struct {
	isVersionQuery bool
	isDynImport    bool
	hasStd         bool
	pkgPath        string
	outFile        string
	objDir         string
	srcDir         string
	goFiles        []string
}

// compileValueFlags lists cmd/compile flags that consume the next argument
// when not written in -flag=value form.
var compileValueFlags = map[string]bool{
	"D":              true,
	"I":              true,
	"asmhdr":         true,
	"bench":          true,
	"blockprofile":   true,
	"buildid":        true,
	"c":              true,
	"coveragecfg":    true,
	"cpuprofile":     true,
	"d":              true,
	"embedcfg":       true,
	"env":            true,
	"gendwarfinl":    true,
	"goversion":      true,
	"importcfg":      true,
	"installsuffix":  true,
	"json":           true,
	"lang":           true,
	"linkobj":        true,
	"memprofile":     true,
	"memprofilerate": true,
	"mutexprofile":   true,
	"o":              true,
	"p":              true,
	"pgoprofile":     true,
	"spectre":        true,
	"symabis":        true,
	"traceprofile":   true,
	"trimpath":       true,
}

// cgoValueFlags lists cmd/cgo flags (before `--`) that consume the next argument.
var cgoValueFlags = map[string]bool{
	"dynimport":    true,
	"dynout":       true,
	"dynpackage":   true,
	"exportheader": true,
	"gccgopkgpath": true,
	"gccgoprefix":  true,
	"importpath":   true,
	"ldflags":      true,
	"objdir":       true,
	"srcdir":       true,
	"trimpath":     true,
}

// ccValueFlags lists C compiler flags that may appear after `--` in cmd/cgo
// invocations and consume the next argument.
var ccValueFlags = map[string]bool{
	"I":         true,
	"D":         true,
	"U":         true,
	"isystem":   true,
	"iquote":    true,
	"include":   true,
	"imacros":   true,
	"o":         true,
	"x":         true,
	"arch":      true,
	"isysroot":  true,
	"framework": true,
	"F":         true,
	"MF":        true,
	"MT":        true,
	"MQ":        true,
}

// parseToolArgs parses cmd/compile or cmd/cgo arguments with full awareness of
// value-taking flags and `--`. It never misinterprets `-D -V` as a version
// query and never drops positional files starting with `-` after `--`.
func parseToolArgs(toolName string, args []string) parsedToolArgs {
	var p parsedToolArgs
	valueFlags := compileValueFlags
	if toolName == "cgo" {
		valueFlags = cgoValueFlags
	}

	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]

		if afterDoubleDash {
			if toolName == "compile" {
				// After `--`, every argument to compile is a positional file.
				p.goFiles = append(p.goFiles, arg)
				continue
			}
			// For cgo, `--` separates cgo flags from `[cc flags] file.go...`.
			if strings.HasPrefix(arg, "-") && !strings.HasSuffix(arg, ".go") {
				name, hasEq, _ := splitFlag(arg)
				if !hasEq && ccValueFlags[name] && i+1 < len(args) {
					i++
				}
				continue
			}
			if strings.HasSuffix(arg, ".go") {
				p.goFiles = append(p.goFiles, arg)
			}
			continue
		}

		if arg == "--" {
			afterDoubleDash = true
			continue
		}

		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			name, hasEq, val := splitFlag(arg)
			if name == "V" {
				p.isVersionQuery = true
			}
			if toolName == "compile" && name == "std" && !hasEq {
				p.hasStd = true
			}
			if valueFlags[name] {
				if !hasEq && i+1 < len(args) {
					i++
					val = args[i]
				}
				switch name {
				case "p", "importpath":
					p.pkgPath = val
				case "o":
					p.outFile = val
				case "objdir":
					p.objDir = val
				case "srcdir":
					p.srcDir = val
				case "dynimport":
					if val != "" {
						p.isDynImport = true
					}
				}
			}
			continue
		}

		// Positional argument before `--`.
		if strings.HasSuffix(arg, ".go") || toolName == "compile" {
			p.goFiles = append(p.goFiles, arg)
		}
	}
	return p
}

func splitFlag(arg string) (name string, hasEq bool, val string) {
	trimmed := strings.TrimPrefix(arg, "--")
	if len(trimmed) == len(arg) {
		trimmed = strings.TrimPrefix(arg, "-")
	}
	if eq := strings.IndexByte(trimmed, '='); eq >= 0 {
		return trimmed[:eq], true, trimmed[eq+1:]
	}
	return trimmed, false, ""
}

// activeGOROOT returns the GOROOT of the active Go toolchain.
func activeGOROOT(tool string) string {
	// If tool is <goroot>/pkg/tool/<os>_<arch>/{compile,cgo}, verify it against
	// runtime.GOROOT() or fall back to runtime.GOROOT().
	if gr := runtime.GOROOT(); gr != "" {
		return gr
	}
	abs, err := filepath.Abs(tool)
	if err == nil {
		// <goroot>/pkg/tool/<os>_<arch>/<tool>
		dir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(abs))))
		if fi, err := os.Stat(filepath.Join(dir, "src")); err == nil && fi.IsDir() {
			return dir
		}
	}
	return ""
}

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// fileOriginatesInDir verifies that BOTH the literal absolute path AND its
// symlink-resolved canonical path reside strictly inside dir.
func fileOriginatesInDir(filePath, dir string) bool {
	if filePath == "" || dir == "" {
		return false
	}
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

func isStandardImportPath(path string) bool {
	if path == "" || path == "command-line-arguments" || path == "main" {
		return false
	}
	i := strings.Index(path, "/")
	if i < 0 {
		i = len(path)
	}
	elem := path[:i]
	return !strings.Contains(elem, ".")
}

func isCgoGeneratedName(path string) bool {
	base := filepath.Base(path)
	return base == "_cgo_gotypes.go" || base == "_cgo_import.go" || strings.HasSuffix(base, ".cgo1.go")
}

func isWorkTempDir(dir string) bool {
	if dir == "" {
		return false
	}
	if tmp := os.Getenv("GOTMPDIR"); tmp != "" && fileOriginatesInDir(dir, tmp) {
		return true
	}
	return fileOriginatesInDir(dir, os.TempDir())
}

// isStandardLibrary performs strict GOROOT + EvalSymlinks verification across
// ALL input files without ever reading or trusting //line directives.
func isStandardLibrary(toolName string, parsed parsedToolArgs, goroot string) bool {
	if goroot == "" || len(parsed.goFiles) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	if toolName == "cgo" {
		// Every cgo input file must originate strictly in GOROOT.
		for _, f := range parsed.goFiles {
			path := resolveInputPath(f, parsed.srcDir)
			if !fileOriginatesInDir(path, cleanRoot) {
				return false
			}
		}
		return true
	}

	// For compile: genuine standard library builds always pass -std.
	if !parsed.hasStd {
		return false
	}

	// Verify whether pkgPath (if set) is a genuine stdlib package in GOROOT/src.
	validStdPkg := false
	if isStandardImportPath(parsed.pkgPath) {
		stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(parsed.pkgPath))
		if fi, err := os.Stat(stdDir); err == nil && fi.IsDir() && fileOriginatesInDir(stdDir, cleanRoot) {
			validStdPkg = true
		}
	}

	var outDir string
	if parsed.outFile != "" {
		if absOut, err := filepath.Abs(parsed.outFile); err == nil {
			outDir = filepath.Dir(absOut)
		}
	}
	outInWork := outDir != "" && isWorkTempDir(outDir)

	gorootCount := 0
	for _, f := range parsed.goFiles {
		if fileOriginatesInDir(f, cleanRoot) {
			gorootCount++
			continue
		}
		// Allow cgo-generated files (_cgo_gotypes.go, _cgo_import.go, *.cgo1.go)
		// ONLY when they sit in the compiler's $WORK output directory alongside
		// -o, for a verified GOROOT stdlib package, and alongside real GOROOT
		// source files. Never trust //line directives.
		if validStdPkg && outInWork && isCgoGeneratedName(f) {
			absF, err := filepath.Abs(f)
			if err == nil && filepath.Dir(absF) == outDir {
				continue
			}
		}
		return false
	}
	return gorootCount > 0
}

func resolveInputPath(f, srcDir string) string {
	if !filepath.IsAbs(f) && srcDir != "" {
		return filepath.Join(srcDir, f)
	}
	abs, err := filepath.Abs(f)
	if err != nil {
		return f
	}
	return abs
}

// isWorkGeneratedGoFile reports whether absPath is a cmd/go-generated file
// (_testmain.go, _cgo_gotypes.go, _cgo_import.go, *.cgo1.go) inside the build's
// temporary $WORK output directory.
func isWorkGeneratedGoFile(absPath, outFile string) bool {
	if outFile == "" {
		return false
	}
	absOut, err := filepath.Abs(outFile)
	if err != nil {
		return false
	}
	outDir := filepath.Dir(absOut)
	if filepath.Dir(absPath) != outDir || !isWorkTempDir(outDir) {
		return false
	}
	base := filepath.Base(absPath)
	return base == "_testmain.go" || isCgoGeneratedName(absPath)
}

func checkCompilationUnit(toolName string, parsed parsedToolArgs) error {
	var userGoFiles []string
	for _, f := range parsed.goFiles {
		abs := resolveInputPath(f, parsed.srcDir)
		if toolName == "compile" && isWorkGeneratedGoFile(abs, parsed.outFile) {
			continue
		}
		userGoFiles = append(userGoFiles, abs)
	}
	if len(userGoFiles) == 0 {
		return nil
	}

	pkgDir := filepath.Dir(userGoFiles[0])
	root, _ := vetcore.ModuleRoot(pkgDir)

	// Parse all user Go files and check whether any use cgo.
	fset := token.NewFileSet()
	type parsedFile struct {
		abs  string
		rel  string
		file *ast.File
	}
	var parsedFiles []parsedFile
	usesCgo := toolName == "cgo"
	for _, abs := range userGoFiles {
		file, err := parser.ParseFile(fset, abs, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", abs, err)
		}
		rel := relPath(root, abs)
		if vetcore.ImportsC(file) {
			usesCgo = true
		}
		parsedFiles = append(parsedFiles, parsedFile{
			abs:  abs,
			rel:  rel,
			file: file,
		})
	}

	// Find sibling .c and .h files in pkgDir.
	siblingCFiles, err := findSiblingCFiles(pkgDir)
	if err != nil {
		return fmt.Errorf("scan C files in %s: %w", pkgDir, err)
	}

	var cc []string
	if usesCgo || len(siblingCFiles) > 0 {
		cc, err = vetcore.ResolveCC()
		if err != nil {
			return fmt.Errorf("R4 C preprocessor unavailable: %w", err)
		}
	}

	var violations []string

	// R4 (Go AST + C preprocessor on preambles) and R5 (no //export).
	for _, pf := range parsedFiles {
		vR4, err := vetcore.CheckGoFileR4(pf.rel, pf.abs, root, fset, pf.file, cc)
		if err != nil {
			return fmt.Errorf("R4 check failed on %s: %w", pf.rel, err)
		}
		violations = append(violations, vR4...)
		violations = append(violations, vetcore.CheckFileNoCallbacks(pf.rel, fset, pf.file)...)
	}

	// R4 on sibling .c and .h files in pkgDir.
	if usesCgo || len(siblingCFiles) > 0 {
		for _, cPath := range siblingCFiles {
			cRel := relPath(root, cPath)
			vC, err := vetcore.CheckCFileR4(cRel, cPath, root, cc)
			if err != nil {
				return fmt.Errorf("R4 check failed on %s: %w", cRel, err)
			}
			violations = append(violations, vC...)
		}
	}

	// R5 (#cgo noescape / nocallback) and R1 (wrappers for target exports package).
	if usesCgo {
		exportsPath, isTargetExportsDir := discoverExportsFile(pkgDir, root)
		if exportsPath != "" {
			exports, err := vetcore.ReadExports(exportsPath)
			if err != nil {
				return fmt.Errorf("read exports %s: %w", exportsPath, err)
			}
			vR5, err := vetcore.CheckFilesDirectives(userGoFiles, exports, isTargetExportsDir)
			if err != nil {
				return fmt.Errorf("R5 check failed: %w", err)
			}
			violations = append(violations, vR5...)

			if isTargetExportsDir {
				vR1, err := vetcore.CheckFilesWrappers(pkgDir, userGoFiles, exports)
				if err != nil {
					return fmt.Errorf("R1 check failed: %w", err)
				}
				violations = append(violations, vR1...)
			}
		}
	}

	if len(violations) > 0 {
		var sb strings.Builder
		sb.WriteString("FFI contract violations detected (blocking object emission):\n")
		for _, v := range violations {
			sb.WriteString("  - ")
			sb.WriteString(v)
			sb.WriteByte('\n')
		}
		return errors.New(strings.TrimRight(sb.String(), "\n"))
	}

	// When inside a module, verify package loading via go/packages with
	// CleanEnv() (failing closed on load errors or empty package results).
	if root != "" {
		if _, err := vetcore.LoadPackages(pkgDir, nil, userGoFiles...); err != nil {
			return fmt.Errorf("package load failed (fail closed): %w", err)
		}
	}
	return nil
}

func relPath(root, abs string) string {
	if root != "" {
		if rel, err := filepath.Rel(root, abs); err == nil {
			return rel
		}
	}
	return abs
}

func findSiblingCFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".c") || strings.HasSuffix(name, ".h") {
			out = append(out, filepath.Join(dir, name))
		}
	}
	return out, nil
}

// discoverExportsFile finds the exports.txt list applicable to pkgDir and
// reports whether pkgDir is the primary FFI shim package (which must wrap all
// exports under R1 and carry #cgo lines).
func discoverExportsFile(pkgDir, root string) (exportsPath string, isTargetDir bool) {
	if envPath := os.Getenv("GUSSET_EXPORTS"); envPath != "" {
		return envPath, filepath.Dir(envPath) == pkgDir
	}
	local := filepath.Join(pkgDir, "exports.txt")
	if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
		return local, true
	}
	if root != "" {
		ffiExports := filepath.Join(root, "internal", "ffi", "exports.txt")
		if fi, err := os.Stat(ffiExports); err == nil && !fi.IsDir() {
			return ffiExports, false
		}
	}
	return "", false
}

func execTool(tool string, args []string) {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "gusset-gate: failed to execute %s: %v\n", tool, err)
		os.Exit(exitFailed)
	}
	os.Exit(exitClean)
}
