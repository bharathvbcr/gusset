// Package ci holds the tests for the shell pipeline CI and `make lint` share.
package ci

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The forbidden patterns, split so this file does not spell them: the audit greps
// every tracked Go source, this one included, and would fail on its own fixtures.
const (
	linkname      = "//go:" + "link" + "name"
	asmTrampoline = "asmcgo" + "call"
	cgocheck      = "cgocheck" + "=0"
	invalidptr    = "invalidptr" + "=0"
	nolint        = "//" + "nolint"
)

// lint runs tools/ci/lint.sh against a throwaway repository holding files, so
// the steps that read tracked sources are exercised on known inputs.
func lint(t *testing.T, files map[string]string, env []string, steps ...string) (string, error) {
	t.Helper()
	return lintWith(t, files, env, nil, steps...)
}

// lintWith is lint plus a hook that runs in the repository after `git add`, for
// the steps that read commits or tags.
func lintWith(t *testing.T, files map[string]string, env []string, setup func(root string), steps ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs("lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	return lintScriptWith(t, script, files, env, setup, steps...)
}

// lintScriptWith runs the named copy of lint.sh against a fresh repository.
func lintScriptWith(t *testing.T, script string, files map[string]string, env []string, setup func(root string), steps ...string) (string, error) {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// An empty bare origin: version-parity asks origin for a tag the checkout
	// lacks, and an origin that answers with nothing is the release window.
	origin := t.TempDir()
	for _, c := range [][]string{{"-C", origin, "init", "-q", "--bare"}, {"-C", root, "remote", "add", "origin", origin}} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", c, err, out)
		}
	}
	if setup != nil {
		setup(root)
	}
	cmd := exec.Command("sh", append([]string{script}, steps...)...)
	cmd.Env = append(os.Environ(), append([]string{"LINT_ROOT=" + root}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gusset.go's package doc says what Gusset is not and names asmcgocall. The
// audit grepped it as a use, so it failed on every run that got far enough to
// reach it -- which was none, because staticcheck broke first and skipped it.
func TestForbiddenAuditIgnoresProseAboutTheRule(t *testing.T) {
	out, err := lint(t, map[string]string{
		"a.go": "package a\n\n// Not a cgo-free trampoline (like purego or\n// " + asmTrampoline + "), and not an IPC bus.\nfunc F() {}\n",
		"b.rs": "// " + asmTrampoline + " is refused\nfn main() {}\n",
	}, nil, "forbidden-patterns")
	if err != nil {
		t.Fatalf("a comment naming the rule failed the audit: %v\n%s", err, out)
	}
	if !strings.Contains(out, "forbidden-patterns PASS") {
		t.Errorf("no PASS line in:\n%s", out)
	}
}

func TestForbiddenAuditCatchesRealUses(t *testing.T) {
	for name, src := range map[string]string{
		"trampoline call": "package a\nfunc F() { " + asmTrampoline + "(nil, nil) }\n",
		"trailing":        "package a\nvar x = 1 // " + asmTrampoline + "\nfunc G() { " + asmTrampoline + "() }\n",
		"linkname":        "package a\n" + linkname + " f runtime.f\nfunc f()\n",
		"cgocheck":        "package a\nconst e = \"GODEBUG=" + cgocheck + "\"\n",
		"invalidptr":      "package a\nconst e = \"" + invalidptr + "\"\n",
		"nolint":          "package a\nfunc F() {} " + nolint + ":all\n",
	} {
		out, err := lint(t, map[string]string{"a.go": src}, nil, "forbidden-patterns")
		if err == nil {
			t.Errorf("%s: the audit passed:\n%s", name, out)
		}
		if !strings.Contains(out, "forbidden-patterns FAIL") {
			t.Errorf("%s: no FAIL line in:\n%s", name, out)
		}
	}
}

// A step that cannot run must not look like a step that passed.
func TestSkippedAndUnknownStepsAreNeverClean(t *testing.T) {
	out, err := lint(t, map[string]string{"a.go": "package a\n"}, []string{"LINT_SKIP=forbidden-patterns"}, "forbidden-patterns")
	if err == nil || !strings.Contains(out, "SKIPPED (explicit)") {
		t.Errorf("an explicitly skipped step exited clean: %v\n%s", err, out)
	}
	out, err = lint(t, map[string]string{"a.go": "package a\n"}, nil, "no-such-step")
	if err == nil || !strings.Contains(out, "unknown step") {
		t.Errorf("an unknown step passed: %v\n%s", err, out)
	}
}

func TestMissingToolFailsLoudly(t *testing.T) {
	// An empty PATH with only /usr/bin and /bin: no staticcheck, no cargo-deny.
	out, err := lint(t, map[string]string{"a.go": "package a\n"}, []string{"PATH=/usr/bin:/bin"}, "cargo-deny")
	if err == nil || !strings.Contains(out, "is not installed") || !strings.Contains(out, "cargo-deny FAIL") {
		t.Errorf("a missing tool did not fail loudly: %v\n%s", err, out)
	}
}

// One broken tool must not skip the others: every requested step reports.
func TestEveryStepReportsEvenAfterAFailure(t *testing.T) {
	out, err := lint(t, map[string]string{"a.go": "package a\n" + linkname + " f runtime.f\nfunc f()\n"}, []string{"PATH=/usr/bin:/bin"},
		"cargo-deny", "forbidden-patterns", "cargo-deny")
	if err == nil {
		t.Fatalf("expected failure:\n%s", out)
	}
	for _, want := range []string{"cargo-deny FAIL", "forbidden-patterns FAIL"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
}

// A parse error is gofmt writing to stderr and an empty stdout. The old
// pipeline's status was grep's, so that exited 0.
func TestGofmtParseErrorFailsTheStep(t *testing.T) {
	out, err := lint(t, map[string]string{
		"bad.go": "package p\nfunc (\n",
	}, nil, "gofmt")
	if err == nil || !strings.Contains(out, "gofmt FAIL") || !strings.Contains(out, "bad.go") {
		t.Fatalf("a parse error passed: %v\n%s", err, out)
	}
}

// The path stays one argv. If the NUL split were lost, gofmt would be asked
// for the two halves and this formatted file would fail.
func TestGofmtKeepsANewlineInTheFilenameWhole(t *testing.T) {
	const name = "dir/has\nnewline.go"
	out, err := lint(t, map[string]string{
		name: "package dir\n\nfunc F() {}\n",
	}, nil, "gofmt")
	if err != nil {
		t.Fatalf("a formatted file whose name contains a newline failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "no such file") || strings.Contains(out, "gofmt FAIL") {
		t.Fatalf("the newline was treated as a separator:\n%s", out)
	}

	out, err = lint(t, map[string]string{
		name: "package dir\nfunc bad( ) {}\n",
	}, nil, "gofmt")
	if err == nil || !strings.Contains(out, "gofmt FAIL") || !strings.Contains(out, "dir/has\nnewline.go") {
		t.Fatalf("unformatted newline path was split or passed: %v\n%s", err, out)
	}
	if strings.Contains(out, "no such file") {
		t.Fatalf("gofmt was handed a fragment of the path:\n%s", out)
	}

	// A newline in a directory name is the same constraint: one argv, not two.
	const dirName = "dir\nname/file.go"
	out, err = lint(t, map[string]string{
		dirName: "package p\n\nfunc F() {}\n",
	}, nil, "gofmt")
	if err != nil || strings.Contains(out, "no such file") || strings.Contains(out, "gofmt FAIL") {
		t.Fatalf("a formatted file under a directory whose name contains a newline failed: %v\n%s", err, out)
	}
}

// gofmt's flag parser takes a leading dash as an option. A clean -ok.go must
// pass; an unformatted one must fail naming that path, not "no such file".
func TestGofmtPathThatLooksLikeAFlag(t *testing.T) {
	out, err := lint(t, map[string]string{
		"-ok.go": "package ok\n\nfunc F() {}\n",
	}, nil, "gofmt")
	if err != nil || strings.Contains(out, "flag provided but not defined") || strings.Contains(out, "gofmt FAIL") {
		t.Fatalf("a formatted -ok.go was parsed as a flag or otherwise failed: %v\n%s", err, out)
	}

	out, err = lint(t, map[string]string{
		"-ok.go": "package ok\nfunc bad( ) {}\n",
	}, nil, "gofmt")
	if err == nil || !strings.Contains(out, "gofmt FAIL") || !strings.Contains(out, "-ok.go") {
		t.Fatalf("unformatted -ok.go passed or was not named: %v\n%s", err, out)
	}
	if strings.Contains(out, "no such file") || strings.Contains(out, "flag provided but not defined") {
		t.Fatalf("gofmt did not take -ok.go as a path:\n%s", out)
	}
}

// versionTree is the five files version-parity reads, all saying 1.2.3, laid
// out the way the real ones are: [Unreleased] headings above the newest
// release, a SECURITY.md table with one supported row, a v-prefixed default
// ref and a git dependency pinned by tag.
func versionTree() map[string]string {
	return map[string]string{
		"Cargo.toml":          "[workspace]\nmembers = [\"crates/x\"]\n\n[workspace.package]\nversion = \"1.2.3\"\nedition = \"2021\"\n\n[profile.release]\nopt-level = 3\n",
		"crates/x/Cargo.toml": "[package]\nname = \"x\"\nversion = \"9.9.9\"\n",
		"CHANGELOG.md": "# Changelog\n\n## [Unreleased] - 2026-10-25 · Something new\n\n- a change\n\n" +
			"## [1.2.3] - 2026-10-24\n\n### Security\n- a note\n\n## [1.2.2] - 2026-09-26\n",
		"SECURITY.md": "## Supported Versions\n\n| Version | Supported |\n| :--- | :--- |\n" +
			"| `v1.2.3` | :white_check_mark: |\n| `< v1.2.3` | :x: |\n",
		"install.sh":       "#!/usr/bin/env bash\nset -euo pipefail\n\nGUSSET_DEFAULT_REF=\"v1.2.3\"\nGUSSET_DEFAULT_COMMIT=\"" + bakedCommit + "\"\nGUSSET_UPSTREAM_URL=\"https://example.invalid/x.git\"\n",
		"docs/adoption.md": "```toml\n[dependencies]\n# pin a release tag\ngusset_core = { package = \"gusset\", git = \"https://github.com/bharathvbcr/gusset\", tag = \"v1.2.3\" }\n```\n",
	}
}

func TestVersionParityPassesWhenEveryInputAgrees(t *testing.T) {
	// The tag exists, so the baked commit is verified; with no tag the step is
	// NOT VERIFIED (release window), which is not a PASS.
	out, err := lintWith(t, versionTree(), nil, tagFixture(t, tagLocal, false, "", false), "version-parity")
	if err != nil || !strings.Contains(out, "version-parity PASS") {
		t.Fatalf("five agreeing inputs did not pass: %v\n%s", err, out)
	}
	// A crate's own [package] version is not the workspace's.
	if strings.Contains(out, "9.9.9") {
		t.Errorf("read a version outside [workspace.package]:\n%s", out)
	}
}

// One planted disagreement per input, and each way an input can fail to say
// anything: a check that could not read an input must not pass.
func TestVersionParityFailsOnEachMismatch(t *testing.T) {
	type edit struct{ file, from, to string }
	for name, c := range map[string]struct {
		edits []edit
		drop  string
		want  string // the input the failure must name
	}{
		"cargo bumped alone":          {edits: []edit{{"Cargo.toml", `version = "1.2.3"`, `version = "1.2.4"`}}, want: "CHANGELOG.md"},
		"changelog heading":           {edits: []edit{{"CHANGELOG.md", "## [1.2.3]", "## [1.2.4]"}}, want: "CHANGELOG.md"},
		"changelog only unreleased":   {edits: []edit{{"CHANGELOG.md", "## [1.2.3] - 2026-10-24", "## [Unreleased] - 2026-10-24"}, {"CHANGELOG.md", "## [1.2.2] - 2026-09-26", "## [Unreleased] - 2026-09-26"}}, want: "CHANGELOG.md"},
		"security supported row":      {edits: []edit{{"SECURITY.md", "| `v1.2.3` |", "| `v1.2.2` |"}}, want: "SECURITY.md"},
		"security two supported rows": {edits: []edit{{"SECURITY.md", "| `< v1.2.3` | :x: |", "| `v1.2.2` | :white_check_mark: |\n| `< v1.2.2` | :x: |"}}, want: "SECURITY.md"},
		"security unsupported row":    {edits: []edit{{"SECURITY.md", "| `< v1.2.3` |", "| `< v1.2.2` |"}}, want: "SECURITY.md"},
		"install.sh default ref":      {edits: []edit{{"install.sh", `GUSSET_DEFAULT_REF="v1.2.3"`, `GUSSET_DEFAULT_REF="v1.2.2"`}}, want: "install.sh"},
		"install.sh ref without v":    {edits: []edit{{"install.sh", `GUSSET_DEFAULT_REF="v1.2.3"`, `GUSSET_DEFAULT_REF="1.2.3"`}}, want: "install.sh"},
		"adoption.md tag":             {edits: []edit{{"docs/adoption.md", `tag = "v1.2.3"`, `tag = "v1.2.2"`}}, want: "docs/adoption.md"},
		"adoption.md rev, not a tag":  {edits: []edit{{"docs/adoption.md", `tag = "v1.2.3"`, `rev = "abc123"`}}, want: "docs/adoption.md"},
		"cargo version not x.y.z":     {edits: []edit{{"Cargo.toml", `version = "1.2.3"`, `version = "1.2"`}}, want: "Cargo.toml"},
		"cargo version outside table": {edits: []edit{{"Cargo.toml", "[workspace.package]\nversion = \"1.2.3\"\n", "[workspace.package]\n"}}, want: "Cargo.toml"},
		"missing SECURITY.md":         {drop: "SECURITY.md", want: "SECURITY.md"},
		"missing docs/adoption.md":    {drop: "docs/adoption.md", want: "docs/adoption.md"},
	} {
		files := versionTree()
		for _, e := range c.edits {
			body := files[e.file]
			if !strings.Contains(body, e.from) {
				t.Fatalf("%s: fixture %s has no %q", name, e.file, e.from)
			}
			files[e.file] = strings.Replace(body, e.from, e.to, 1)
		}
		if c.drop != "" {
			delete(files, c.drop)
		}
		out, err := lint(t, files, nil, "version-parity")
		if err == nil || !strings.Contains(out, "version-parity FAIL") {
			t.Errorf("%s: the mismatch passed: %v\n%s", name, err, out)
			continue
		}
		if !strings.Contains(out, "::error::version-parity: "+c.want) {
			t.Errorf("%s: the failure does not name %s:\n%s", name, c.want, out)
		}
	}
}

// bench/seed is excluded the way `grep -v '^bench/seed/'` excluded it, including
// a file gofmt cannot parse. A sibling outside that tree is still gated.
func TestGofmtStillExcludesBenchSeed(t *testing.T) {
	out, err := lint(t, map[string]string{
		"bench/seed/bad.go":  "package seed\nfunc (\n",
		"bench/seed/ugly.go": "package seed\nfunc bad( ) {}\n",
		"ok.go":              "package ok\n\nfunc F() {}\n",
	}, nil, "gofmt")
	if err != nil {
		t.Fatalf("bench/seed was not excluded: %v\n%s", err, out)
	}
	out, err = lint(t, map[string]string{
		"bench/seed/ugly.go": "package seed\nfunc bad( ) {}\n",
		"ugly.go":            "package ok\nfunc bad( ) {}\n",
	}, nil, "gofmt")
	if err == nil || !strings.Contains(out, "ugly.go") || strings.Contains(out, "bench/seed/") {
		t.Fatalf("exclusion or the real file is wrong: %v\n%s", err, out)
	}
}

// $gobin must be prepended to PATH so a pinned tool installed in GOBIN shadows
// an older system binary earlier on PATH.
func TestLintPrependsGoBinToPath(t *testing.T) {
	staleDir := t.TempDir()
	gobinDir := t.TempDir()
	stale := filepath.Join(staleDir, "staticcheck")
	pinned := filepath.Join(gobinDir, "staticcheck")
	if err := os.WriteFile(stale, []byte("#!/bin/sh\necho 'staticcheck 2020.1 (0.0.1)'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Read STATICCHECK_VERSION from versions.env so this test never rots on bumps.
	verBytes, err := os.ReadFile("versions.env")
	if err != nil {
		t.Fatal(err)
	}
	var wantVer string
	for _, line := range strings.Split(string(verBytes), "\n") {
		if strings.HasPrefix(line, "STATICCHECK_VERSION=") {
			wantVer = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(line), "STATICCHECK_VERSION="), "v")
		}
	}
	if wantVer == "" {
		t.Fatal("could not read STATICCHECK_VERSION from versions.env")
	}
	if err := os.WriteFile(pinned, []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo \"staticcheck 2026.2.2 ("+wantVer+")\"; fi\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := lint(t, map[string]string{
		"go.mod": "module example.com/p\n\ngo 1.24\n",
		"a.go":   "package p\n\nfunc F() {}\n",
	}, []string{
		"GOBIN=" + gobinDir,
		"PATH=" + staleDir + ":" + os.Getenv("PATH"),
	}, "staticcheck")
	if err != nil || !strings.Contains(out, "staticcheck PASS") {
		t.Fatalf("pinned staticcheck in GOBIN did not shadow stale binary on PATH: %v\n%s", err, out)
	}
}

// Nested tracked go.mod modules and build-tagged files (darwin, windows, asan,
// gusset_uniffi_engine, goexperiment.simd) must all be checked by go-vet and
// gussetvet.
func TestLintDiscoversNestedGoModulesAndBuildTags(t *testing.T) {
	// Nested Go module with a go vet printf mismatch must fail go-vet.
	out, err := lint(t, map[string]string{
		"go.mod":        "module example.com/root\n\ngo 1.24\n",
		"ok.go":         "package root\n\nfunc F() {}\n",
		"nested/go.mod": "module example.com/nested\n\ngo 1.24\n",
		"nested/bad.go": "package nested\n\nimport \"fmt\"\n\nfunc Bad() { fmt.Printf(\"%d\", \"not-an-int\") }\n",
	}, nil, "go-vet")
	if err == nil || !strings.Contains(out, "go-vet FAIL") {
		t.Fatalf("nested go.mod vet defect passed: %v\n%s", err, out)
	}

	// Build-tagged files must each be vetted.
	for _, tag := range []string{"darwin", "windows", "asan", "gusset_uniffi_engine", "goexperiment.simd"} {
		t.Run("go-vet tag "+tag, func(t *testing.T) {
			out, err := lint(t, map[string]string{
				"go.mod":    "module example.com/root\n\ngo 1.24\n",
				"ok.go":     "package root\n\nfunc F() {}\n",
				"tagged.go": "//go:build " + tag + "\n\npackage root\n\nimport \"fmt\"\n\nfunc Bad() { fmt.Printf(\"%d\", \"not-an-int\") }\n",
			}, nil, "go-vet")
			if err == nil || !strings.Contains(out, "go-vet FAIL") {
				t.Fatalf("go-vet missed defect under tag %s: %v\n%s", tag, err, out)
			}
		})
	}

	// Nested Go module with a C.free call must fail gussetvet.
	out, err = lint(t, map[string]string{
		"go.mod":        "module example.com/root\n\ngo 1.24\n",
		"ok.go":         "package root\n\nfunc F() {}\n",
		"nested/go.mod": "module example.com/nested\n\ngo 1.24\n",
		"nested/bad.go": "package nested\n\nimport \"C\"\nimport \"unsafe\"\n\nfunc Bad(p unsafe.Pointer) { C.free(p) }\n",
	}, nil, "gussetvet")
	if err == nil || !strings.Contains(out, "gussetvet FAIL") || !strings.Contains(out, "C.free") {
		t.Fatalf("gussetvet missed C.free in nested go.mod: %v\n%s", err, out)
	}
}

// Standalone Cargo manifests (root + every tracked nested Cargo.toml with
// [workspace]) must all be checked independently by cargo-clippy, cargo-fmt,
// and cargo-deny, while workspace members without [workspace] are not
// duplicated.
func TestLintDiscoversNestedStandaloneCargoManifests(t *testing.T) {
	stubDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "cargo.log")
	verBytes, err := os.ReadFile("versions.env")
	if err != nil {
		t.Fatal(err)
	}
	var denyVer string
	for _, line := range strings.Split(string(verBytes), "\n") {
		if strings.HasPrefix(line, "CARGO_DENY_VERSION=") {
			denyVer = strings.TrimPrefix(strings.TrimSpace(line), "CARGO_DENY_VERSION=")
		}
	}
	// Stub cargo logs every invocation and fails on root Cargo.toml to prove
	// nested manifests still run independently.
	cargoStub := `#!/bin/sh
echo "cargo $*" >> "$CARGO_LOG"
case " $* " in
*" --manifest-path Cargo.toml "*|*" deny --config deny.toml check "*) exit 1 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(stubDir, "cargo"), []byte(cargoStub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "cargo-deny"), []byte("#!/bin/sh\necho 'cargo-deny "+denyVer+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"Cargo.toml":               "[workspace]\nmembers = [\"crates/member\"]\n",
		"crates/member/Cargo.toml": "[package]\nname = \"member\"\nversion = \"0.1.0\"\n",
		"sub/Cargo.toml":           "[package]\nname = \"sub\"\nversion = \"0.1.0\"\n[workspace]\n",
		"deny.toml":                "[advisories]\nversion = 2\n",
	}
	out, err := lint(t, files, []string{
		"CARGO_LOG=" + logFile,
		"PATH=" + stubDir + ":" + os.Getenv("PATH"),
	}, "cargo-clippy", "cargo-fmt", "cargo-deny")
	if err == nil {
		t.Fatalf("expected failure when root Cargo.toml fails:\n%s", out)
	}
	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logged := string(logBytes)
	for _, want := range []string{
		"cargo clippy --locked --manifest-path Cargo.toml --all-targets -- -D warnings",
		"cargo clippy --locked --manifest-path sub/Cargo.toml --all-targets -- -D warnings",
		"cargo fmt --manifest-path Cargo.toml --all -- --check",
		"cargo fmt --manifest-path sub/Cargo.toml --all -- --check",
		"cargo deny --config deny.toml check",
		"cargo deny --manifest-path sub/Cargo.toml --config deny.toml check",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("missing expected invocation %q in cargo log:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "crates/member/Cargo.toml") {
		t.Errorf("workspace member crates/member/Cargo.toml should not be invoked as standalone:\n%s", logged)
	}
}

// TestRunFilteredTestWrapper verifies that tools/ci/run_filtered_test.sh passes
// when at least one test passes, fails on zero matches or all-skipped runs, and
// preserves the underlying exit code on test failure.
func TestRunFilteredTestWrapper(t *testing.T) {
	wrapper, err := filepath.Abs("run_filtered_test.sh")
	if err != nil {
		t.Fatal(err)
	}
	stubDir := t.TempDir()
	writeStub := func(name, body string) string {
		p := filepath.Join(stubDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	goPass := writeStub("go-pass.test", `printf '=== RUN   TestOk\n--- PASS: TestOk (0.00s)\nPASS\n'`)
	goZero := writeStub("go-zero.test", `printf 'testing: warning: no tests to run\nPASS\n'`)
	goSkip := writeStub("go-skip.test", `printf '=== RUN   TestSkipped\n--- SKIP: TestSkipped (0.00s)\nPASS\n'`)
	goFail := writeStub("go-fail.test", `printf '--- FAIL: TestBad (0.00s)\nFAIL\n'; exit 7`)
	cargoPass := writeStub("cargo-pass", `printf 'running 2 tests\ntest a ... ok\ntest b ... ok\ntest result: ok. 2 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s\n'`)
	cargoZero := writeStub("cargo-zero", `printf 'running 0 tests\ntest result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 4 filtered out; finished in 0.00s\n'`)
	cargoFail := writeStub("cargo-fail", `printf 'test result: FAILED. 0 passed; 1 failed;\n'; exit 101`)

	runCase := func(args ...string) (string, int) {
		cmd := exec.Command("sh", append([]string{wrapper}, args...)...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode()
		}
		t.Fatalf("unexpected error running wrapper: %v", err)
		return "", -1
	}

	if out, code := runCase(goPass); code != 0 {
		t.Errorf("go pass: exit %d, want 0:\n%s", code, out)
	}
	if out, code := runCase(goZero); code == 0 {
		t.Errorf("go zero matches: exit 0, want non-zero:\n%s", out)
	}
	if out, code := runCase(goSkip); code == 0 {
		t.Errorf("go all skipped: exit 0, want non-zero:\n%s", out)
	}
	if out, code := runCase(goFail); code != 7 {
		t.Errorf("go fail: exit %d, want 7:\n%s", code, out)
	}
	if out, code := runCase("--cargo", cargoPass); code != 0 {
		t.Errorf("cargo pass: exit %d, want 0:\n%s", code, out)
	}
	if out, code := runCase("--cargo", cargoZero); code == 0 {
		t.Errorf("cargo zero matches: exit 0, want non-zero:\n%s", out)
	}
	if out, code := runCase("--cargo", cargoFail); code != 101 {
		t.Errorf("cargo fail: exit %d, want 101:\n%s", code, out)
	}
}
