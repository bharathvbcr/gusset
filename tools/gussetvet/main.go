package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
	"github.com/bharathvbcr/gusset/tools/gussetvet/cparse"
)

// Exit codes, the contract of tools/internal/cliexit. This is a module of its
// own, so an adopter can `go install` it, and cannot import that package.
const (
	exitClean    = 0
	exitFailed   = 1 // a check could not run; outranks exitFindings
	exitUsage    = 2
	exitFindings = 3
)

// R5 enforcer:
// Every #cgo import of a Rust export carries #cgo noescape and #cgo nocallback;
// no C trampoline bypasses those directives; no export calls back into Go.
//
// Supports both:
//   - Standard `go vet -vettool=$(which gussetvet) ./...` / multichecker mode
//   - Backward-compatible CLI mode: `gussetvet [-exports file] [-tags list] [dir]`
func main() {
	if isMulticheckerInvocation(os.Args[1:]) {
		multichecker.Main(analyzers.AllAnalyzers()...)
		return
	}
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// isMulticheckerInvocation reports whether args are intended for the standard
// go/analysis multichecker / unitchecker driver (e.g. `go vet -vettool=...`,
// `-V`, `-V=full`, `-flags`, `-json`, analyzer flags like `-gussetr4`, or a
// `.cfg` unitchecker config file). Plain `./...` directory patterns stay on
// the CLI path so `gussetvet ./...` runs the full CLI suite.
func isMulticheckerInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		if a == "-V" || strings.HasPrefix(a, "-V=") ||
			a == "-flags" || a == "-json" || a == "-source" || a == "-fix" || a == "-diff" ||
			strings.HasPrefix(a, "-gussetr1") || strings.HasPrefix(a, "-gussetr4") ||
			strings.HasPrefix(a, "-gussetr5") || strings.HasPrefix(a, "-gussetr6") {
			return true
		}
		if strings.HasSuffix(a, ".cfg") && !strings.HasPrefix(a, "-") {
			if fi, err := os.Stat(a); err != nil || fi.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}

const usage = `Usage:
  gussetvet [-exports file] [-tags list] [-scan-module] [dir ...]
  go vet -vettool=$(which gussetvet) ./...

Checks Go packages (default internal/ffi; supports multiple directories and
./... patterns), and all cgo packages under their Go modules, against the
Gusset rules:
R5 (every C.<fn> call carries #cgo noescape and #cgo nocallback, module-wide;
every C.<fn> call in a target with an export list is on that list; no direct or
transitive C trampolines in preambles or sibling .c files; no //export), R4 (no
C.free/C.realloc or C free/realloc including macros, parenthesized calls,
function pointers, and sibling .c files), R1 (every export has a Go wrapper),
and local Buffer/Submit usage (missing Free on NewBuffer/CallBuffer, Bytes()
after Free, ignored Submit tickets). R5's directive check, R1, and Buffer/Submit
checks read the files that go build compiles; R4 and the //export scan walk
every file of each Go module containing a target, whatever its build constraints.

  -exports file   list of exported C symbols, one per line, '#' comments allowed
                  (optional override; otherwise dir/exports.txt is read if
                  present, or C function declarations are discovered from
                  import "C" preambles automatically).
  -tags list      comma-separated build tags, as for go build -tags. Run once per
                  tag set you build with: -tags gusset_pkgconfig for Option A.
  -scan-module    scan the Go module containing dir for R4 (no C.free) and R5
                  (no //export) only, for nested modules without an exports.txt.
`

// warnRepeatedFlags inspects raw args before flag.Parse and warns on stderr if
// -tags or -exports is provided multiple times with different values, following
// a fail-closed discipline where silent overrides are surfaced explicitly.
func warnRepeatedFlags(args []string, stderr io.Writer) {
	seen := make(map[string]string)
	warned := make(map[string]bool)
	record := func(name, val string) {
		if prev, ok := seen[name]; ok && prev != val && !warned[name] {
			warned[name] = true
		}
		seen[name] = val
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		trimmed := strings.TrimLeft(a, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		if name != "tags" && name != "exports" {
			continue
		}
		if !hasEq && i+1 < len(args) {
			i++
			val = args[i]
		}
		record(name, val)
	}
	for _, name := range []string{"tags", "exports"} {
		if warned[name] {
			fmt.Fprintf(stderr, "gussetvet: WARNING: -%s was given more than once with different values; the last value (%q) decides\n", name, seen[name])
		}
	}
}

// realMain parses args and returns the process exit status: 0 clean (or -h),
// 1 operational error (unreadable exports, missing go.mod, parse failure),
// 2 usage error, 3 R1/R4/R5 violations found.
func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gussetvet", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	exports := fs.String("exports", "", "")
	tagList := fs.String("tags", "", "")
	scanModule := fs.Bool("scan-module", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return exitClean
		}
		fmt.Fprintf(stderr, "gussetvet: %v\n\n%s", err, usage)
		return exitUsage
	}
	exportsSet := false
	fs.Visit(func(f *flag.Flag) { exportsSet = exportsSet || f.Name == "exports" })
	if exportsSet && *exports == "" {
		fmt.Fprintf(stderr, "gussetvet: -exports needs a file\n\n%s", usage)
		return exitUsage
	}
	tags, err := parseTags(*tagList)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: -tags: %v\n\n%s", err, usage)
		return exitUsage
	}
	warnRepeatedFlags(args, stderr)
	if *scanModule {
		if exportsSet {
			fmt.Fprintf(stderr, "gussetvet: -scan-module cannot be combined with -exports\n\n%s", usage)
			return exitUsage
		}
		if fs.NArg() > 1 {
			fmt.Fprintf(stderr, "gussetvet: -scan-module expects at most one directory, got %d\n\n%s", fs.NArg(), usage)
			return exitUsage
		}
		targetDir := "."
		if fs.NArg() == 1 {
			targetDir = fs.Arg(0)
		}
		return runModuleScan(targetDir, stdout, stderr)
	}
	targetArgs := []string{"internal/ffi"}
	if fs.NArg() > 0 {
		targetArgs = fs.Args()
	}
	return runTargets(targetArgs, *exports, tags, stdout, stderr)
}

// runModuleScan checks the Go module containing targetDir for R4 (no C.free)
// and R5 (no //export) without requiring an exports.txt shim directory.
func runModuleScan(targetDir string, stdout, stderr io.Writer) int {
	root, err := moduleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return exitFailed
	}
	var violations []string
	crossFree, err := checkAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return exitFailed
	}
	violations = append(violations, crossFree...)

	callbacks, err := checkNoCallbacks(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
		return exitFailed
	}
	violations = append(violations, callbacks...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitFindings
	}
	fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
	fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	return exitClean
}

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// parseTags splits a -tags value on commas, as go build does, dropping empty
// entries.
func parseTags(s string) ([]string, error) {
	var tags []string
	for t := range strings.SplitSeq(s, ",") {
		if t == "" {
			continue
		}
		if !buildTag.MatchString(t) {
			return nil, fmt.Errorf("%q is not a build tag; separate tags with commas", t)
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// buildContext is go/build's default context (GOOS, GOARCH, cgo, release
// tags) with tags added: the file set `go build -tags` would compile.
func buildContext(tags []string) *build.Context {
	ctx := build.Default
	ctx.BuildTags = append(append([]string(nil), build.Default.BuildTags...), tags...)
	return &ctx
}

// run checks targetDir with no explicit exports file and no build tags and
// returns the exit status.
func run(targetDir string, stdout, stderr io.Writer) int {
	return runWith(targetDir, "", nil, stdout, stderr)
}

// runWith checks targetDir against exportsFile (optional override), building
// with tags, and returns the process exit status.
func runWith(targetDir, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	return runTargets([]string{targetDir}, exportsFile, tags, stdout, stderr)
}

type resolvedTarget struct {
	dir         string
	fromPattern bool
}

// runTargets expands targetArgs (explicit directories and/or ./... patterns)
// and enforces R5, R4, R1, and local Buffer/Submit rules across all targets.
func runTargets(targetArgs []string, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	ctx := buildContext(tags)

	var explicitExports []string
	if exportsFile != "" {
		var err error
		explicitExports, err = readExports(exportsFile)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}
	}

	targets, err := expandTargets(targetArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return exitFailed
	}
	if len(tags) > 0 {
		fmt.Fprintf(stderr, "gussetvet: WARNING: -tags=%s narrows R1/R5 analysis to files matching those build tags; files excluded by build constraints are not checked\n", strings.Join(tags, ","))
	}
	if !ctx.CgoEnabled {
		fmt.Fprintln(stderr, "gussetvet: WARNING: CGO_ENABLED=0 narrows analysis coverage; files requiring the cgo build tag are excluded")
	}

	var violations []string
	var roots []string
	seenRoots := make(map[string]bool)
	rootExports := make(map[string]map[string]bool)
	checkedCgoPkgs := 0
	checkedDirs := make(map[string]bool) // absolute dirs R5 already judged as targets

	for _, t := range targets {
		root, err := moduleRoot(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
			return exitFailed
		}
		if !seenRoots[root] {
			seenRoots[root] = true
			roots = append(roots, root)
		}

		cgoPkg, err := hasCgoImport(ctx, t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return exitFailed
		}
		if t.fromPattern && !cgoPkg {
			continue
		}

		var exports []string
		listed := true // false when exports were inferred from the preamble
		if exportsFile != "" {
			exports = explicitExports
		} else {
			defaultFile := filepath.Join(t.dir, "exports.txt")
			if _, statErr := os.Stat(defaultFile); statErr == nil {
				exports, err = readExports(defaultFile)
				if err != nil {
					fmt.Fprintf(stderr, "gussetvet: %v\n", err)
					return exitFailed
				}
			} else if !os.IsNotExist(statErr) {
				fmt.Fprintf(stderr, "gussetvet: cannot stat %s: %v\n", defaultFile, statErr)
				return exitFailed
			} else {
				listed = false
				exports, err = discoverPreambleExports(ctx, t.dir)
				if err != nil {
					fmt.Fprintf(stderr, "gussetvet: %v\n", err)
					return exitFailed
				}
				if len(exports) == 0 {
					if t.fromPattern {
						continue
					}
					fmt.Fprintf(stderr, "gussetvet: no exports found in %s (no exports.txt and no C function declarations in import \"C\" preamble); nothing was checked\n", t.dir)
					return exitFailed
				}
			}
		}

		checkedCgoPkgs++

		absDir, err := filepath.Abs(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: cannot resolve %s: %v\n", t.dir, err)
			return exitFailed
		}
		checkedDirs[absDir] = true

		exportSet := makeExportSet(exports)
		if rootExports[root] == nil {
			rootExports[root] = make(map[string]bool, len(exportSet))
		}
		for sym := range exportSet {
			rootExports[root][sym] = true
		}

		dirViolations, err := checkDirectivesForPackage(ctx, root, t.dir, true, listed, exportSet)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
			return exitFailed
		}
		violations = append(violations, dirViolations...)

		wrappers, err := checkWrappers(ctx, t.dir, exports)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R1 wrapper scan failed: %v\n", err)
			return exitFailed
		}
		violations = append(violations, wrappers...)
	}

	for _, root := range roots {
		moduleViolations, err := checkModuleDirectives(ctx, root, checkedDirs, rootExports[root])
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
			return exitFailed
		}
		violations = append(violations, moduleViolations...)

		crossFree, err := checkAllocatorSymmetry(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
			return exitFailed
		}
		violations = append(violations, crossFree...)

		callbacks, err := checkNoCallbacks(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
			return exitFailed
		}
		violations = append(violations, callbacks...)
	}

	targetDirs := make([]string, 0, len(targets))
	for _, t := range targets {
		targetDirs = append(targetDirs, t.dir)
	}
	usageViolations, err := checkBufferAndTicketUsage(ctx, targetDirs)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: buffer/ticket scan failed: %v\n", err)
		return exitFailed
	}
	violations = append(violations, usageViolations...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return exitFindings
	}

	for _, root := range roots {
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (all C calls under %s carry noescape and nocallback; no C trampolines)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free/C.realloc or C free/realloc on Rust-owned memory under %s)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	}
	if checkedCgoPkgs > 0 {
		fmt.Fprintln(stdout, "gussetvet: R1 checks passed (every export has a Go wrapper)")
	}
	fmt.Fprintln(stdout, "gussetvet: buffer and ticket checks passed")
	return exitClean
}

func makeExportSet(exports []string) map[string]bool {
	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		exportSet[fn] = true
	}
	return exportSet
}

// exemptCSymbols lists cgo built-in helpers and standard C scalar/stdint type
// names whose `C.<name>(x)` syntax is a Go/cgo conversion or helper rather than
// a call to a C function requiring #cgo noescape / nocallback.
var exemptCSymbols = map[string]bool{
	// cgo built-in helpers
	"GoBytes":   true,
	"GoString":  true,
	"GoStringN": true,
	"CString":   true,
	"CBytes":    true,

	// C built-in scalar types
	"char":          true,
	"schar":         true,
	"uchar":         true,
	"short":         true,
	"ushort":        true,
	"int":           true,
	"uint":          true,
	"long":          true,
	"ulong":         true,
	"longlong":      true,
	"ulonglong":     true,
	"float":         true,
	"double":        true,
	"complexfloat":  true,
	"complexdouble": true,
	"bool":          true,
	"_Bool":         true,
	"void":          true,

	// stdint / stddef / sys types
	"int8_t":         true,
	"int16_t":        true,
	"int32_t":        true,
	"int64_t":        true,
	"uint8_t":        true,
	"uint16_t":       true,
	"uint32_t":       true,
	"uint64_t":       true,
	"int_least8_t":   true,
	"int_least16_t":  true,
	"int_least32_t":  true,
	"int_least64_t":  true,
	"uint_least8_t":  true,
	"uint_least16_t": true,
	"uint_least32_t": true,
	"uint_least64_t": true,
	"int_fast8_t":    true,
	"int_fast16_t":   true,
	"int_fast32_t":   true,
	"int_fast64_t":   true,
	"uint_fast8_t":   true,
	"uint_fast16_t":  true,
	"uint_fast32_t":  true,
	"uint_fast64_t":  true,
	"intptr_t":       true,
	"uintptr_t":      true,
	"intmax_t":       true,
	"uintmax_t":      true,
	"size_t":         true,
	"ssize_t":        true,
	"ptrdiff_t":      true,
	"wchar_t":        true,
	"off_t":          true,
	"pid_t":          true,
	"uid_t":          true,
	"gid_t":          true,
	"mode_t":         true,
	"time_t":         true,
}

func isExemptCSymbol(name string) bool {
	if exemptCSymbols[name] {
		return true
	}
	return strings.HasPrefix(name, "struct_") ||
		strings.HasPrefix(name, "union_") ||
		strings.HasPrefix(name, "enum_")
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func fileImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

// checkDirectives enforces R5 on the cgo preambles of the single package in dir.
func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return checkDirectivesForPackage(ctx, "", dir, true, true, makeExportSet(exports))
}

// checkModuleDirectives enforces #cgo noescape/nocallback on every non-exempt
// C.<fn> call and detects direct/transitive C trampolines in the packages under
// root that import "C", except the absolute directories in checked, which
// runTargets already judged against their own export lists.
func checkModuleDirectives(ctx *build.Context, root string, checked map[string]bool, exportSet map[string]bool) ([]string, error) {
	dirs, err := walkPackageDirs(root)
	if err != nil {
		return nil, err
	}
	var violations []string
	for _, pkgDir := range dirs {
		if checked[pkgDir] {
			continue
		}
		v, err := checkDirectivesForPackage(ctx, root, pkgDir, false, false, exportSet)
		if err != nil {
			return nil, err
		}
		violations = append(violations, v...)
	}
	return violations, nil
}

// checkDirectivesForPackage enforces R5 on one package. isTarget marks a package
// named by the caller, where an absent cgo preamble is an error. listed says
// exportSet came from an export list, so a C call missing from it is a
// violation; a set inferred from the preamble cannot name libc functions that
// arrive through a system header.
func checkDirectivesForPackage(ctx *build.Context, root, dir string, isTarget, listed bool, exportSet map[string]bool) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !isTarget && len(filenames) == 0 {
		return nil, nil
	}
	fset := token.NewFileSet()
	type cRef struct {
		name   string
		line   int
		isCall bool
	}
	type cgoFile struct {
		display  string
		refs     []cRef
		allCRefs []string
	}
	packageDirectives := make(map[string]bool)
	var files []cgoFile
	var cUnits []*cparse.Unit
	sawCgo := false
	hasCImport := false

	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		display := filename
		if root != "" {
			if rel, rerr := filepath.Rel(root, filename); rerr == nil {
				if crossFreeAllowed[rel] || analyzers.CrossFreeAllowed(rel) {
					continue
				}
				if !isTarget {
					display = rel
				}
			}
		}
		fileHasC := fileImportsC(file)
		if fileHasC {
			hasCImport = true
		}
		for _, line := range preambleLines(file) {
			raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.text), "//"))
			text := strings.Join(strings.Fields(raw), " ")
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
				sawCgo = true
			}
		}
		if fileHasC {
			for _, pr := range extractPreambleBlocks(file, fset) {
				cUnits = append(cUnits, cparse.ParsePreamble(display, pr.text, cparse.ParseOptions{
					IncludeDirs: []string{dir},
					LineOffset:  pr.startLine - 1,
				}))
			}
		}
		var refs []cRef
		var allCRefs []string
		seen := make(map[string]int) // symbol name -> index in refs
		seenAny := make(map[string]bool)
		recordRef := func(name string, line int, isCall bool) {
			if idx, ok := seen[name]; ok {
				if isCall {
					refs[idx].isCall = true
				}
				return
			}
			seen[name] = len(refs)
			refs = append(refs, cRef{name: name, line: line, isCall: isCall})
		}
		if fileHasC {
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					sel, ok := unwrapParens(node.Fun).(*ast.SelectorExpr)
					if !ok {
						return true
					}
					pkg, ok := sel.X.(*ast.Ident)
					if !ok || pkg.Name != "C" || isExemptCSymbol(sel.Sel.Name) {
						return true
					}
					recordRef(sel.Sel.Name, fset.Position(sel.Pos()).Line, true)
				case *ast.SelectorExpr:
					pkg, ok := node.X.(*ast.Ident)
					if !ok || pkg.Name != "C" {
						return true
					}
					if !seenAny[node.Sel.Name] {
						seenAny[node.Sel.Name] = true
						allCRefs = append(allCRefs, node.Sel.Name)
					}
					if isTarget && exportSet[node.Sel.Name] {
						recordRef(node.Sel.Name, fset.Position(node.Pos()).Line, false)
					}
				}
				return true
			})
		}
		files = append(files, cgoFile{display: display, refs: refs, allCRefs: allCRefs})
	}

	if isTarget && !sawCgo {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}
	if !isTarget && !hasCImport {
		return nil, nil
	}

	// Parse sibling .c files in dir.
	cFiles, err := siblingCFiles(dir)
	if err != nil {
		return nil, err
	}
	for _, cf := range cFiles {
		unit, err := cparse.ParseFile(cf, cparse.ParseOptions{IncludeDirs: []string{dir}})
		if err == nil && unit != nil {
			cUnits = append(cUnits, unit)
		}
	}

	var violations []string
	for _, f := range files {
		for _, ref := range f.refs {
			if listed && ref.isCall && !exportSet[ref.name] {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R5: unlisted C.%s call is not in exports.txt",
					f.display, ref.line, ref.name))
			}
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, ref.name)
				if !packageDirectives[want] {
					violations = append(violations, fmt.Sprintf("%s: missing '%s' (line %d)", f.display, want, ref.line))
				}
			}
		}
	}

	// Detect direct and transitive C trampolines in preambles and sibling .c files.
	if len(exportSet) > 0 && len(cUnits) > 0 {
		graph := cparse.Merge(cUnits...)
		trampolines := graph.FindTrampolines(exportSet)
		trampMap := make(map[string]cparse.Trampoline, len(trampolines))
		for _, tr := range trampolines {
			trampMap[tr.Name] = tr
			violations = append(violations, fmt.Sprintf(
				"%s:%d: R5: C trampoline %s reaches export %s (%s), bypassing #cgo noescape/nocallback",
				tr.Def.Filename, tr.Def.Line, tr.Name, tr.Export, cparse.FormatChain(tr.Chain)))
		}
		if len(trampMap) > 0 {
			for _, f := range files {
				for _, name := range f.allCRefs {
					if tr, ok := trampMap[name]; ok {
						violations = append(violations, fmt.Sprintf(
							"%s: R5: C.%s invokes C trampoline reaching export %s (%s), bypassing #cgo noescape/nocallback",
							f.display, name, tr.Export, cparse.FormatChain(tr.Chain)))
					}
				}
			}
		}
	}

	return violations, nil
}

// walkPackageDirs returns all directories under root that belong to the module,
// using the same module-boundary rules as walkGo.
func walkPackageDirs(root string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", root, err)
	}
	replaced, err := replacedDirs(absRoot)
	if err != nil {
		return nil, err
	}
	var dirs []string
	err = filepath.WalkDir(absRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if path != absRoot {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == absRoot && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
				return filepath.SkipDir
			}
		}
		dirs = append(dirs, path)
		return nil
	})
	return dirs, err
}

// packageFiles returns the files of dir that the build compiles into the
// package under ctx: non-test .go files whose //go:build line and GOOS/GOARCH
// filename suffix ctx.MatchFile accepts.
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

func siblingCFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".c") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	sort.Strings(files)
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

// crossFreeAllowed lists the paths permitted to call C.free.
var crossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// checkAllocatorSymmetry enforces R4 statically across the module at root:
//   - Rejects Go C.free and C.realloc references (call, alias, value).
//   - Parses every import "C" preamble and sibling .c file with modernc.org/cc/v4
//     to reject free, realloc, (free)(p), (realloc)(p, n), macro aliases, and
//     function pointers, honoring tests/cgoprobe allowlisting.
func checkAllocatorSymmetry(root string) ([]string, error) {
	var violations []string
	seen := make(map[string]bool)
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			violations = append(violations, msg)
		}
	}

	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		if crossFreeAllowed[rel] || analyzers.CrossFreeAllowed(rel) {
			return
		}
		if fileImportsC(file) {
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && (sel.Sel.Name == "free" || sel.Sel.Name == "realloc") {
					add(fmt.Sprintf(
						"%s:%d: R4: C.%s on Rust-owned memory; use gusset_buf_free / Buffer.Free",
						rel, fset.Position(sel.Pos()).Line, sel.Sel.Name))
				}
				return true
			})
		}

		// Parse import "C" preambles using modernc.org/cc/v4.
		pkgDir := filepath.Dir(filepath.Join(root, rel))
		for _, pr := range extractPreambleBlocks(file, fset) {
			unit := cparse.ParsePreamble(rel, pr.text, cparse.ParseOptions{
				IncludeDirs: []string{pkgDir},
				LineOffset:  pr.startLine - 1,
			})
			for _, ref := range unit.AllocRefs {
				add(formatPreambleAllocViolation(rel, ref))
			}
		}
	})
	if err != nil {
		return nil, err
	}

	// Also scan sibling .c files in every module package directory.
	cErr := walkC(root, func(rel, absPath string) {
		if crossFreeAllowed[rel] || analyzers.CrossFreeAllowed(rel) {
			return
		}
		unit, err := cparse.ParseFile(absPath, cparse.ParseOptions{
			IncludeDirs: []string{filepath.Dir(absPath)},
		})
		if err != nil || unit == nil {
			return
		}
		for _, ref := range unit.AllocRefs {
			add(fmt.Sprintf(
				"%s:%d: R4: %s in C file; Rust memory is released only by its own *_free export",
				rel, ref.Line, ref.Symbol))
		}
	})
	if cErr != nil {
		return nil, cErr
	}

	return violations, nil
}

// checkNoCallbacks enforces the other half of R5: no Go function is exported
// to C via `//export`.
func checkNoCallbacks(root string) ([]string, error) {
	var violations []string
	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: R5: //export makes Go callable from C; Gusset exports must never call back into Go",
						rel, fset.Position(c.Pos()).Line))
				}
			}
		}
	})
	return violations, err
}

// checkWrappers requires a Go reference to every export in exports.txt from the
// ffi package.
func checkWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := packageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	used := map[string]bool{}
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" {
					used[sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	var violations []string
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		if !used[fn] {
			violations = append(violations, fmt.Sprintf(
				"%s: R1: export %s has no Go wrapper (no C.%s reference)", dir, fn, fn))
		}
	}
	return violations, nil
}

func formatPreambleAllocViolation(rel string, ref cparse.Ref) string {
	switch ref.Symbol {
	case "free":
		if ref.Kind == cparse.RefCall {
			return fmt.Sprintf(
				"%s:%d: R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
				rel, ref.Line)
		}
		return fmt.Sprintf(
			"%s:%d: R4: free reference in a cgo preamble; Rust memory is released only by its own *_free export",
			rel, ref.Line)
	default:
		return fmt.Sprintf(
			"%s:%d: R4: %s in a cgo preamble; Rust memory is released only by its own *_free export",
			rel, ref.Line, ref.Symbol)
	}
}

type preambleLine struct {
	text string
	pos  token.Pos
}

// importDoc returns the comment group attached to imp (either directly on the
// ImportSpec or on its enclosing single-spec GenDecl).
func importDoc(file *ast.File, imp *ast.ImportSpec) *ast.CommentGroup {
	if imp.Doc != nil {
		return imp.Doc
	}
	for _, d := range file.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
			for _, sp := range g.Specs {
				if sp == imp {
					return g.Doc
				}
			}
		}
	}
	return nil
}

// preambleLines returns the lines of the comment attached to `import "C"`.
func preambleLines(file *ast.File) []preambleLine {
	var out []preambleLine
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
			lines := strings.Split(c.Text, "\n")
			for i, l := range lines {
				out = append(out, preambleLine{text: l, pos: pos})
				if i+1 < len(lines) {
					pos += token.Pos(len(l) + 1)
				}
			}
		}
	}
	return out
}

type preambleBlock struct {
	text      string
	startLine int
}

func extractPreambleBlocks(file *ast.File, fset *token.FileSet) []preambleBlock {
	var out []preambleBlock
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, sp := range g.Specs {
						if sp == imp {
							doc = g.Doc
						}
					}
				}
			}
		}
		if doc == nil || len(doc.List) == 0 {
			continue
		}
		startLine := fset.Position(doc.List[0].Pos()).Line
		endLine := fset.Position(doc.List[len(doc.List)-1].End()).Line
		totalLines := endLine - startLine + 1
		if totalLines < 1 {
			totalLines = 1
		}
		lines := make([]string, totalLines)
		for _, c := range doc.List {
			cStart := fset.Position(c.Pos()).Line
			text := c.Text
			if strings.HasPrefix(text, "//") {
				idx := cStart - startLine
				if idx >= 0 && idx < len(lines) {
					lines[idx] = strings.TrimPrefix(text, "//")
				}
			} else if strings.HasPrefix(text, "/*") {
				inner := strings.TrimPrefix(text, "/*")
				inner = strings.TrimSuffix(inner, "*/")
				parts := strings.Split(inner, "\n")
				for i, part := range parts {
					idx := (cStart - startLine) + i
					if idx >= 0 && idx < len(lines) {
						lines[idx] = part
					}
				}
			}
		}
		out = append(out, preambleBlock{
			text:      strings.Join(lines, "\n"),
			startLine: startLine,
		})
	}
	return out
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
			if skipModuleDir(root, path, d.Name(), replaced) {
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

func walkC(root string, visit func(rel, absPath string)) error {
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipModuleDir(root, path, d.Name(), replaced) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".c") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		visit(rel, path)
		return nil
	})
}

func skipModuleDir(root, path, name string, replaced map[string]bool) bool {
	if path == root {
		return false
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
		return true
	}
	if filepath.Dir(path) == root && (name == "target" || name == "vendor") {
		return true
	}
	if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
		return true
	}
	return false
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
// and '#' comments dropped.
func readExports(path string) ([]string, error) {
	return analyzers.ReadExports(path)
}
