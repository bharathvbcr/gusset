package main

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r1wrapper"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r4alloc"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r5cgo"
)

// Gusset static boundary gate (R1, R4, R5) built on go/analysis, go/packages,
// and a dedicated C-token preamble lexer.
func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `Usage: gussetvet [-exports file] [-tags list | -tag-matrix sets] [-nested-modules=bool] [-scan-module] [-r1=bool] [-r4=bool] [-r5=bool] [dir]

Checks the cgo shim in dir (default internal/ffi) and all packages across its
Go module and nested modules against the Gusset rules using go/analysis and
go/packages:
  - R5: every C function call in every package importing "C" carries #cgo
    noescape and #cgo nocallback; unlisted C.<fn> calls in dir are rejected;
    no //export callbacks anywhere.
  - R4: no C.free and no preamble free() or realloc(..., 0) outside the
    explicit tests/cgoprobe allowlist (via C-token lexer).
  - R1: every export in exports.txt has a Go wrapper in dir.

  -exports file          list of exported C symbols, one per line, '#' comments
                         allowed (default dir/exports.txt).
  -tags list             comma-separated build tags, as for go build -tags.
  -tag-matrix sets       semicolon-separated build-tag configurations to verify
                         in one run (e.g. "default;gusset_pkgconfig").
  -nested-modules=bool   scan nested Go modules under the repo root (default true).
  -scan-module           scan the Go module containing dir for R4 (no C.free)
                         and R5 (no //export) only, for nested modules without
                         an exports.txt.
  -r1 / -r4 / -r5        enable/disable individual passes (default true; disabling
                         emits a warning on stderr).

An empty or unreadable export list is an error: no export was checked.
Verdict-masking flags (-fix, -diff, -h=false) are refused.
`

// realMain parses args via fail-closed preflight and returns the process exit
// status: 0 clean (or -h), 1 a violation or check error, 2 a usage/preflight error.
func realMain(args []string, stdout, stderr io.Writer) int {
	p, err := parseCommandLine(args)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n\n%s", err, usage)
		return exitUsage
	}
	if p.help {
		fmt.Fprint(stdout, usage)
		return exitClean
	}
	for _, w := range p.warnings {
		fmt.Fprintf(stderr, "gussetvet: WARNING: %s\n", w)
	}
	if p.scanModule {
		return runModuleScan(p.targetDir, stdout, stderr)
	}
	return runPlan(p, stdout, stderr)
}

// runModuleScan checks the Go module containing targetDir for R4 (no C.free)
// and R5 (no //export) without requiring an exports.txt shim directory.
func runModuleScan(targetDir string, stdout, stderr io.Writer) int {
	root, err := moduleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return exitViolation
	}
	var violations []string
	crossFree, err := checkAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return exitViolation
	}
	violations = append(violations, crossFree...)

	callbacks, err := checkNoCallbacks(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
		return exitViolation
	}
	violations = append(violations, callbacks...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitViolation
	}
	fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
	fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	return exitClean
}

// buildContext is go/build's default context (GOOS, GOARCH, cgo, release tags)
// with tags added.
func buildContext(tags []string) *build.Context {
	ctx := build.Default
	ctx.BuildTags = append(append([]string(nil), build.Default.BuildTags...), tags...)
	return &ctx
}

// run checks targetDir against its own exports.txt with no build tags and
// returns the exit status.
func run(targetDir string, stdout, stderr io.Writer) int {
	return runWith(targetDir, "", nil, stdout, stderr)
}

// runWith checks targetDir against exportsFile (targetDir/exports.txt when
// empty), building with tags, and returns the process exit status.
func runWith(targetDir, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	p := cliPlan{
		targetDir:     targetDir,
		exportsFile:   exportsFile,
		tagSets:       [][]string{tags},
		nestedModules: true,
		enableR1:      true,
		enableR4:      true,
		enableR5:      true,
	}
	return runPlan(p, stdout, stderr)
}

func runPlan(p cliPlan, stdout, stderr io.Writer) int {
	exportsFile := p.exportsFile
	if exportsFile == "" {
		exportsFile = filepath.Join(p.targetDir, "exports.txt")
	}
	exports, err := readExports(exportsFile)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return exitViolation
	}

	root, err := moduleRoot(p.targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return exitViolation
	}

	violations, err := analyzePlan(p, root, exports)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return exitViolation
	}

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitViolation
	}

	if p.enableR5 {
		fmt.Fprintln(stdout, "gussetvet: R5 checks passed (all C calls carry noescape and nocallback)")
	}
	if p.enableR4 {
		fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free()/realloc(..., 0) under %s)\n", root)
	}
	if p.enableR5 {
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	}
	if p.enableR1 {
		fmt.Fprintln(stdout, "gussetvet: R1 checks passed (every export has a Go wrapper)")
	}
	return exitClean
}

// checkDirectives runs the r5cgo directive analyzer on the compiled files of dir.
func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	exportSet := make(map[string]bool)
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		exportSet[fn] = true
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(filenames))
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		files = append(files, file)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}
	a := r5cgo.NewAnalyzer(r5cgo.Config{
		TargetDir:     absDir,
		Exports:       exportSet,
		SkipCallbacks: true,
	})
	return runAnalyzerOnFiles(a, fset, files, "")
}

// packageFiles returns the non-test .go files in dir matching ctx.
func packageFiles(ctx *build.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := ctx.MatchFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("build constraints for %s: %w", filepath.Join(dir, name), err)
		}
		if match {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files, nil
}

// moduleRoot returns the directory of the nearest go.mod at or above dir.
func moduleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("cannot stat %s: %w", filepath.Join(d, "go.mod"), err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod at or above %s, so there is no module to scan", abs)
		}
	}
}

// checkAllocatorSymmetry enforces R4 over a single module root using r4alloc.Analyzer.
func checkAllocatorSymmetry(root string) ([]string, error) {
	a := r4alloc.NewAnalyzer(r4alloc.Config{RootDir: root})
	var violations []string
	err := walkGo(root, func(_ string, fset *token.FileSet, file *ast.File) {
		vs, _ := runAnalyzerOnFiles(a, fset, []*ast.File{file}, root)
		violations = append(violations, vs...)
	})
	return violations, err
}

// checkNoCallbacks enforces the R5 //export ban over a single module root using r5cgo.Analyzer.
func checkNoCallbacks(root string) ([]string, error) {
	a := r5cgo.NewAnalyzer(r5cgo.Config{
		RootDir:        root,
		SkipDirectives: true,
	})
	var violations []string
	err := walkGo(root, func(_ string, fset *token.FileSet, file *ast.File) {
		vs, _ := runAnalyzerOnFiles(a, fset, []*ast.File{file}, root)
		violations = append(violations, vs...)
	})
	return violations, err
}

// checkWrappers enforces R1 on the compiled files of dir using r1wrapper.Analyzer.
func checkWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(filenames))
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		files = append(files, file)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}
	a := r1wrapper.NewAnalyzer(r1wrapper.Config{
		TargetDir: absDir,
		Exports:   exports,
	})
	return runAnalyzerOnFiles(a, fset, files, "")
}

// walkGo parses every .go file of the module at root, test files included.
func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == root && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		visit(rel, fset, file)
		return nil
	})
}

// replaceTarget matches the local-directory right-hand side of a go.mod replace
// directive, in the single-line and the block form.
var replaceTarget = regexp.MustCompile(`=>\s*"?(\.{1,2}/[^\s"]*|\.)"?\s*(//.*)?$`)

// replacedDirs returns the directories root's go.mod replaces a module with.
func replacedDirs(root string) (map[string]bool, error) {
	lines, err := readLines(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read go.mod in %s: %w", root, err)
	}
	dirs := map[string]bool{}
	for _, line := range lines {
		if m := replaceTarget.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			dirs[filepath.Join(root, filepath.FromSlash(m[1]))] = true
		}
	}
	return dirs, nil
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// readExports reads the export list at path: one symbol per line, blank lines
// and '#' comments dropped. A list with no symbol is an error.
func readExports(path string) ([]string, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}
