package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
)

var lintSteps = []string{
	"gofmt",
	"go-vet",
	"gussetvet",
	"staticcheck",
	"govulncheck",
	"forbidden-patterns",
	"version-parity",
	"cargo-clippy",
	"cargo-fmt",
	"cargo-deny",
}

// Split forbidden-pattern literals, in the messages as well as the patterns,
// so the forbidden-patterns audit does not fire on this file itself.
// TestForbiddenPatternsDoNotMatchTheirOwnSource holds both.
var forbiddenPatterns = []struct {
	pattern  string
	message  string
	codeOnly bool
}{
	{"//go:" + "link" + "name", "linkname forbidden (R13)", false},
	{"asmcgo" + "call", "asmcgo" + "call forbidden (R13)", true},
	{"pure" + "go", "pure" + "go forbidden (R13)", true},
	{"cgocheck" + "=0", "GODEBUG cgocheck" + "=0 forbidden", false},
	{"invalidptr" + "=0", "GODEBUG invalidptr" + "=0 forbidden", false},
	{"//" + "nolint", "//" + "nolint is not honored by staticcheck; use //lint:ignore <CHECK> <reason>", false},
}

type lintConfig struct {
	root        string
	toolRoot    string
	versionsEnv string
	versions    map[string]string
	env         []string
	stdout      io.Writer
	stderr      io.Writer
}

func runLint(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rootFlag := fs.String("root", "", "repository root to lint (defaults to LINT_ROOT or current directory)")
	versionsFlag := fs.String("versions", "", "path to versions.env")
	noSummary := fs.Bool("no-summary", false, "omit toolchain header and summary footer (used when invoked per-step by lint.sh)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) > 0 {
		switch rest[0] {
		case "list":
			fmt.Fprintln(stdout, strings.Join(lintSteps, " "))
			return 0
		case "install":
			cfg, err := buildLintConfig(*rootFlag, *versionsFlag, stdout, stderr)
			if err != nil {
				fmt.Fprintf(stderr, "cigate lint: %v\n", err)
				return 1
			}
			if err := cfg.installTools(); err != nil {
				return 1
			}
			return 0
		}
	}

	cfg, err := buildLintConfig(*rootFlag, *versionsFlag, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "cigate lint: %v\n", err)
		return 1
	}

	steps := rest
	if len(steps) == 0 {
		steps = lintSteps
	}

	if !*noSummary {
		goVer := strings.TrimSpace(runCapture(cfg.root, cfg.env, "go", "version"))
		if goVer == "" {
			goVer = runtime.Version()
		}
		fmt.Fprintf(stdout, "toolchain: %s\n", goVer)
	}

	skipSet := parseWordSet(getEnv(cfg.env, "LINT_SKIP"))
	status := 0
	notVerified := false
	var summary strings.Builder

	for _, s := range steps {
		if skipSet[s] {
			fmt.Fprintf(stdout, "== %s: SKIPPED (explicit, LINT_SKIP)\n", s)
			fmt.Fprintf(&summary, "%s SKIPPED (explicit)\n", s)
			status = 1
			continue
		}
		if !*noSummary {
			fmt.Fprintf(stdout, "== %s\n", s)
		}
		res, err := cfg.runStep(s)
		if err != nil {
			fmt.Fprintf(&summary, "%s FAIL\n", s)
			status = 1
			continue
		}
		if s == "version-parity" && res == stepNotVerified {
			fmt.Fprintf(&summary, "%s NOT VERIFIED (release window)\n", s)
			notVerified = true
		} else {
			fmt.Fprintf(&summary, "%s PASS\n", s)
		}
	}

	if !*noSummary {
		fmt.Fprintf(stdout, "\nlint summary\n%s", summary.String())
		switch {
		case status != 0:
			fmt.Fprintln(stderr, "lint: NOT clean; at least one step failed or was skipped")
		case notVerified:
			fmt.Fprintln(stderr, "lint: no step failed, but at least one is NOT VERIFIED (release window); it is not a PASS")
		default:
			fmt.Fprintln(stdout, "lint: every step passed")
		}
	}
	return status
}

func buildLintConfig(rootFlag, versionsFlag string, stdout, stderr io.Writer) (*lintConfig, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	root := rootFlag
	if root == "" {
		root = os.Getenv("LINT_ROOT")
	}
	if root == "" {
		root = cwd
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}

	toolRoot := cwd
	if _, err := os.Stat(filepath.Join(toolRoot, "tools", "gussetvet", "main.go")); err != nil {
		if _, err2 := os.Stat(filepath.Join(root, "tools", "gussetvet", "main.go")); err2 == nil {
			toolRoot = root
		}
	}

	versionsPath := versionsFlag
	if versionsPath == "" {
		cand := filepath.Join(root, "tools", "ci", "versions.env")
		if _, err := os.Stat(cand); err == nil {
			versionsPath = cand
		} else {
			cand2 := filepath.Join(toolRoot, "tools", "ci", "versions.env")
			if _, err := os.Stat(cand2); err == nil {
				versionsPath = cand2
			}
		}
	}
	versions := map[string]string{}
	if versionsPath != "" {
		v, err := parseVersionsEnv(versionsPath)
		if err != nil {
			return nil, err
		}
		versions = v
	}

	env := prependGoBin(os.Environ())
	return &lintConfig{
		root:        root,
		toolRoot:    toolRoot,
		versionsEnv: versionsPath,
		versions:    versions,
		env:         env,
		stdout:      stdout,
		stderr:      stderr,
	}, nil
}

func parseVersionsEnv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out, sc.Err()
}

type stepOutcome int

const (
	stepPass stepOutcome = iota
	stepNotVerified
)

func (c *lintConfig) runStep(name string) (stepOutcome, error) {
	switch name {
	case "gofmt":
		return stepPass, c.stepGofmt()
	case "go-vet":
		return stepPass, c.stepGoVet()
	case "gussetvet":
		return stepPass, c.stepGussetvet()
	case "staticcheck":
		return stepPass, c.stepStaticcheck()
	case "govulncheck":
		return stepPass, c.stepGovulncheck()
	case "forbidden-patterns":
		return stepPass, c.stepForbiddenPatterns()
	case "version-parity":
		return c.stepVersionParity()
	case "cargo-clippy":
		return stepPass, c.stepCargoClippy()
	case "cargo-fmt":
		return stepPass, c.stepCargoFmt()
	case "cargo-deny":
		return stepPass, c.stepCargoDeny()
	default:
		fmt.Fprintf(c.stderr, "cigate lint: unknown step %q (steps: %s)\n", name, strings.Join(lintSteps, " "))
		return stepPass, fmt.Errorf("unknown step %q", name)
	}
}

func (c *lintConfig) installTools() error {
	failed := false
	if v := c.versions["STATICCHECK_VERSION"]; v != "" {
		if err := c.runCmd(c.root, c.env, "go", "install", "honnef.co/go/tools/cmd/staticcheck@"+v); err != nil {
			failed = true
		}
	}
	if v := c.versions["GOVULNCHECK_VERSION"]; v != "" {
		if err := c.runCmd(c.root, c.env, "go", "install", "golang.org/x/vuln/cmd/govulncheck@"+v); err != nil {
			failed = true
		}
	}
	if v := c.versions["CARGO_DENY_VERSION"]; v != "" {
		if err := c.runCmd(c.root, c.env, "cargo", "install", "cargo-deny", "--locked", "--version", v); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("one or more tool installs failed")
	}
	return nil
}

// pinned returns the version versions.env pins for key. A missing pin is an
// error, not "accept whatever is installed": a check against an unpinned tool
// would report PASS for a run nobody can reproduce.
func (c *lintConfig) pinned(key string) (string, error) {
	v := c.versions[key]
	if v == "" {
		fmt.Fprintf(c.stderr, "%s is not set in %s; the step did not run\n", key, c.versionsEnv)
		return "", fmt.Errorf("%s not pinned", key)
	}
	return v, nil
}

func (c *lintConfig) needTool(tool, wantSubstr, installHint, versionFlag string) error {
	pathVal := getEnv(c.env, "PATH")
	bin, ok := lookPathInEnv(tool, pathVal)
	if !ok {
		fmt.Fprintf(c.stderr, "%s is not installed; run: %s (or tools/ci/lint.sh install)\n", tool, installHint)
		return fmt.Errorf("%s not installed", tool)
	}
	cmd := exec.Command(bin, versionFlag)
	cmd.Dir = c.root
	cmd.Env = c.env
	out, _ := cmd.CombinedOutput()
	lines := strings.Split(string(out), "\n")
	if len(lines) > 3 {
		lines = lines[:3]
	}
	have := strings.Join(lines, " ")
	if wantSubstr != "" && !strings.Contains(have, wantSubstr) {
		fmt.Fprintf(c.stderr, "%s is not the pinned %s (found: %s); run: %s (or tools/ci/lint.sh install)\n", tool, wantSubstr, strings.TrimSpace(have), installHint)
		return fmt.Errorf("%s version mismatch", tool)
	}
	return nil
}

func lookPathInEnv(tool, pathEnv string) (string, bool) {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, tool)
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

// --- Discovery: Go modules, build tags, exports.txt, standalone Cargo.toml ---

// gitTrackedFiles returns tracked files (slash-separated relative to root).
func gitTrackedFiles(root string, extraArgs ...string) ([]string, error) {
	args := append([]string{"ls-files", "-z"}, extraArgs...)
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			files = append(files, filepath.ToSlash(string(p)))
		}
	}
	return files, nil
}

// discoverGoModules returns directories (slash-separated, "." for root) that
// contain a tracked go.mod file.
func discoverGoModules(root string) ([]string, error) {
	files, err := gitTrackedFiles(root)
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	var dirs []string
	seen := map[string]bool{}
	for _, f := range files {
		if filepath.Base(f) != "go.mod" {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(f))
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		if dirs[i] == "." {
			return true
		}
		if dirs[j] == "." {
			return false
		}
		return dirs[i] < dirs[j]
	})
	return dirs, nil
}

// knownGOOS lists the GOOS tags we recognize from //go:build expressions.
var knownGOOS = map[string]bool{
	"linux": true, "darwin": true, "windows": true,
	"freebsd": true, "openbsd": true, "netbsd": true,
	"dragonfly": true, "solaris": true, "illumos": true,
	"aix": true, "plan9": true, "js": true, "wasip1": true,
}

var knownGOARCH = map[string]bool{
	"amd64": true, "arm64": true, "386": true, "arm": true,
	"ppc64": true, "ppc64le": true, "mips": true, "mipsle": true,
	"mips64": true, "mips64le": true, "riscv64": true, "s390x": true,
	"loong64": true, "wasm": true,
}

var goReleaseTagRe = regexp.MustCompile(`^go1(\.\d+)?$`)

type moduleTags struct {
	osTags         []string
	customTags     []string
	experimentTags []string // without "goexperiment." prefix
	osTaggedFiles  map[string][]string
}

// discoverModuleBuildTags scans tracked .go files belonging to modDir (and not
// any nested module) for //go:build directives.
func discoverModuleBuildTags(root, modDir string, allModules []string) (moduleTags, error) {
	files, err := gitTrackedFiles(root, "--", "*.go")
	if err != nil {
		return moduleTags{}, err
	}
	osSet := map[string]bool{}
	customSet := map[string]bool{}
	expSet := map[string]bool{}
	osFiles := map[string][]string{}

	for _, f := range files {
		if !belongsToModule(f, modDir, allModules) {
			continue
		}
		tags, err := extractFileBuildTags(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, tag := range tags {
			switch {
			// race, msan and asan are set by the toolchain flag of the same
			// name (`go test -asan`), never by -tags: `go vet -tags asan`
			// builds the runtime's asan files without the sanitizer, which
			// does not type-check on darwin and checks a build nobody makes.
			case tag == "ignore" || tag == "cgo" || tag == "unix" || tag == "race" || tag == "msan" || tag == "asan":
				continue
			case goReleaseTagRe.MatchString(tag) || knownGOARCH[tag]:
				continue
			case strings.HasPrefix(tag, "goexperiment."):
				exp := strings.TrimPrefix(tag, "goexperiment.")
				if exp != "" {
					expSet[exp] = true
				}
			case knownGOOS[tag]:
				osSet[tag] = true
				osFiles[tag] = append(osFiles[tag], f)
			default:
				customSet[tag] = true
			}
		}
	}

	return moduleTags{
		osTags:         sortedKeys(osSet),
		customTags:     sortedKeys(customSet),
		experimentTags: sortedKeys(expSet),
		osTaggedFiles:  osFiles,
	}, nil
}

func belongsToModule(relFile, modDir string, allModules []string) bool {
	if modDir != "." {
		if !strings.HasPrefix(relFile, modDir+"/") {
			return false
		}
	}
	// Exclude files that belong to a deeper nested module.
	for _, other := range allModules {
		if other == "." || other == modDir {
			continue
		}
		if modDir != "." && !strings.HasPrefix(other, modDir+"/") {
			continue
		}
		if strings.HasPrefix(relFile, other+"/") {
			return false
		}
	}
	return true
}

func extractFileBuildTags(absPath string) ([]string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var tags []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				continue
			}
			collectConstraintTags(expr, &tags)
		}
	}
	return tags, sc.Err()
}

func collectConstraintTags(expr constraint.Expr, out *[]string) {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		*out = append(*out, e.Tag)
	case *constraint.NotExpr:
		collectConstraintTags(e.X, out)
	case *constraint.AndExpr:
		collectConstraintTags(e.X, out)
		collectConstraintTags(e.Y, out)
	case *constraint.OrExpr:
		collectConstraintTags(e.X, out)
		collectConstraintTags(e.Y, out)
	}
}

// discoverStandaloneCargoManifests walks tracked Cargo.toml files and returns
// standalone workspace/package manifests (excluding members of another
// workspace).
func discoverStandaloneCargoManifests(root string) ([]string, error) {
	files, err := gitTrackedFiles(root)
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	var all []string
	for _, f := range files {
		if filepath.Base(f) == "Cargo.toml" {
			all = append(all, f)
		}
	}
	sort.Strings(all)

	memberSet := map[string]bool{}
	for _, manifest := range all {
		members, err := parseCargoWorkspaceMembers(filepath.Join(root, filepath.FromSlash(manifest)))
		if err != nil {
			continue
		}
		baseDir := filepath.Dir(manifest)
		for _, m := range members {
			if m == "." {
				continue
			}
			var joined string
			if baseDir == "." {
				joined = filepath.ToSlash(filepath.Clean(m))
			} else {
				joined = filepath.ToSlash(filepath.Clean(filepath.Join(baseDir, m)))
			}
			memberManifest := joined + "/Cargo.toml"
			memberSet[memberManifest] = true
		}
	}

	var standalone []string
	for _, m := range all {
		if !memberSet[m] {
			standalone = append(standalone, m)
		}
	}
	sort.Slice(standalone, func(i, j int) bool {
		if standalone[i] == "Cargo.toml" {
			return true
		}
		if standalone[j] == "Cargo.toml" {
			return false
		}
		return standalone[i] < standalone[j]
	})
	return standalone, nil
}

// parseCargoWorkspaceMembers extracts string entries from [workspace] members = [...].
func parseCargoWorkspaceMembers(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	inWorkspace := false
	inMembers := false
	var members []string
	strRe := regexp.MustCompile(`"([^"]+)"`)

	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && !inMembers {
			inWorkspace = line == "[workspace]"
			continue
		}
		if !inWorkspace {
			continue
		}
		if !inMembers {
			if strings.HasPrefix(line, "members") {
				if _, rhs, ok := strings.Cut(line, "="); ok {
					rhs = strings.TrimSpace(rhs)
					if strings.HasPrefix(rhs, "[") {
						inMembers = true
						line = rhs
					}
				}
			}
		}
		if inMembers {
			for _, m := range strRe.FindAllStringSubmatch(line, -1) {
				members = append(members, m[1])
			}
			if strings.Contains(line, "]") {
				inMembers = false
			}
		}
	}
	return members, sc.Err()
}

// --- Lint step implementations ---

func (c *lintConfig) stepGofmt() error {
	files, err := gitTrackedFiles(c.root, "--cached", "--others", "--exclude-standard", "--", "*.go")
	if err != nil {
		fmt.Fprintf(c.stderr, "git ls-files failed; gofmt did not run: %v\n", err)
		return err
	}
	var needsFmt []string
	for _, f := range files {
		if strings.HasPrefix(f, "bench/seed/") {
			continue
		}
		cmd := exec.Command("gofmt", "-l", "--", f)
		cmd.Dir = c.root
		cmd.Env = c.env
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err != nil || errBuf.Len() > 0 {
			needsFmt = append(needsFmt, fmt.Sprintf("gofmt: %s\n%s", f, strings.TrimSpace(errBuf.String())))
			continue
		}
		if strings.TrimSpace(outBuf.String()) != "" {
			needsFmt = append(needsFmt, f)
		}
	}
	if len(needsFmt) > 0 {
		fmt.Fprintln(c.stdout, "gofmt needed for:")
		for _, line := range needsFmt {
			fmt.Fprintln(c.stdout, line)
		}
		return errors.New("gofmt failed")
	}
	return nil
}

// modernizeAnalyzers are the go fix analyzers the tree is held to. To repair a
// finding, run go fix with the same flags; cgo files need the edit by hand.
var modernizeAnalyzers = []string{
	"-rangeint", "-minmax", "-testingcontext", "-stringscut", "-errorsastype",
	"-forvar", "-slicesbackward", "-stringscutprefix", "-slicescontains", "-mapsloop",
}

func (c *lintConfig) stepGoVet() error {
	mods, err := discoverGoModules(c.root)
	if err != nil {
		return err
	}
	if len(mods) == 0 {
		mods = []string{"."}
	}
	failed := false
	fixTool := strings.TrimSpace(runCapture(c.root, c.env, "go", "tool", "-n", "fix"))
	if fixTool == "" {
		fmt.Fprintln(c.stderr, "go tool -n fix failed; the modernize analyzers did not run")
		failed = true
	}
	for _, mod := range mods {
		modAbs := filepath.Join(c.root, filepath.FromSlash(mod))
		fmt.Fprintf(c.stdout, "  go vet [%s] (default)\n", mod)
		if err := c.runCmd(modAbs, c.env, "go", "vet", "./..."); err != nil {
			failed = true
		}
		if fixTool != "" {
			fmt.Fprintf(c.stdout, "  go vet [%s] (modernize analyzers)\n", mod)
			args := append([]string{"vet", "-vettool=" + fixTool}, modernizeAnalyzers...)
			if err := c.runCmd(modAbs, c.env, "go", append(args, "./...")...); err != nil {
				failed = true
			}
		}
		tags, err := discoverModuleBuildTags(c.root, mod, mods)
		if err != nil {
			failed = true
			continue
		}
		for _, tag := range tags.customTags {
			fmt.Fprintf(c.stdout, "  go vet [%s] (-tags %s)\n", mod, tag)
			if err := c.runCmd(modAbs, c.env, "go", "vet", "-tags", tag, "./..."); err != nil {
				failed = true
			}
		}
		for _, exp := range tags.experimentTags {
			fmt.Fprintf(c.stdout, "  go vet [%s] (GOEXPERIMENT=%s)\n", mod, exp)
			expEnv := setEnv(c.env, "GOEXPERIMENT", exp)
			if err := c.runCmd(modAbs, expEnv, "go", "vet", "./..."); err != nil {
				failed = true
			}
		}
		for _, osTag := range tags.osTags {
			if osTag == runtime.GOOS {
				fmt.Fprintf(c.stdout, "  go vet [%s] (GOOS=%s, covered by host default)\n", mod, osTag)
				continue
			}
			// Cross-OS: vet all pure-Go packages that build cleanly under
			// GOOS=<osTag> CGO_ENABLED=0, and syntax-check any OS-tagged files
			// whose package requires cgo (e.g. darwin cgo tests on Linux).
			osEnv := setEnv(setEnv(c.env, "GOOS", osTag), "CGO_ENABLED", "0")
			pkgs := listPureGoPackages(modAbs, c.env, osEnv)
			if len(pkgs) > 0 {
				fmt.Fprintf(c.stdout, "  go vet [%s] (GOOS=%s CGO_ENABLED=0, %d pure-Go pkg(s))\n", mod, osTag, len(pkgs))
				args := append([]string{"vet"}, pkgs...)
				if err := c.runCmd(modAbs, osEnv, "go", args...); err != nil {
					failed = true
				}
			}
			for _, f := range tags.osTaggedFiles[osTag] {
				if err := checkGoSyntax(filepath.Join(c.root, filepath.FromSlash(f))); err != nil {
					fmt.Fprintf(c.stderr, "  syntax error in %s (GOOS=%s): %v\n", f, osTag, err)
					failed = true
				}
			}
		}
	}
	if failed {
		return errors.New("go vet failed")
	}
	return nil
}

func checkGoSyntax(absPath string) error {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, absPath, nil, parser.ParseComments)
	return err
}

type goListPkg struct {
	ImportPath   string
	CgoFiles     []string
	Imports      []string
	Deps         []string
	TestImports  []string
	XTestImports []string
	Error        *struct{ Err string }
	DepsErrors   []struct{ Err string }
}

func listPureGoPackages(modDir string, hostEnv, targetEnv []string) []string {
	cgoPkgs := map[string]bool{"C": true}
	for _, p := range runGoList(modDir, hostEnv) {
		if len(p.CgoFiles) > 0 {
			cgoPkgs[p.ImportPath] = true
		}
	}
	targetPkgs := runGoList(modDir, targetEnv)
	bad := map[string]bool{}
	for k := range cgoPkgs {
		bad[k] = true
	}
	for _, p := range targetPkgs {
		if p.Error != nil || len(p.DepsErrors) > 0 || len(p.CgoFiles) > 0 {
			bad[p.ImportPath] = true
		}
		for _, dep := range p.Deps {
			if cgoPkgs[dep] {
				bad[p.ImportPath] = true
				break
			}
		}
	}
	var pkgs []string
	for _, p := range targetPkgs {
		if p.ImportPath == "" || bad[p.ImportPath] {
			continue
		}
		dependsOnBad := false
		for _, list := range [][]string{p.Deps, p.Imports, p.TestImports, p.XTestImports} {
			for _, dep := range list {
				if bad[dep] {
					dependsOnBad = true
					break
				}
			}
			if dependsOnBad {
				break
			}
		}
		if !dependsOnBad {
			pkgs = append(pkgs, p.ImportPath)
		}
	}
	return pkgs
}

func runGoList(modDir string, env []string) []goListPkg {
	cmd := exec.Command("go", "list", "-e", "-json", "./...")
	cmd.Dir = modDir
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var pkgs []goListPkg
	for {
		var p goListPkg
		if err := dec.Decode(&p); err != nil {
			break
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func isTestdataPath(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "testdata")
}

func (c *lintConfig) stepGussetvet() error {
	files, err := gitTrackedFiles(c.root)
	if err != nil {
		return err
	}
	var exportDirs []string
	for _, f := range files {
		if filepath.Base(f) == "exports.txt" && !isTestdataPath(f) {
			exportDirs = append(exportDirs, filepath.ToSlash(filepath.Dir(f)))
		}
	}
	sort.Strings(exportDirs)

	gussetvetPkg := filepath.Join(c.toolRoot, "tools", "gussetvet")
	runGussetvet := func(args ...string) error {
		cmdArgs := append([]string{"-C", gussetvetPkg, "run", "."}, args...)
		return c.runCmd(c.root, c.env, "go", cmdArgs...)
	}
	if len(exportDirs) == 0 {
		return runGussetvet(filepath.Join(c.root, "internal", "ffi"))
	}

	failed := false
	for _, dir := range exportDirs {
		absDir := filepath.Join(c.root, filepath.FromSlash(dir))
		defaultCgo, taggedCgo := discoverCgoShimTags(absDir)
		if defaultCgo || len(taggedCgo) == 0 {
			fmt.Fprintf(c.stdout, "  gussetvet [%s] (default)\n", dir)
			if err := runGussetvet(absDir); err != nil {
				failed = true
			}
		}
		for _, tag := range taggedCgo {
			fmt.Fprintf(c.stdout, "  gussetvet [%s] (-tags %s)\n", dir, tag)
			if err := runGussetvet("-tags", tag, absDir); err != nil {
				failed = true
			}
		}
	}
	// Every other tracked Go module has no cgo shim of its own, but R4 (no
	// C.free on Rust memory) and R5 (no //export callback) still hold there.
	// Ported from #239: gussetvet -scan-module checks just those two rules.
	mods, err := discoverGoModules(c.root)
	if err != nil {
		return err
	}
	for _, mod := range nestedModulesWithoutShim(mods, exportDirs) {
		fmt.Fprintf(c.stdout, "  gussetvet [%s] (-scan-module)\n", mod)
		absMod := filepath.Join(c.root, filepath.FromSlash(mod))
		if err := runGussetvet("-scan-module", absMod); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("gussetvet failed")
	}
	return nil
}

// nestedModulesWithoutShim returns the modules other than the root that hold
// no exports.txt shim directory. The root module is covered by the shim run.
func nestedModulesWithoutShim(mods, exportDirs []string) []string {
	var out []string
	for _, mod := range mods {
		if mod == "." {
			continue
		}
		hasShim := false
		for _, dir := range exportDirs {
			if dir == mod || strings.HasPrefix(dir, mod+"/") {
				hasShim = true
				break
			}
		}
		if !hasShim {
			out = append(out, mod)
		}
	}
	return out
}

// discoverCgoShimTags inspects non-test .go files in dir that import "C" and
// reports whether any are compiled with default tags plus any custom build tags
// gating cgo files or #cgo directives in dir.
func discoverCgoShimTags(dir string) (hasDefault bool, customTags []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true, nil
	}
	tagSet := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(data, []byte(`import "C"`)) {
			continue
		}
		tags, _ := extractFileBuildTags(p)
		var fileCustom []string
		ignored := false
		for _, t := range tags {
			if t == "ignore" {
				ignored = true
				break
			}
			if t == "cgo" || t == "unix" || knownGOOS[t] || knownGOARCH[t] || goReleaseTagRe.MatchString(t) {
				continue
			}
			fileCustom = append(fileCustom, t)
		}
		if ignored {
			continue
		}
		if len(fileCustom) == 0 {
			hasDefault = true
		} else {
			for _, t := range fileCustom {
				tagSet[t] = true
			}
		}
		for _, t := range extractCgoDirectiveTags(data) {
			if t == "ignore" || t == "cgo" || t == "unix" || knownGOOS[t] || knownGOARCH[t] || goReleaseTagRe.MatchString(t) {
				continue
			}
			tagSet[t] = true
		}
	}
	return hasDefault, sortedKeys(tagSet)
}

// extractCgoDirectiveTags extracts build tags referenced in `#cgo <constraint> <key>:`
// directive lines (for example `#cgo gusset_pkgconfig pkg-config: gusset`).
func extractCgoDirectiveTags(data []byte) []string {
	var tags []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "#cgo") {
			continue
		}
		rest := line[len("#cgo"):]
		if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		fields := strings.Fields(rest)
		colonIdx := -1
		for i, f := range fields {
			if strings.HasSuffix(f, ":") {
				colonIdx = i
				break
			}
		}
		if colonIdx <= 0 {
			continue
		}
		for _, expr := range fields[:colonIdx] {
			for _, part := range strings.Split(expr, ",") {
				tag := strings.TrimPrefix(strings.TrimSpace(part), "!")
				if tag != "" {
					tags = append(tags, tag)
				}
			}
		}
	}
	return tags
}

func (c *lintConfig) stepStaticcheck() error {
	ver, err := c.pinned("STATICCHECK_VERSION")
	if err != nil {
		return err
	}
	want := "(" + strings.TrimPrefix(ver, "v") + ")"
	if err := c.needTool("staticcheck", want, "go install honnef.co/go/tools/cmd/staticcheck@"+ver, "-version"); err != nil {
		return err
	}
	_ = c.runCmd(c.root, c.env, "staticcheck", "-version")

	mods, err := discoverGoModules(c.root)
	if err != nil {
		return err
	}
	if len(mods) == 0 {
		mods = []string{"."}
	}
	failed := false
	for _, mod := range mods {
		modAbs := filepath.Join(c.root, filepath.FromSlash(mod))
		fmt.Fprintf(c.stdout, "  staticcheck [%s] (default)\n", mod)
		if err := c.runCmd(modAbs, c.env, "staticcheck", "./..."); err != nil {
			failed = true
		}
		tags, err := discoverModuleBuildTags(c.root, mod, mods)
		if err != nil {
			failed = true
			continue
		}
		for _, tag := range tags.customTags {
			fmt.Fprintf(c.stdout, "  staticcheck [%s] (-tags %s)\n", mod, tag)
			if err := c.runCmd(modAbs, c.env, "staticcheck", "-tags", tag, "./..."); err != nil {
				failed = true
			}
		}
		for _, exp := range tags.experimentTags {
			fmt.Fprintf(c.stdout, "  staticcheck [%s] (GOEXPERIMENT=%s)\n", mod, exp)
			expEnv := setEnv(c.env, "GOEXPERIMENT", exp)
			if err := c.runCmd(modAbs, expEnv, "staticcheck", "./..."); err != nil {
				failed = true
			}
		}
		for _, osTag := range tags.osTags {
			if osTag == runtime.GOOS {
				continue
			}
			osEnv := setEnv(setEnv(c.env, "GOOS", osTag), "CGO_ENABLED", "0")
			pkgs := listPureGoPackages(modAbs, c.env, osEnv)
			if len(pkgs) > 0 {
				fmt.Fprintf(c.stdout, "  staticcheck [%s] (GOOS=%s CGO_ENABLED=0, %d pure-Go pkg(s))\n", mod, osTag, len(pkgs))
				if err := c.runCmd(modAbs, osEnv, "staticcheck", pkgs...); err != nil {
					failed = true
				}
			}
		}
	}
	if failed {
		return errors.New("staticcheck failed")
	}
	return nil
}

func (c *lintConfig) stepGovulncheck() error {
	ver, err := c.pinned("GOVULNCHECK_VERSION")
	if err != nil {
		return err
	}
	want := "govulncheck@" + ver
	if err := c.needTool("govulncheck", want, "go install golang.org/x/vuln/cmd/govulncheck@"+ver, "-version"); err != nil {
		return err
	}
	mods, err := discoverGoModules(c.root)
	if err != nil {
		return err
	}
	if len(mods) == 0 {
		mods = []string{"."}
	}
	failed := false
	for _, mod := range mods {
		modAbs := filepath.Join(c.root, filepath.FromSlash(mod))
		fmt.Fprintf(c.stdout, "  govulncheck [%s]\n", mod)
		if err := c.runCmd(modAbs, c.env, "govulncheck", "./..."); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("govulncheck failed")
	}
	return nil
}

var commentLineRe = regexp.MustCompile(`^[^:]+:\d+:\s*//`)

func (c *lintConfig) stepForbiddenPatterns() error {
	failed := false
	for _, p := range forbiddenPatterns {
		cmd := exec.Command("git", "grep", "-nF", "-e", p.pattern, "--", "*.go", "*.rs", ":(glob)**/go.mod")
		cmd.Dir = c.root
		cmd.Env = c.env
		out, err := cmd.Output()
		if err != nil {
			rc := exitCodeOf(err)
			if rc > 1 {
				fmt.Fprintf(c.stdout, "::error::the forbidden-pattern audit could not search for '%s' (git grep exit %d); it did not run\n", p.pattern, rc)
				failed = true
			}
			continue
		}
		var hits []string
		for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			if line == "" {
				continue
			}
			if p.codeOnly && commentLineRe.MatchString(line) {
				continue
			}
			hits = append(hits, line)
		}
		if len(hits) > 0 {
			fmt.Fprintf(c.stdout, "::error::%s\n%s\n", p.message, strings.Join(hits, "\n"))
			failed = true
		}
	}
	if failed {
		return errors.New("forbidden patterns found")
	}
	return nil
}

func (c *lintConfig) stepVersionParity() (stepOutcome, error) {
	required := []string{"Cargo.toml", "CHANGELOG.md", "SECURITY.md", "install.sh", "docs/adoption.md"}
	for _, f := range required {
		if _, err := os.Stat(filepath.Join(c.root, filepath.FromSlash(f))); err != nil {
			fmt.Fprintf(c.stdout, "::error::version-parity: %s is missing; the check did not run\n", f)
			return stepPass, err
		}
	}
	cargoText, _ := os.ReadFile(filepath.Join(c.root, "Cargo.toml"))
	changelogText, _ := os.ReadFile(filepath.Join(c.root, "CHANGELOG.md"))
	securityText, _ := os.ReadFile(filepath.Join(c.root, "SECURITY.md"))
	installText, _ := os.ReadFile(filepath.Join(c.root, "install.sh"))
	adoptionText, _ := os.ReadFile(filepath.Join(c.root, "docs", "adoption.md"))

	vpWant := ""
	checkVal := func(what string, vals []string) bool {
		if len(vals) != 1 {
			fmt.Fprintf(c.stdout, "::error::version-parity: %s: found %d values, want exactly one: %s\n", what, len(vals), strings.Join(vals, " "))
			return false
		}
		if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(vals[0]) {
			fmt.Fprintf(c.stdout, "::error::version-parity: %s: '%s' is not x.y.z\n", what, vals[0])
			return false
		}
		if vpWant != "" && vals[0] != vpWant {
			fmt.Fprintf(c.stdout, "::error::version-parity: %s says %s, Cargo.toml says %s\n", what, vals[0], vpWant)
			return false
		}
		fmt.Fprintf(c.stdout, "  %s: %s\n", what, vals[0])
		return true
	}

	cargoVers := extractWorkspaceVersion(string(cargoText))
	if !checkVal("Cargo.toml [workspace.package] version", cargoVers) {
		return stepPass, errors.New("version parity failed")
	}
	vpWant = cargoVers[0]

	failed := false
	if !checkVal("CHANGELOG.md newest release heading", extractFirstMatch(string(changelogText), `(?m)^## \[([0-9][^\]]*)\]`)) {
		failed = true
	}
	if !checkVal("SECURITY.md supported row", extractAllMatches(string(securityText), `(?m)^\| *`+"`"+`v([^`+"`"+`]*)`+"`"+` *\| *:white_check_mark: *\|`)) {
		failed = true
	}
	if !checkVal("SECURITY.md unsupported row", extractAllMatches(string(securityText), `(?m)^\| *`+"`"+`< *v([^`+"`"+`]*)`+"`"+` *\| *:x: *\|`)) {
		failed = true
	}
	if !checkVal("install.sh GUSSET_DEFAULT_REF", extractAllMatches(string(installText), `(?m)^GUSSET_DEFAULT_REF="v([^"]*)"$`)) {
		failed = true
	}
	adoptionVals := append(
		extractAllMatches(string(adoptionText), `(?m)^gusset_core = \{.* version = "([^"]*)"`),
		extractAllMatches(string(adoptionText), `(?m)^gusset_core = \{.* git = .*tag = "v([^"]*)"`)...,
	)
	if !checkVal("docs/adoption.md gusset_core version/tag", adoptionVals) {
		failed = true
	}

	releaseWindow, ok := c.checkBakedCommit(string(installText))
	if !ok {
		failed = true
	}
	if failed {
		return stepPass, errors.New("version parity failed")
	}
	if releaseWindow {
		return stepNotVerified, nil
	}
	return stepPass, nil
}

func extractWorkspaceVersion(cargoToml string) []string {
	inSection := false
	var out []string
	re := regexp.MustCompile(`^version = "([^"]*)"$`)
	for _, line := range strings.Split(cargoToml, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			inSection = t == "[workspace.package]"
			continue
		}
		if inSection {
			if m := re.FindStringSubmatch(t); m != nil {
				out = append(out, m[1])
			}
		}
	}
	return out
}

func extractFirstMatch(text, pattern string) []string {
	m := regexp.MustCompile(pattern).FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	return []string{m[1]}
}

func extractAllMatches(text, pattern string) []string {
	ms := regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1)
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m[1])
	}
	return out
}

func (c *lintConfig) checkBakedCommit(installText string) (releaseWindow bool, ok bool) {
	refs := extractAllMatches(installText, `(?m)^GUSSET_DEFAULT_REF="([^"]*)"$`)
	shas := extractAllMatches(installText, `(?m)^GUSSET_DEFAULT_COMMIT="([^"]*)"$`)
	if len(shas) != 1 || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(shas[0]) {
		fmt.Fprintf(c.stdout, "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT: '%s' is not exactly one 40-hex commit\n", strings.Join(shas, " "))
		return false, false
	}
	vpRef := ""
	if len(refs) == 1 {
		vpRef = refs[0]
	}
	vpSha := shas[0]
	vpWhere := "this checkout"
	vpTagged := strings.TrimSpace(runCapture(c.root, c.env, "git", "rev-parse", "-q", "--verify", "refs/tags/"+vpRef+"^{commit}"))
	if vpTagged == "" {
		vpWhere = "origin"
		cmd := exec.Command("git", "ls-remote", "--tags", "origin", "refs/tags/"+vpRef, "refs/tags/"+vpRef+"^{}")
		cmd.Dir = c.root
		cmd.Env = setEnv(c.env, "GIT_TERMINAL_PROMPT", "0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Fprintf(c.stdout, "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT %s was not verified: tag %s is not in this checkout and origin could not be asked: %s\n", vpSha, vpRef, strings.TrimSpace(string(out)))
			return false, false
		}
		var peeled, direct string
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if fields[1] == "refs/tags/"+vpRef+"^{}" {
				peeled = fields[0]
			} else if fields[1] == "refs/tags/"+vpRef {
				direct = fields[0]
			}
		}
		if peeled != "" {
			vpTagged = peeled
		} else {
			vpTagged = direct
		}
		if vpTagged == "" {
			fmt.Fprintf(c.stdout, "::warning::version-parity: install.sh GUSSET_DEFAULT_COMMIT %s NOT VERIFIED: tag %s exists neither here nor on origin (the release window; bake the tag's commit after tagging)\n", vpSha, vpRef)
			fmt.Fprintf(c.stdout, "  install.sh GUSSET_DEFAULT_COMMIT: %s (NOT VERIFIED: no tag %s yet)\n", vpSha, vpRef)
			return true, true
		}
	}
	if vpTagged != vpSha {
		fmt.Fprintf(c.stdout, "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT %s, but tag %s is %s (%s)\n", vpSha, vpRef, vpTagged, vpWhere)
		return false, false
	}
	fmt.Fprintf(c.stdout, "  install.sh GUSSET_DEFAULT_COMMIT: %s (= %s, from %s)\n", vpSha, vpRef, vpWhere)
	return false, true
}

func (c *lintConfig) stepCargoClippy() error {
	manifests, err := discoverStandaloneCargoManifests(c.root)
	if err != nil {
		return err
	}
	if len(manifests) == 0 {
		manifests = []string{"Cargo.toml"}
	}
	failed := false
	for _, m := range manifests {
		fmt.Fprintf(c.stdout, "  cargo clippy [%s]\n", m)
		var args []string
		if m == "Cargo.toml" {
			args = []string{"clippy", "--locked", "--workspace", "--all-targets", "--", "-D", "warnings"}
		} else {
			args = []string{"clippy", "--locked", "--manifest-path", m, "--all-targets", "--", "-D", "warnings"}
		}
		if err := c.runCmd(c.root, c.env, "cargo", args...); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("cargo clippy failed")
	}
	return nil
}

func (c *lintConfig) stepCargoFmt() error {
	manifests, err := discoverStandaloneCargoManifests(c.root)
	if err != nil {
		return err
	}
	if len(manifests) == 0 {
		manifests = []string{"Cargo.toml"}
	}
	failed := false
	for _, m := range manifests {
		fmt.Fprintf(c.stdout, "  cargo fmt [%s]\n", m)
		var args []string
		if m == "Cargo.toml" {
			args = []string{"fmt", "--all", "--", "--check"}
		} else {
			args = []string{"fmt", "--manifest-path", m, "--all", "--", "--check"}
		}
		if err := c.runCmd(c.root, c.env, "cargo", args...); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("cargo fmt failed")
	}
	return nil
}

func (c *lintConfig) stepCargoDeny() error {
	ver, err := c.pinned("CARGO_DENY_VERSION")
	if err != nil {
		return err
	}
	want := "cargo-deny " + ver
	if err := c.needTool("cargo-deny", want, "cargo install cargo-deny --locked --version "+ver, "--version"); err != nil {
		return err
	}
	manifests, err := discoverStandaloneCargoManifests(c.root)
	if err != nil {
		return err
	}
	if len(manifests) == 0 {
		manifests = []string{"Cargo.toml", "fuzz/Cargo.toml"}
	}
	hasDenyConfig := false
	if _, err := os.Stat(filepath.Join(c.root, "deny.toml")); err == nil {
		hasDenyConfig = true
	}
	failed := false
	for _, m := range manifests {
		fmt.Fprintf(c.stdout, "  cargo deny [%s]\n", m)
		args := []string{"deny"}
		if m != "Cargo.toml" {
			args = append(args, "--manifest-path", m)
		}
		if hasDenyConfig {
			args = append(args, "--config", "deny.toml")
		}
		args = append(args, "check")
		if err := c.runCmd(c.root, c.env, "cargo", args...); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("cargo deny failed")
	}
	return nil
}

func (c *lintConfig) runCmd(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	return cmd.Run()
}

func runCapture(dir string, env []string, name string, args ...string) string {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func parseWordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
