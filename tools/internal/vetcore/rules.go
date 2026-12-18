package vetcore

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// PackageFiles returns the non-test .go files of dir that ctx compiles.
func PackageFiles(ctx *build.Context, dir string) ([]string, error) {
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

// LoadPackages loads Go packages matching patterns under dir using
// golang.org/x/tools/go/packages with CleanEnv() and build tags. It fails
// closed on load errors, per-package errors, or empty package results.
func LoadPackages(dir string, tags []string, patterns ...string) ([]*packages.Package, error) {
	var buildFlags []string
	if len(tags) > 0 {
		buildFlags = append(buildFlags, "-tags="+strings.Join(tags, ","))
	}
	cfg := &packages.Config{
		Mode:       packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedModule,
		Dir:        dir,
		Env:        CleanEnv(),
		BuildFlags: buildFlags,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("packages.Load(%v): %w", patterns, err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("packages.Load(%v) returned no packages", patterns)
	}
	var pkgErrs []string
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			pkgErrs = append(pkgErrs, e.Error())
		}
	}
	if len(pkgErrs) > 0 {
		return nil, fmt.Errorf("packages.Load(%v) errors: %s", patterns, strings.Join(pkgErrs, "; "))
	}
	return pkgs, nil
}

// CheckFilesDirectives enforces R5 (#cgo noescape and #cgo nocallback) on a
// single package's Go files. When requireCgoPreamble is true, a package with no
// `#cgo` lines in any preamble returns an error.
func CheckFilesDirectives(filenames []string, exports []string, requireCgoPreamble bool) ([]string, error) {
	exportSet := makeExportSet(exports)
	fset := token.NewFileSet()
	type cgoFile struct {
		filename string
		refs     []string
	}
	packageDirectives := make(map[string]bool)
	var files []cgoFile
	sawCgo := false
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		for _, line := range PreambleLines(file) {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.Text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
				sawCgo = true
			}
		}
		var refs []string
		seen := make(map[string]bool)
		if ImportsC(file) {
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "C" || !exportSet[sel.Sel.Name] || seen[sel.Sel.Name] {
					return true
				}
				seen[sel.Sel.Name] = true
				refs = append(refs, sel.Sel.Name)
				return true
			})
		}
		files = append(files, cgoFile{filename: filename, refs: refs})
	}
	if requireCgoPreamble && !sawCgo {
		dir := ""
		if len(filenames) > 0 {
			dir = filepath.Dir(filenames[0])
		}
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}
	var violations []string
	for _, f := range files {
		for _, fn := range f.refs {
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, fn)
				if !packageDirectives[want] {
					violations = append(violations, fmt.Sprintf("%s: missing '%s'", f.filename, want))
				}
			}
		}
	}
	return violations, nil
}

// CheckDirectives enforces R5 on the package in dir using ctx.
func CheckDirectives(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := PackageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	if len(filenames) == 0 {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}
	return CheckFilesDirectives(filenames, exports, true)
}

// CheckModuleDirectives enforces R5 across targetDir (requiring #cgo lines)
// and every other package in the module at root that imports "C" and calls any
// export in exports.
func CheckModuleDirectives(root, targetDir string, tags []string, exports []string) ([]string, error) {
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", targetDir, err)
	}
	evalTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		evalTarget = absTarget
	}

	var buildFlags []string
	if len(tags) > 0 {
		buildFlags = append(buildFlags, "-tags="+strings.Join(tags, ","))
	}
	cfg := &packages.Config{
		Mode:       packages.NeedName | packages.NeedFiles | packages.NeedModule,
		Dir:        root,
		Env:        CleanEnv(),
		BuildFlags: buildFlags,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("packages.Load(./...): %w", err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("packages.Load(./...) returned no packages")
	}

	var violations []string
	var fatalErrs []string
	checkedTarget := false
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			if strings.Contains(e.Msg, "use of cgo in test") && len(pkg.GoFiles) > 0 {
				violations = append(violations, e.Error())
				continue
			}
			fatalErrs = append(fatalErrs, e.Error())
		}
		if len(pkg.GoFiles) == 0 {
			continue
		}
		pkgDir := filepath.Dir(pkg.GoFiles[0])
		evalPkgDir, err := filepath.EvalSymlinks(pkgDir)
		if err != nil {
			evalPkgDir = pkgDir
		}
		isTarget := evalPkgDir == evalTarget || pkgDir == absTarget
		if isTarget {
			checkedTarget = true
		}
		v, err := CheckFilesDirectives(pkg.GoFiles, exports, isTarget)
		if err != nil {
			return nil, err
		}
		violations = append(violations, v...)
	}
	if len(fatalErrs) > 0 {
		return nil, fmt.Errorf("packages.Load(./...) errors: %s", strings.Join(fatalErrs, "; "))
	}

	if !checkedTarget {
		// Fall back to checking targetDir directly (e.g. if targetDir is
		// excluded from ./... or has no matching build files).
		ctx := BuildContext(tags)
		v, err := CheckDirectives(ctx, targetDir, exports)
		if err != nil {
			return nil, err
		}
		violations = append(violations, v...)
	}
	return violations, nil
}

// CheckAllocatorSymmetry enforces R4 across the module at root:
//   - Go AST: rejects any C.free or C.realloc reference outside CrossFreeAllowed.
//   - Cgo preambles: runs the active C preprocessor (-E) and scans the expanded
//     token stream for any free or realloc identifier outside system headers and
//     CrossFreeAllowed.
//   - Sibling .c and .h files: runs the active C preprocessor (-E) and scans
//     the expanded token stream for any free or realloc identifier outside
//     system headers and CrossFreeAllowed.
func CheckAllocatorSymmetry(root string) ([]string, error) {
	cc, err := ResolveCC()
	if err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", root, err)
	}
	var violations []string
	seen := make(map[string]bool)
	addViolation := func(v string) {
		if !seen[v] {
			seen[v] = true
			violations = append(violations, v)
		}
	}

	err = WalkModuleFiles(absRoot, func(rel, absPath string) error {
		switch {
		case strings.HasSuffix(absPath, ".go"):
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, absPath, nil, parser.ParseComments)
			if err != nil {
				return fmt.Errorf("parse %s: %w", absPath, err)
			}
			v, err := CheckGoFileR4(rel, absPath, absRoot, fset, file, cc)
			if err != nil {
				return err
			}
			for _, item := range v {
				addViolation(item)
			}
		case strings.HasSuffix(absPath, ".c") || strings.HasSuffix(absPath, ".h"):
			v, err := CheckCFileR4(rel, absPath, absRoot, cc)
			if err != nil {
				return err
			}
			for _, item := range v {
				addViolation(item)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(violations)
	return violations, nil
}

// CheckNoCallbacks enforces that no Go file in root declares a //export callback.
func CheckNoCallbacks(root string) ([]string, error) {
	var violations []string
	err := WalkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		violations = append(violations, CheckFileNoCallbacks(rel, fset, file)...)
	})
	return violations, err
}

// CheckFileNoCallbacks checks a single parsed Go file for //export comments.
func CheckFileNoCallbacks(rel string, fset *token.FileSet, file *ast.File) []string {
	var violations []string
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//export ") {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R5: //export makes Go callable from C; Gusset exports must never call back into Go",
					rel, fset.Position(c.Pos()).Line))
			}
		}
	}
	return violations
}

// CheckWrappers requires a Go reference to every export in exports from the
// build-selected files of dir.
func CheckWrappers(ctx *build.Context, dir string, exports []string) ([]string, error) {
	filenames, err := PackageFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	return CheckFilesWrappers(dir, filenames, exports)
}

// CheckFilesWrappers checks that every export in exports has a C.<name>
// reference in filenames.
func CheckFilesWrappers(dir string, filenames []string, exports []string) ([]string, error) {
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

// WalkGo parses every .go file of the module at root, following Go's own
// directory rules (skipping ., _, testdata, root target/vendor, and nested
// modules unless locally replaced in go.mod).
func WalkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	return WalkModuleFiles(root, func(rel, path string) error {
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

// WalkModuleFiles visits every file in the Go module at root, respecting
// go.mod boundaries and local replace directives.
func WalkModuleFiles(root string, visit func(rel, absPath string) error) error {
	replaced, err := ReplacedDirs(root)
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
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		return visit(rel, path)
	})
}

func makeExportSet(exports []string) map[string]bool {
	exportSet := make(map[string]bool)
	for _, fn := range exports {
		fn = strings.TrimSpace(fn)
		if fn == "" || strings.HasPrefix(fn, "#") {
			continue
		}
		exportSet[fn] = true
	}
	return exportSet
}
