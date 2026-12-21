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

	"github.com/bharathvbcr/gusset/tools/internal/vetcore"
)

// R5 enforcer:
// Every #cgo import of a Rust export carries #cgo noescape and #cgo nocallback;
// no export calls back into Go.
func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `Usage: gussetvet [-exports file] [-tags list] [-scan-module] [dir]

Checks the cgo shim in dir (default internal/ffi) and all cgo packages in its
Go module against the Gusset rules:
R5 (every referenced export carries #cgo noescape and #cgo nocallback,
package-wide across the module; no //export), R4 (no C.free, C.realloc, or
preprocessed C free/realloc on Rust memory in preambles or sibling .c/.h files)
and R1 (every export has a Go wrapper in dir).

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
	tags, err := vetcore.ParseTags(*tagList)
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
	root, err := vetcore.ModuleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return 1
	}
	var violations []string
	crossFree, err := vetcore.CheckAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, crossFree...)

	callbacks, err := vetcore.CheckNoCallbacks(root)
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

// buildContext is go/build's default context (GOOS, GOARCH, cgo, release
// tags) with tags added: the file set `go build -tags` would compile.
func buildContext(tags []string) *build.Context {
	return vetcore.BuildContext(tags)
}

// run checks targetDir against its own exports.txt with no build tags and
// returns the exit status.
func run(targetDir string, stdout, stderr io.Writer) int {
	return runWith(targetDir, "", nil, stdout, stderr)
}

// runWith checks targetDir against exportsFile (targetDir/exports.txt when
// empty), building with tags, and returns the process exit status.
func runWith(targetDir, exportsFile string, tags []string, stdout, stderr io.Writer) int {
	if exportsFile == "" {
		exportsFile = filepath.Join(targetDir, "exports.txt")
	}
	exports, err := vetcore.ReadExports(exportsFile)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v\n", err)
		return 1
	}

	root, err := vetcore.ModuleRoot(targetDir)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R4 and the R5 callback scan were not run\n", err)
		return 1
	}

	violations, err := vetcore.CheckModuleDirectives(root, targetDir, tags, exports)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: %v; R5 was not checked\n", err)
		return 1
	}

	crossFree, err := vetcore.CheckAllocatorSymmetry(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R4 scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, crossFree...)

	callbacks, err := vetcore.CheckNoCallbacks(root)
	if err != nil {
		fmt.Fprintf(stderr, "gussetvet: R5 callback scan failed: %v\n", err)
		return 1
	}
	violations = append(violations, callbacks...)

	ctx := vetcore.BuildContext(tags)
	wrappers, err := vetcore.CheckWrappers(ctx, targetDir, exports)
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

// Package-level wrappers preserving the internal test surface.
func checkDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return vetcore.CheckDirectives(ctx, dir, exports)
}

func checkAllocatorSymmetry(root string) ([]string, error) {
	return vetcore.CheckAllocatorSymmetry(root)
}

func checkNoCallbacks(root string) ([]string, error) {
	return vetcore.CheckNoCallbacks(root)
}

func checkWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	return vetcore.CheckWrappers(ctx, dir, exports)
}

func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	return vetcore.WalkGo(root, visit)
}
