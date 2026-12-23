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
	"strings"
)

// R5 enforcer:
// Every #cgo import of a Rust export carries #cgo noescape and #cgo nocallback;
// no export calls back into Go.
func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `Usage: gussetvet [-exports file] [-tags list] [-scan-module] [dir ...]

Checks Go packages (default internal/ffi; supports multiple directories and
./... patterns), and all cgo packages under their Go modules, against the
Gusset rules:
R5 (every C.<fn> call carries #cgo noescape and #cgo nocallback, module-wide;
every C.<fn> call in a target with an export list is on that list; no
//export), R4 (no C.free or preamble free()/realloc(..., 0) on Rust memory),
R1 (every export has a Go wrapper), and local Buffer/Submit usage (missing Free
on NewBuffer/CallBuffer, Bytes() after Free, ignored Submit tickets). R5's
directive check, R1, and Buffer/Submit checks read the files that go build
compiles; R4 and the //export scan walk every file of each Go module containing
a target, whatever its build constraints.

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
// 1 a violation or a check that could not run, 2 a usage error.
func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gussetvet", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	exports := fs.String("exports", "", "")
	tagList := fs.String("tags", "", "")
	scanModule := fs.Bool("scan-module", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		fmt.Fprintf(stderr, "gussetvet: %v\n\n%s", err, usage)
		return 2
	}
	exportsSet := false
	fs.Visit(func(f *flag.Flag) { exportsSet = exportsSet || f.Name == "exports" })
	if exportsSet && *exports == "" {
		fmt.Fprintf(stderr, "gussetvet: -exports needs a file\n\n%s", usage)
		return 2
	}
	tags, err := parseTags(*tagList)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: -tags: %v\n\n%s", err, usage)
		return 2
	}
	warnRepeatedFlags(args, stderr)
	if *scanModule {
		if exportsSet {
			fmt.Fprintf(stderr, "gussetvet: -scan-module cannot be combined with -exports\n\n%s", usage)
			return 2
		}
		if fs.NArg() > 1 {
			fmt.Fprintf(stderr, "gussetvet: -scan-module expects at most one directory, got %d\n\n%s", fs.NArg(), usage)
			return 2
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
		return 1
	}
	var violations []string
	crossFree, err := checkAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, crossFree...)

	callbacks, err := checkNoCallbacks(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, callbacks...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return 1
	}
	fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
	fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	return 0
}

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// parseTags splits a -tags value on commas, as go build does, dropping empty
// entries. Anything that is not a tag is a usage error: go build's legacy
// space-separated form, or a stray quote, would otherwise become one tag no
// file names, and the run would check the default build while the caller
// believed it checked theirs.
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
			return 1
		}
	}

	targets, err := expandTargets(targetArgs)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return 1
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
	checkedCgoPkgs := 0
	checkedDirs := make(map[string]bool) // absolute dirs R5 already judged as targets
	allExports := make(map[string]bool)  // union of target exports for module-wide C trampoline checks

	for _, t := range targets {
		root, err := moduleRoot(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
			return 1
		}
		if !seenRoots[root] {
			seenRoots[root] = true
			roots = append(roots, root)
		}

		cgoPkg, err := hasCgoImport(ctx, t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v\n", err)
			return 1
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
					return 1
				}
			} else if !os.IsNotExist(statErr) {
				fmt.Fprintf(stderr, "gussetvet: cannot stat %s: %v\n", defaultFile, statErr)
				return 1
			} else {
				listed = false
				exports, err = discoverPreambleExports(ctx, t.dir)
				if err != nil {
					fmt.Fprintf(stderr, "gussetvet: %v\n", err)
					return 1
				}
				if len(exports) == 0 {
					if t.fromPattern {
						continue
					}
					fmt.Fprintf(stderr, "gussetvet: no exports found in %s (no exports.txt and no C function declarations in import \"C\" preamble); nothing was checked\n", t.dir)
					return 1
				}
			}
		}

		checkedCgoPkgs++

		absDir, err := filepath.Abs(t.dir)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: cannot resolve %s: %v\n", t.dir, err)
			return 1
		}
		checkedDirs[absDir] = true

		exportSet := makeExportSet(exports)
		for sym := range exportSet {
			allExports[sym] = true
		}

		dirViolations, err := checkDirectivesForPackage(ctx, root, t.dir, true, listed, exportSet)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
			return 1
		}
		violations = append(violations, dirViolations...)

		wrappers, err := checkWrappers(ctx, t.dir, exports)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R1 wrapper scan failed: %v\n", err)
			return 1
		}
		violations = append(violations, wrappers...)
	}

	for _, root := range roots {
		moduleViolations, err := checkModuleDirectives(ctx, root, checkedDirs, allExports)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
			return 1
		}
		violations = append(violations, moduleViolations...)

		crossFree, err := checkAllocatorSymmetry(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
			return 1
		}
		violations = append(violations, crossFree...)

		callbacks, err := checkNoCallbacks(root)
		if err != nil {
			fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
			return 1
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
		return 1
	}
	violations = append(violations, usageViolations...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return 1
	}

	for _, root := range roots {
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (all C calls under %s carry noescape and nocallback)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
		fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	}
	if checkedCgoPkgs > 0 {
		fmt.Fprintln(stdout, "gussetvet: R1 checks passed (every export has a Go wrapper)")
	}
	fmt.Fprintln(stdout, "gussetvet: buffer and ticket checks passed")
	return 0
}

// checkDirectives enforces R5 on the cgo preambles and sibling C sources across
// every package in the module root (following walkGo's module-boundary rules)
// that imports "C" and matches ctx. targetDir must contain at least one `#cgo`
// preamble; every other package in the module is checked if it imports "C" or
// holds matching C sources.
//
// cmd/cgo merges `#cgo` lines across every file of the package it is actually
// building, so noescape and nocallback are one set per package. A file must
// carry both only for exports it references as C.<name>. A second file whose
// only `#cgo` line is LDFLAGS is not a violation when the directives live on
// the file that references the export, or on any other file in that build.
//
// Which files those are is packageFiles: //go:build lines, GOOS/GOARCH
// filename suffixes and the -tags the caller builds with, not every non-test
// .go file in the directory. A //go:build ignore file or a windows file on
// darwin is not part of the build, and its directives must not satisfy a
// reference in a file that is. A //go:build gusset_pkgconfig shim is part of
// the build only under -tags gusset_pkgconfig, and is checked then.
//
// C preamble trampolines and sibling .c/.h wrappers that call any symbol in
// exports.txt route calls around `#cgo noescape` and `#cgo nocallback`
// (DECISIONS.md 2026-10-08), so any export reference inside a C function body,
// #define macro body, or file-scope initializer is also reported as an R5
// violation.
//
// Directives are compared as whole lines. strings.Contains over the preamble
// matched on prefixes: `#cgo noescape gusset_cancel_all` contains
// `#cgo noescape gusset_cancel`, so deleting *both* directives for
// `gusset_cancel` left R5 reporting "checks passed". That is a live pair in
// exports.txt, not a hypothetical — and R5 is the rule that keeps cgo from
// treating Go pointers as escaping into C, so losing it on one export is silent.
//
// Parsed file by file rather than with parser.ParseDir, which staticcheck
// rejects as deprecated (SA1019) — so `staticcheck ./...` in the lint job
// exited 1 on every commit, the same way the forbidden-pattern audit used to.
// The documented replacement is golang.org/x/tools/go/packages, a dependency
// this check does not need: it reads cgo preambles out of comments and never
// asks which package a file belongs to.
//
// A directory with no preamble carrying `#cgo` lines is an error, not a pass:
// "R5 checks passed" having inspected no preamble is the failure mode this
// audit exists to prevent.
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

// checkDirectives enforces R5 on the cgo preambles and sibling C sources of
// the single package in dir.
func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return checkDirectivesForPackage(ctx, "", dir, true, true, makeExportSet(exports))
}

// checkModuleDirectives enforces #cgo noescape/nocallback on every non-exempt
// C.<fn> call and C trampoline checks on known exports in the packages under
// root that import "C" or contain C sources, except the absolute directories
// in checked, which runTargets already judged against their own export lists.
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
	cFilenames, err := packageCFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !isTarget && len(filenames) == 0 && len(cFilenames) == 0 {
		return nil, nil
	}
	fset := token.NewFileSet()
	type cRef struct {
		name   string
		line   int
		isCall bool
	}
	type cgoFile struct {
		display string
		refs    []cRef
	}
	packageDirectives := make(map[string]bool)
	var files []cgoFile
	var violations []string
	sawCgo := false
	hasCImport := false

	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		importsCFile := fileImportsC(file)
		if importsCFile {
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
		display := filename
		if root != "" {
			if rel, rerr := filepath.Rel(root, filename); rerr == nil {
				if crossFreeAllowed[rel] {
					continue
				}
				if !isTarget {
					display = rel
				}
			}
		}
		if importsCFile && len(exportSet) > 0 {
			cSrc, lineMap := preambleCSource(fset, file)
			if cSrc != "" {
				for _, tv := range findCExportTrampolines(tokenizeC(cSrc, lineMap), exportSet) {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: R5: C preamble trampoline references export %s; call C.%s directly from Go so #cgo noescape/nocallback apply",
						display, tv.line, tv.sym, tv.sym))
				}
			}
		}
		var refs []cRef
		seen := make(map[string]int) // symbol name -> index in refs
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
				if !isTarget {
					return true
				}
				pkg, ok := node.X.(*ast.Ident)
				if !ok || pkg.Name != "C" || !exportSet[node.Sel.Name] {
					return true
				}
				recordRef(node.Sel.Name, fset.Position(node.Pos()).Line, false)
			}
			return true
		})
		files = append(files, cgoFile{display: display, refs: refs})
	}
	if len(exportSet) > 0 {
		for _, filename := range cFilenames {
			display := filename
			if root != "" {
				if rel, rerr := filepath.Rel(root, filename); rerr == nil {
					if crossFreeAllowed[rel] {
						continue
					}
					if !isTarget {
						display = rel
					}
				}
			}
			src, err := os.ReadFile(filename)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", filename, err)
			}
			for _, tv := range findCExportTrampolines(tokenizeC(string(src), nil), exportSet) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R5: C trampoline references export %s; call C.%s directly from Go so #cgo noescape/nocallback apply",
					display, tv.line, tv.sym, tv.sym))
			}
		}
	}
	if isTarget && !sawCgo {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}
	if !isTarget && !hasCImport {
		return violations, nil
	}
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
	return violations, nil
}

// packageCFiles returns the .c and .h files of dir that ctx accepts.
func packageCFiles(ctx *build.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasSuffix(name, ".c") && !strings.HasSuffix(name, ".h")) {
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

// walkPackageDirs returns all directories under root that belong to the module,
// using the same module-boundary rules as walkGo.
func walkPackageDirs(root string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", root, err)
	}
	var dirs []string
	err = walkModuleDirs(absRoot, func(dir string) error {
		dirs = append(dirs, dir)
		return nil
	})
	return dirs, err
}

// packageFiles returns the files of dir that the build compiles into the
// package under ctx: non-test .go files whose //go:build line and GOOS/GOARCH
// filename suffix ctx.MatchFile accepts. R5's directive check and R1's wrapper
// scan both read exactly this list, so the two rules judge one file set. R1
// used to walk every .go file under dir, so a reference in a //go:build ignore
// file, another GOOS's file or a _test.go file (cgo refuses import "C" in
// tests) counted as a wrapper that no build compiles.
//
// _test.go stays out: the library build does not merge it. A MatchFile error is
// a failed check, not a file skipped: skipping it would hide its references.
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

// moduleRoot returns the directory of the nearest go.mod at or above dir: the
// tree the R4 and R5-callback scans walk.
//
// Derived from targetDir rather than the working directory. Those scans used to
// walk ".", so `gussetvet /path/to/repo/internal/ffi` run from anywhere but the
// repository root — which is how install.sh runs it — checked an unrelated
// directory and reported R4 and R5 as passed.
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
//
// `tests/cgoprobe` frees memory it malloc'd itself, and holds the deliberate
// cross-free that the ASan job runs as a negative test. Both are the point of that
// package, so it is named here rather than being excluded by a pattern that would
// also silently exempt future files.
var crossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// checkAllocatorSymmetry enforces R4 statically: Go must never call C.free or
// C.realloc on memory Rust allocated.
//
// Checked on the syntax tree for Go code and on comment-stripped C tokens for
// cgo preambles and sibling .c/.h files. Any reference to C.free or C.realloc —
// call or value — is a violation, as is any free or realloc identifier in C
// code (excluding struct member accesses like .free / ->free and distinct
// symbols like gusset_buf_free / gusset_status_free).
func checkAllocatorSymmetry(root string) ([]string, error) {
	fset := token.NewFileSet()
	var violations []string
	err := walkModuleFiles(root, func(path, rel string) error {
		if crossFreeAllowed[rel] {
			return nil
		}
		switch {
		case strings.HasSuffix(path, ".go"):
			file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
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
			violations = append(violations, scanPreambleR4(rel, fset, file)...)
		case strings.HasSuffix(path, ".c") || strings.HasSuffix(path, ".h"):
			src, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
			violations = append(violations, scanCFileR4(rel, string(src))...)
		}
		return nil
	})
	return violations, err
}

// checkNoCallbacks enforces the other half of R5: no Go function is exported
// to C. `//export` makes a Go function callable from C, and a Rust engine that
// reached it would be a Rust thread calling into Go — the callback every
// `#cgo nocallback` directive promises cgo will never happen.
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
// ffi package. An export with no wrapper is ABI surface nothing exercises or
// verifies from Go; exports_match proves the symbol exists, not that it is used.
// Only packageFiles count, the same set R5 checks.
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
			// c.Pos() is the first byte of the comment. A /* */ comment is one
			// ast.Comment spanning many physical lines; reporting every line at
			// that first position made an R4 free() on a later line look like
			// it was on the line of `/*`.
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

// walkGo parses every .go file of the module at root, test files included. It
// visits the directories `go build ./...` would: Go's own rule skips names that
// start with "." or "_", `testdata`, and any subdirectory holding its own
// go.mod (another module, which is where "./..." stops). That last rule is what
// keeps a linked worktree or clone nested under the repository (for example
// .claude/worktrees/*, each with its own go.mod) out of the scan. A nested
// module that root's go.mod points at with `replace ... => ./dir` is built into
// the module's binaries, so it is scanned anyway.
//
// Two names are skipped only directly under root, where they are build output
// and not source: `target` (cargo's output directory) and `vendor` (a dependency
// tree). Below root they are ordinary directories that Go compiles, so they are
// scanned: a name-based skip at any depth let internal/target/x.go hide a
// violation. A .git entry means nothing here; go.mod alone decides whether a
// directory belongs to the module, so `touch hidden/.git` hides nothing.
//
// Test files count: a cross-free in a test corrupts the heap just as well.
// Build constraints and -tags are not applied, unlike packageFiles: R4 and the
// //export scan judge every file whatever it builds under, so a C.free in a
// linux-only file fails a run on darwin too.
// walkModuleDirs visits every directory of the Go module at root that
// `go build ./...` would traverse: skipping names starting with "." or "_",
// `testdata`, root-only `target`/`vendor`, and subdirectories holding their own
// go.mod unless root's go.mod replaces them locally.
func walkModuleDirs(root string, visit func(dir string) error) error {
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if path != root {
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
		}
		return visit(path)
	})
}

// walkModuleFiles visits every non-directory file inside directories of the Go
// module at root, following walkModuleDirs's module-boundary rules.
func walkModuleFiles(root string, visit func(path, rel string) error) error {
	return walkModuleDirs(root, func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				rel = path
			}
			if err := visit(path, rel); err != nil {
				return err
			}
		}
		return nil
	})
}

func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	return walkModuleFiles(root, func(path, rel string) error {
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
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
		return map[string]bool{}, nil // a bare tree has no replacements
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
// and '#' comments dropped. A list with no symbol is an error, because every
// check below iterates it and would pass having inspected nothing.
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
