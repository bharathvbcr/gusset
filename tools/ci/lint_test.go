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
	cgoFreePkg    = "pure" + "go"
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
		"a.go":      "package a\n\n// Not a cgo-free trampoline (like " + cgoFreePkg + " or\n// " + asmTrampoline + "), and not an IPC bus.\nfunc F() {}\n",
		"b.rs":      "// " + asmTrampoline + " and " + cgoFreePkg + " are refused\nfn main() {}\n",
		"go.mod":    "module example.com/a\n\n// " + cgoFreePkg + " is refused (R13)\ngo 1.27\n",
		"README.md": "No " + cgoFreePkg + " or " + asmTrampoline + " in this repo.\n",
	}, nil, "forbidden-patterns")
	if err != nil {
		t.Fatalf("a comment naming the rule failed the audit: %v\n%s", err, out)
	}
	if !strings.Contains(out, "forbidden-patterns PASS") {
		t.Errorf("no PASS line in:\n%s", out)
	}
}

func TestForbiddenAuditCatchesRealUses(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"trampoline call": {"a.go": "package a\nfunc F() { " + asmTrampoline + "(nil, nil) }\n"},
		"trailing":        {"a.go": "package a\nvar x = 1 // " + asmTrampoline + "\nfunc G() { " + asmTrampoline + "() }\n"},
		"linkname":        {"a.go": "package a\n" + linkname + " f runtime.f\nfunc f()\n"},
		"cgocheck":        {"a.go": "package a\nconst e = \"GODEBUG=" + cgocheck + "\"\n"},
		"invalidptr":      {"a.go": "package a\nconst e = \"" + invalidptr + "\"\n"},
		"nolint":          {"a.go": "package a\nfunc F() {} " + nolint + ":all\n"},
		cgoFreePkg + " import": {
			"a.go": "package a\nimport _ \"github.com/ebitengine/" + cgoFreePkg + "\"\n",
		},
		cgoFreePkg + " call": {
			"a.go": "package a\nfunc F() { " + cgoFreePkg + ".RegisterLibFunc(nil, 0, \"f\") }\n",
		},
		cgoFreePkg + " rust": {
			"b.rs": "fn main() { let _ = \"" + cgoFreePkg + "\"; }\n",
		},
		cgoFreePkg + " root go.mod": {
			"go.mod": "module example.com/a\n\ngo 1.27\n\nrequire github.com/ebitengine/" + cgoFreePkg + " v0.8.0\n",
		},
		cgoFreePkg + " nested go.mod": {
			"sub/go.mod": "module example.com/sub\n\ngo 1.27\n\nrequire github.com/ebitengine/" + cgoFreePkg + " v0.8.0\n",
		},
	} {
		out, err := lint(t, files, nil, "forbidden-patterns")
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
		"adoption.md crates.io":       {edits: []edit{{"docs/adoption.md", `git = "https://github.com/bharathvbcr/gusset", tag = "v1.2.3"`, `version = "1.2.2"`}}, want: "docs/adoption.md"},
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

// $gobin must be prepended to PATH so pinned tools in GOBIN shadow older
// system binaries already on PATH.
func TestLintPrependsGoBinAheadOfSystemPath(t *testing.T) {
	versions, err := os.ReadFile("versions.env")
	if err != nil {
		t.Fatal(err)
	}
	var wantSC string
	for _, l := range strings.Split(string(versions), "\n") {
		if v, ok := strings.CutPrefix(l, "STATICCHECK_VERSION="); ok {
			wantSC = strings.TrimPrefix(strings.TrimSpace(v), "v")
		}
	}
	if wantSC == "" {
		t.Fatal("versions.env pins no STATICCHECK_VERSION")
	}

	sysBin := t.TempDir()
	goBin := t.TempDir()
	// System staticcheck reports a stale version; GOBIN staticcheck reports the pinned version.
	if err := os.WriteFile(filepath.Join(sysBin, "staticcheck"), []byte("#!/bin/sh\necho 'staticcheck 2020.1 (0.0.1)'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goBin, "staticcheck"), []byte("#!/bin/sh\necho 'staticcheck 2026.1 ("+wantSC+")'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"GOBIN=" + goBin,
		"PATH=" + sysBin + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	out, runErr := lint(t, map[string]string{
		"go.mod": "module example.com/root\n\ngo 1.27\n",
		"a.go":   "package root\n\nfunc F() {}\n",
	}, env, "staticcheck")
	if runErr != nil || !strings.Contains(out, "staticcheck PASS") {
		t.Fatalf("lint.sh did not prefer GOBIN over system PATH: %v\n%s", runErr, out)
	}
}

// Nested Go modules and nested standalone Cargo manifests must be discovered
// and checked automatically without manual lists.
func TestLintDiscoversNestedGoModulesAndCargoManifests(t *testing.T) {
	// A vet bug planted inside a nested Go module must fail `lint.sh go-vet`.
	out, err := lint(t, map[string]string{
		"go.mod":         "module example.com/root\n\ngo 1.27\n",
		"root.go":        "package root\n\nfunc Ok() {}\n",
		"sub/go.mod":     "module example.com/sub\n\ngo 1.27\n",
		"sub/bad_vet.go": "package sub\n\nimport \"fmt\"\n\nfunc Bad() { _ = fmt.Sprintf(\"%d\", \"not-an-int\") }\n",
	}, nil, "go-vet")
	if err == nil || !strings.Contains(out, "go-vet FAIL") {
		t.Fatalf("vet bug in nested Go module sub/ was not caught:\n%s", out)
	}
	if !strings.Contains(out, "go vet [sub]") {
		t.Errorf("expected nested module sub in output:\n%s", out)
	}

	// So must an idiom the modernize analyzers replace, with nothing else wrong.
	out, err = lint(t, map[string]string{
		"go.mod":     "module example.com/root\n\ngo 1.27\n",
		"root.go":    "package root\n\nfunc Ok() {}\n",
		"sub/go.mod": "module example.com/sub\n\ngo 1.27\n",
		"sub/old.go": "package sub\n\nfunc Old(f func(int)) {\n\tfor i := 0; i < 3; i++ {\n\t\tf(i)\n\t}\n}\n",
	}, nil, "go-vet")
	if err == nil || !strings.Contains(out, "go-vet FAIL") || !strings.Contains(out, "can be modernized using range over int") {
		t.Fatalf("legacy loop in nested Go module sub/ was not caught:\n%s", out)
	}

	// A nested standalone Cargo manifest must be checked by cargo-deny with --config deny.toml.
	versions, err := os.ReadFile("versions.env")
	if err != nil {
		t.Fatal(err)
	}
	var wantDeny string
	for _, l := range strings.Split(string(versions), "\n") {
		if v, ok := strings.CutPrefix(l, "CARGO_DENY_VERSION="); ok {
			wantDeny = strings.TrimSpace(v)
		}
	}
	logPath := filepath.Join(t.TempDir(), "cargo.log")
	pathEnv := shimDir(t, map[string]string{
		"cargo-deny": `echo "cargo-deny ` + wantDeny + `"`,
		"cargo":      `echo "$*" >> "` + logPath + `"`,
	})
	out, err = lint(t, map[string]string{
		"deny.toml":             "[advisories]\nversion = 2\n",
		"Cargo.toml":            "[workspace]\nmembers = [\"crates/a\"]\n",
		"crates/a/Cargo.toml":   "[package]\nname = \"a\"\nversion = \"0.1.0\"\n",
		"nested/Cargo.toml":     "[package]\nname = \"nested\"\nversion = \"0.1.0\"\n\n[workspace]\n",
		"other/deep/Cargo.toml": "[package]\nname = \"deep\"\nversion = \"0.1.0\"\n\n[workspace]\n",
	}, []string{pathEnv}, "cargo-deny")
	if err != nil || !strings.Contains(out, "cargo-deny PASS") {
		t.Fatalf("cargo-deny failed on standalone manifests: %v\n%s", err, out)
	}
	calls, _ := os.ReadFile(logPath)
	callsStr := string(calls)
	if !strings.Contains(callsStr, "--manifest-path nested/Cargo.toml --config deny.toml check") {
		t.Errorf("nested/Cargo.toml not checked with --config deny.toml:\n%s", callsStr)
	}
	if !strings.Contains(callsStr, "--manifest-path other/deep/Cargo.toml --config deny.toml check") {
		t.Errorf("other/deep/Cargo.toml not checked with --config deny.toml:\n%s", callsStr)
	}
	if strings.Contains(callsStr, "crates/a/Cargo.toml") {
		t.Errorf("workspace member crates/a/Cargo.toml should not be checked separately:\n%s", callsStr)
	}
}

// A step whose pinned tool is absent could not run, so it must never be
// summarised the way a step that ran and passed is. The PATH here keeps a
// working `go` (the delegating cigate steps need it) but GOBIN is empty, so
// staticcheck, govulncheck and cargo-deny are all missing.
func TestMissingPinnedToolIsNeverReportedAsPass(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}
	onlyGo := t.TempDir()
	if err := os.Symlink(goBin, filepath.Join(onlyGo, "go")); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"GOBIN=" + t.TempDir(),
		"PATH=" + onlyGo + string(os.PathListSeparator) + "/usr/bin:/bin",
	}
	steps := []string{"staticcheck", "govulncheck", "cargo-deny"}
	out, runErr := lint(t, map[string]string{"go.mod": "module a\n\ngo 1.27\n", "a.go": "package a\n"}, env, steps...)
	if runErr == nil {
		t.Fatalf("lint.sh exited 0 with every pinned tool missing:\n%s", out)
	}
	if strings.Contains(out, "lint: every step passed") {
		t.Errorf("lint.sh claimed every step passed with tools missing:\n%s", out)
	}
	for _, s := range steps {
		if strings.Contains(out, s+" PASS") {
			t.Errorf("%s reported PASS although its tool is missing:\n%s", s, out)
		}
		if !strings.Contains(out, s+" FAIL") {
			t.Errorf("summary lacks %q:\n%s", s+" FAIL", out)
		}
		if !strings.Contains(out, s+" is not installed") {
			t.Errorf("no install hint for missing %s:\n%s", s, out)
		}
	}
}
