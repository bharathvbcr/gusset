package main

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/vetcheck"
)

// R5 enforcer:
// Every #cgo import (or Go 1.28 //cgo:func pragma) of a Rust export carries
// noescape and nocallback; no export calls back into Go.
func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `Usage: gussetvet [-exports file] [-tags list] [-scan-module] [dir]

Checks the cgo shim in dir (default internal/ffi) against the Gusset rules:
R5 (every referenced export carries #cgo noescape and #cgo nocallback,
package-wide, or equivalent Go 1.28 //cgo:func directives; no //export),
R4 (no C.free on Rust memory) and R1 (every export has a Go wrapper).
R5's directive check and R1 read the files of dir that go build compiles;
R4 and the //export scan walk every file of the Go module that contains dir,
whatever its build constraints.

  -exports file   list of exported C symbols, one per line, '#' comments allowed
                  (default dir/exports.txt). An adopter names its own list here.
  -tags list      comma-separated build tags, as for go build -tags. Run once per
                  tag set you build with: -tags gusset_pkgconfig for Option A.
  -scan-module    scan the Go module containing dir for R4 (no C.free) and R5
                  (no //export) only, for nested modules without an exports.txt.

An empty or unreadable export list is an error: no export was checked.
`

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
	if fs.NArg() > 1 {
		fmt.Fprintf(stderr, "gussetvet: want at most one directory, got %d\n\n%s", fs.NArg(), usage)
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
	if *scanModule {
		if exportsSet {
			fmt.Fprintf(stderr, "gussetvet: -scan-module cannot be combined with -exports\n\n%s", usage)
			return 2
		}
		targetDir := "."
		if fs.NArg() == 1 {
			targetDir = fs.Arg(0)
		}
		return runModuleScan(targetDir, stdout, stderr)
	}
	targetDir := "internal/ffi"
	if fs.NArg() == 1 {
		targetDir = fs.Arg(0)
	}
	return runWith(targetDir, *exports, tags, stdout, stderr)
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
// entries.
func parseTags(s string) ([]string, error) {
	var tags []string
	for _, t := range strings.Split(s, ",") {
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

func buildContext(tags []string) *build.Context {
	return vetcheck.BuildContext(tags)
}

func run(targetDir string, stdout, stderr io.Writer) int {
	return runWith(targetDir, "", nil, stdout, stderr)
}

func runWith(targetDir, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	if exportsFile == "" {
		exportsFile = filepath.Join(targetDir, "exports.txt")
	}
	exports, err := readExports(exportsFile)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return 1
	}
	ctx := buildContext(tags)

	violations, err := checkDirectives(ctx, targetDir, exports)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
		return 1
	}

	root, err := moduleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return 1
	}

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

	wrappers, err := checkWrappers(ctx, targetDir, exports)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R1 wrapper scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, wrappers...)

	if len(violations) > 0 {
		fmt.Fprintln(stderr, "gussetvet: violations found:")
		for _, v := range violations {
			fmt.Fprintf(stderr, "  - %s\n", v)
		}
		return 1
	}

	fmt.Fprintln(stdout, "gussetvet: R5 checks passed (all exports carry noescape and nocallback)")
	fmt.Fprintf(stdout, "gussetvet: R4 checks passed (no C.free or preamble free() on Rust-owned memory under %s)\n", root)
	fmt.Fprintf(stdout, "gussetvet: R5 checks passed (no //export callbacks from C into Go under %s)\n", root)
	fmt.Fprintln(stdout, "gussetvet: R1 checks passed (every export has a Go wrapper)")
	return 0
}

func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return vetcheck.CheckDirectives(ctx, dir, exports)
}

func moduleRoot(dir string) (string, error) {
	return vetcheck.ModuleRoot(dir)
}

func checkAllocatorSymmetry(root string) ([]string, error) {
	return vetcheck.CheckAllocatorSymmetry(root)
}

func checkNoCallbacks(root string) ([]string, error) {
	return vetcheck.CheckNoCallbacks(root)
}

func checkWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return vetcheck.CheckWrappers(ctx, dir, exports)
}

func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	return vetcheck.WalkGo(root, visit)
}

func readExports(path string) ([]string, error) {
	return vetcheck.ReadExports(path)
}
