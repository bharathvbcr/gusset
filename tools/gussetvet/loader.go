package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r1wrapper"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r4alloc"
	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r5cgo"
)

// discoverModules finds the root module and, when includeNested is true, every
// workspace module listed in go.work and every non-hidden nested module
// containing a go.mod under root (such as bench/r14/host, bench/seed/go,
// bench/seed/esc).
//
// Directories starting with "." or "_", `testdata`, and root-level `target` or
// `vendor` are skipped, so linked worktrees under `.claude/worktrees/*` are
// never scanned.
func discoverModules(root string, includeNested bool) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve module root %s: %w", root, err)
	}
	seen := map[string]bool{absRoot: true}
	modules := []string{absRoot}

	if !includeNested {
		return modules, nil
	}

	// 1. Check go.work at root if present.
	workDirs, err := parseGoWorkDirs(absRoot)
	if err != nil {
		return nil, err
	}
	for _, d := range workDirs {
		if !seen[d] {
			seen[d] = true
			modules = append(modules, d)
		}
	}

	// 2. Walk root for non-hidden nested go.mod modules.
	err = filepath.WalkDir(absRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		if path == absRoot {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
			return filepath.SkipDir
		}
		if filepath.Dir(path) == absRoot && (name == "target" || name == "vendor") {
			return filepath.SkipDir
		}
		if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
			if !seen[path] {
				seen[path] = true
				modules = append(modules, path)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("discover nested modules under %s: %w", absRoot, err)
	}

	sort.Strings(modules[1:])
	return modules, nil
}

var goWorkUseLine = regexp.MustCompile(`^(?:use\s+)?"?([^"\s]+)"?(?:\s*//.*)?$`)

// parseGoWorkDirs extracts module directories from go.work if one exists in root.
func parseGoWorkDirs(root string) ([]string, error) {
	workPath := filepath.Join(root, "go.work")
	lines, err := readLines(workPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", workPath, err)
	}
	var dirs []string
	inBlock := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "use (") || line == "use(" {
			inBlock = true
			continue
		}
		if inBlock {
			if strings.HasPrefix(line, ")") {
				inBlock = false
				continue
			}
			if m := goWorkUseLine.FindStringSubmatch(line); m != nil {
				dir := filepath.Clean(filepath.Join(root, filepath.FromSlash(m[1])))
				if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
					dirs = append(dirs, dir)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "use ") {
			if m := goWorkUseLine.FindStringSubmatch(line); m != nil {
				dir := filepath.Clean(filepath.Join(root, filepath.FromSlash(m[1])))
				if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
					dirs = append(dirs, dir)
				}
			}
		}
	}
	return dirs, nil
}

// loadModulePackages loads every non-test package in modDir under the given
// build tags using file-and-imports mode (without NeedCompiledGoFiles/NeedSyntax,
// which would invoke cmd/cgo and pkg-config) and parses pkg.GoFiles directly so
// lint-only environments without libgusset.a or gusset.pc work fail-closed.
func loadModulePackages(modDir string, tags []string) ([]*packages.Package, *token.FileSet, error) {
	fset := token.NewFileSet()
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedModule,
		Dir:  modDir,
		Fset: fset,
	}
	if len(tags) > 0 {
		cfg.BuildFlags = []string{"-tags=" + strings.Join(tags, ",")}
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, nil, fmt.Errorf("load packages in %s (tags=%s): %w", modDir, formatTagSet(tags), err)
	}
	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			var msgs []string
			for _, e := range pkg.Errors {
				// Go refuses `import "C"` in _test.go files during go list; when
				// Tests is false, test-only cgo errors must not mask R1/R5 checks
				// on the non-test package files (which Go itself never compiles with tests).
				if strings.Contains(e.Msg, "use of cgo in test") {
					continue
				}
				msgs = append(msgs, e.Error())
			}
			if len(msgs) > 0 {
				return nil, nil, fmt.Errorf("package load errors in %s (%s, tags=%s): %s",
					modDir, pkg.PkgPath, formatTagSet(tags), strings.Join(msgs, "; "))
			}
		}
		for _, filename := range pkg.GoFiles {
			file, parseErr := parser.ParseFile(fset, filename, nil, parser.ParseComments)
			if parseErr != nil {
				return nil, nil, fmt.Errorf("parse error in %s: %w", filename, parseErr)
			}
			pkg.Syntax = append(pkg.Syntax, file)
		}
	}
	return pkgs, fset, nil
}

// runAnalyzerOnFiles executes a go/analysis.Analyzer directly against a parsed
// file set and collects any reported diagnostics formatted with file:line.
func runAnalyzerOnFiles(a *analysis.Analyzer, fset *token.FileSet, files []*ast.File, rootDir string) ([]string, error) {
	var diagnostics []string
	pass := &analysis.Pass{
		Analyzer: a,
		Fset:     fset,
		Files:    files,
		Report: func(d analysis.Diagnostic) {
			pos := fset.Position(d.Pos)
			filename := pos.Filename
			if rootDir != "" && filename != "" {
				if rel, err := filepath.Rel(rootDir, filename); err == nil && !strings.HasPrefix(rel, "..") {
					filename = rel
				}
			}
			if strings.HasPrefix(d.Message, "missing '#cgo ") && filename != "" {
				diagnostics = append(diagnostics, fmt.Sprintf("%s: %s", filename, d.Message))
			} else if pos.IsValid() && pos.Line > 0 {
				diagnostics = append(diagnostics, fmt.Sprintf("%s:%d: %s", filename, pos.Line, d.Message))
			} else if filename != "" {
				diagnostics = append(diagnostics, fmt.Sprintf("%s: %s", filename, d.Message))
			} else {
				diagnostics = append(diagnostics, d.Message)
			}
		},
	}
	if _, err := a.Run(pass); err != nil {
		return nil, err
	}
	return diagnostics, nil
}

// analyzePlan executes R1, R4, and R5 go/analysis passes over the root module
// and all discovered nested modules across every configured build-tag set.
func analyzePlan(p cliPlan, root string, exports []string) ([]string, error) {
	absTarget, err := filepath.Abs(p.targetDir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", p.targetDir, err)
	}
	evalTarget := absTarget
	if eval, err := filepath.EvalSymlinks(absTarget); err == nil {
		evalTarget = eval
	}

	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		exportSet[fn] = true
	}

	modules, err := discoverModules(root, p.nestedModules)
	if err != nil {
		return nil, err
	}

	var violations []string
	seenViolations := make(map[string]bool)
	addViolations := func(vs []string) {
		for _, v := range vs {
			if !seenViolations[v] {
				seenViolations[v] = true
				violations = append(violations, v)
			}
		}
	}

	// 1. Tag-matrix passes (R5 directives across every package importing "C",
	// and R1 export-wrapper check on targetDir) loaded via go/packages.
	if p.enableR5 || p.enableR1 {
		r5Analyzer := r5cgo.NewAnalyzer(r5cgo.Config{
			RootDir:       root,
			TargetDir:     absTarget,
			Exports:       exportSet,
			SkipCallbacks: true, // callbacks are scanned across all files below
		})
		r1Analyzer := r1wrapper.NewAnalyzer(r1wrapper.Config{
			TargetDir: absTarget,
			Exports:   exports,
		})

		for _, tagSet := range p.tagSets {
			sawTargetPkg := false
			for _, modDir := range modules {
				pkgs, fset, err := loadModulePackages(modDir, tagSet)
				if err != nil {
					return nil, err
				}
				for _, pkg := range pkgs {
					if len(pkg.Syntax) == 0 {
						continue
					}
					if packageMatchesDir(pkg, evalTarget) {
						sawTargetPkg = true
					}
					if p.enableR5 {
						vs, err := runAnalyzerOnFiles(r5Analyzer, fset, pkg.Syntax, root)
						if err != nil {
							return nil, fmt.Errorf("%v (tags=%s); R5 was not checked", err, formatTagSet(tagSet))
						}
						addViolations(vs)
					}
					if p.enableR1 {
						vs, err := runAnalyzerOnFiles(r1Analyzer, fset, pkg.Syntax, root)
						if err != nil {
							return nil, fmt.Errorf("R1 wrapper scan failed (tags=%s): %w", formatTagSet(tagSet), err)
						}
						addViolations(vs)
					}
				}
			}
			if !sawTargetPkg {
				return nil, fmt.Errorf("no compiled Go package found in %s (tags=%s); R5/R1 were not checked", p.targetDir, formatTagSet(tagSet))
			}
		}
	}

	// 2. Build-tag-independent passes across every .go file (including _test.go
	// and files gated by other OS build tags) in every discovered module:
	//   - R4 allocator symmetry (r4alloc.Analyzer)
	//   - R5 //export callback ban (r5cgo.Analyzer, callbacks-only)
	if p.enableR4 || p.enableR5 {
		r4Analyzer := r4alloc.NewAnalyzer(r4alloc.Config{RootDir: root})
		cbAnalyzer := r5cgo.NewAnalyzer(r5cgo.Config{
			RootDir:        root,
			SkipDirectives: true,
		})

		for _, modDir := range modules {
			fset := token.NewFileSet()
			var modFiles []*ast.File
			err := walkGo(modDir, func(_ string, fileFset *token.FileSet, file *ast.File) {
				// Re-use the file from walkGo's FileSet by running per-file or collecting with shared fset.
				if p.enableR4 {
					vs, _ := runAnalyzerOnFiles(r4Analyzer, fileFset, []*ast.File{file}, root)
					addViolations(vs)
				}
				if p.enableR5 {
					vs, _ := runAnalyzerOnFiles(cbAnalyzer, fileFset, []*ast.File{file}, root)
					addViolations(vs)
				}
				_ = modFiles
			})
			_ = fset
			if err != nil {
				return nil, fmt.Errorf("scan module %s: %w", modDir, err)
			}
		}
	}

	return violations, nil
}

func packageMatchesDir(pkg *packages.Package, evalTarget string) bool {
	for _, f := range pkg.GoFiles {
		dir, err := filepath.Abs(filepath.Dir(f))
		if err != nil {
			dir = filepath.Clean(filepath.Dir(f))
		}
		if eval, err := filepath.EvalSymlinks(dir); err == nil {
			dir = eval
		}
		if dir == evalTarget {
			return true
		}
	}
	return false
}

func formatTagSet(tags []string) string {
	if len(tags) == 0 {
		return "default"
	}
	return strings.Join(tags, ",")
}
