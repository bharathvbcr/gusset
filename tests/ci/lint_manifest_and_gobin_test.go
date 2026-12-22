package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// readVersionsEnv parses KEY=VALUE lines from tools/ci/versions.env.
func readVersionsEnv(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("../../tools/ci/versions.env")
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			vars[k] = v
		}
	}
	return vars
}

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func initGitRepo(t *testing.T, files map[string]string) string {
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
	return root
}

// cleanEnv returns os.Environ() with any keys in drop removed and extra appended.
func cleanEnv(drop []string, extra ...string) []string {
	dropSet := map[string]bool{}
	for _, k := range drop {
		dropSet[k] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !dropSet[k] {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

func TestLintPrependsGobinAheadOfSystemPATH(t *testing.T) {
	versions := readVersionsEnv(t)
	scVer := strings.TrimPrefix(versions["STATICCHECK_VERSION"], "v")
	if scVer == "" {
		t.Fatal("STATICCHECK_VERSION missing from tools/ci/versions.env")
	}

	script, err := filepath.Abs("../../tools/ci/lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go not found on PATH: %v", err)
	}
	goBinDir := filepath.Dir(realGo)

	newFixtureRepo := func(t *testing.T) string {
		t.Helper()
		return initGitRepo(t, map[string]string{
			"go.mod": "module example.invalid/linttest\n\ngo 1.27\n",
			"a.go":   "package linttest\n\nfunc F() {}\n",
		})
	}

	makeStaticcheckStub := func(t *testing.T, dir, version, tag, logPath string) {
		t.Helper()
		body := "#!/bin/sh\n" +
			"if [ \"${1:-}\" = \"-version\" ]; then\n" +
			"  echo \"staticcheck 2026.0 (" + version + ")\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"" + tag + "\" >> \"" + logPath + "\"\n" +
			"exit 0\n"
		writeExec(t, filepath.Join(dir, "staticcheck"), body)
	}

	t.Run("GOBIN_beats_stale_system_PATH", func(t *testing.T) {
		repo := newFixtureRepo(t)
		staleDir := t.TempDir()
		gobinDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "invoked.log")

		makeStaticcheckStub(t, staleDir, "0.0.1-stale", "stale", logPath)
		makeStaticcheckStub(t, gobinDir, scVer, "pinned-gobin", logPath)

		cmd := exec.Command("sh", script, "staticcheck")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"GOBIN="+gobinDir,
			"PATH="+staleDir+":"+goBinDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected pinned $GOBIN staticcheck to win over stale PATH: %v\n%s", err, out)
		}
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("pinned staticcheck was never invoked: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(got)) != "pinned-gobin" {
			t.Fatalf("want pinned-gobin to run, got %q\n%s", string(got), out)
		}
	})

	t.Run("GOPATH_bin_beats_stale_system_PATH", func(t *testing.T) {
		repo := newFixtureRepo(t)
		staleDir := t.TempDir()
		gopathDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "invoked.log")

		makeStaticcheckStub(t, staleDir, "0.0.1-stale", "stale", logPath)
		makeStaticcheckStub(t, filepath.Join(gopathDir, "bin"), scVer, "pinned-gopath", logPath)

		cmd := exec.Command("sh", script, "staticcheck")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"GOBIN=",
			"GOPATH="+gopathDir,
			"PATH="+staleDir+":"+goBinDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected pinned $GOPATH/bin staticcheck to win over stale PATH: %v\n%s", err, out)
		}
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("pinned staticcheck was never invoked: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(got)) != "pinned-gopath" {
			t.Fatalf("want pinned-gopath to run, got %q\n%s", string(got), out)
		}
	})

	t.Run("empty_gobin_and_gopath_does_not_prepend_cwd", func(t *testing.T) {
		repo := newFixtureRepo(t)
		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "invoked.log")

		// Stub `go` returning empty GOBIN and GOPATH, while delegating `go run`
		// so lint.sh can launch cigate.
		writeExec(t, filepath.Join(binDir, "go"), "#!/bin/sh\n"+
			"if [ \"${1:-}\" = \"env\" ]; then echo ''; exit 0; fi\n"+
			"if [ \"${1:-}\" = \"version\" ]; then echo 'go version go1.27.5 linux/amd64'; exit 0; fi\n"+
			"if [ \"${1:-}\" = \"run\" ]; then exec \""+realGo+"\" \"$@\"; fi\n"+
			"exit 0\n")
		makeStaticcheckStub(t, binDir, scVer, "from-path", logPath)
		// Poisoned binary in CWD (repo root); must never be executed if PATH is not prefixed with ":".
		makeStaticcheckStub(t, repo, scVer, "poisoned-cwd", logPath)

		goCache, _ := exec.Command(realGo, "env", "GOCACHE").Output()
		goModCache, _ := exec.Command(realGo, "env", "GOMODCACHE").Output()
		cmd := exec.Command("sh", script, "staticcheck")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT", "HOME"},
			"HOME="+t.TempDir(),
			"GOCACHE="+strings.TrimSpace(string(goCache)),
			"GOMODCACHE="+strings.TrimSpace(string(goModCache)),
			"LINT_ROOT="+repo,
			"PATH="+binDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("lint.sh staticcheck failed with empty gobin/gopath: %v\n%s", err, out)
		}
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("staticcheck was never invoked: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(got)) != "from-path" {
			t.Fatalf("empty gobin/gopath polluted PATH with CWD: got %q\n%s", string(got), out)
		}
	})

	t.Run("planted_reversed_PATH_order_is_caught", func(t *testing.T) {
		repo := newFixtureRepo(t)
		staleDir := t.TempDir()
		gobinDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "invoked.log")

		makeStaticcheckStub(t, staleDir, "0.0.1-stale", "stale", logPath)
		makeStaticcheckStub(t, gobinDir, scVer, "pinned-gobin", logPath)

		src, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), `PATH="$gobin:$PATH"`) {
			t.Fatal(`tools/ci/lint.sh no longer contains PATH="$gobin:$PATH"`)
		}
		planted := strings.Replace(string(src), `PATH="$gobin:$PATH"`, `PATH="$PATH:$gobin"`, 1)
		tmpDir := t.TempDir()
		plantedScript := filepath.Join(tmpDir, "lint.sh")
		writeExec(t, plantedScript, planted)
		envBytes, err := os.ReadFile("../../tools/ci/versions.env")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "versions.env"), envBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("sh", plantedScript, "staticcheck")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"GOBIN="+gobinDir,
			"PATH="+staleDir+":"+goBinDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("planted reversed PATH order passed; expected stale staticcheck to shadow $gobin:\n%s", out)
		}
		if !strings.Contains(string(out), "is not the pinned") {
			t.Fatalf("expected version-mismatch failure from stale staticcheck, got:\n%s", out)
		}
	})
}

var workspaceHeaderRe = regexp.MustCompile(`(?m)^\s*\[workspace\]\s*(?:#.*)?$`)

func isTestdataPath(p string) bool {
	return strings.HasPrefix(p, "testdata/") || strings.Contains(p, "/testdata/")
}

// repoManifests returns all non-testdata go.mod files and standalone Cargo.toml
// workspace roots in repoRoot, plus any non-workspace-root Cargo.toml members.
func repoManifests(t *testing.T, repoRoot string) (goMods, cargoRoots, cargoMembers []string) {
	t.Helper()
	ls := func(patterns ...string) []string {
		args := append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "--"}, patterns...)
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		var res []string
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" || isTestdataPath(line) {
				continue
			}
			res = append(res, line)
		}
		sort.Strings(res)
		return res
	}

	goMods = ls("go.mod", "*/go.mod")
	for _, m := range ls("Cargo.toml", "*/Cargo.toml") {
		b, err := os.ReadFile(filepath.Join(repoRoot, m))
		if err != nil {
			t.Fatal(err)
		}
		if m == "Cargo.toml" || workspaceHeaderRe.Match(b) {
			cargoRoots = append(cargoRoots, m)
		} else {
			cargoMembers = append(cargoMembers, m)
		}
	}
	return goMods, cargoRoots, cargoMembers
}

// installRecordingStubs installs lightweight stub binaries for go, staticcheck,
// govulncheck, cargo, and cargo-deny into binDir. Each lint invocation appends
// a line `TOOL|REL_CWD|ARGS` to logPath. If failMatch is non-empty and appears
// in the recorded line, the stub exits 1 after logging.
func installRecordingStubs(t *testing.T, binDir, repoRoot, logPath, failMatch string) {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go not found on PATH: %v", err)
	}
	versions := readVersionsEnv(t)
	scVer := strings.TrimPrefix(versions["STATICCHECK_VERSION"], "v")
	gvVer := versions["GOVULNCHECK_VERSION"]
	cdVer := versions["CARGO_DENY_VERSION"]

	relHelper := `rel_cwd() {
  p=$(pwd)
  root="` + repoRoot + `"
  if [ "$p" = "$root" ]; then
    echo "."
  else
    echo "${p#"$root"/}"
  fi
}
record_and_check() {
  line="$1|$(rel_cwd)|$2"
  printf '%s\n' "$line" >> "` + logPath + `"
  if [ -n "` + failMatch + `" ]; then
    case "$line" in
    *"` + failMatch + `"*) exit 1 ;;
    esac
  fi
  exit 0
}
`

	writeExec(t, filepath.Join(binDir, "go"), "#!/bin/sh\n"+relHelper+`
case "${1:-}" in
env)
  case "${2:-}" in
  GOBIN) echo "`+binDir+`" ;;
  GOPATH) echo "" ;;
  esac
  exit 0
  ;;
version)
  echo "go version go1.27.5 linux/amd64"
  exit 0
  ;;
run)
  exec "`+realGo+`" "$@"
  ;;
vet)
  record_and_check "go-vet" "$*"
  ;;
esac
exit 0
`)

	writeExec(t, filepath.Join(binDir, "staticcheck"), "#!/bin/sh\n"+relHelper+`
if [ "${1:-}" = "-version" ]; then
  echo "staticcheck 2026.2.2 (`+scVer+`)"
  exit 0
fi
record_and_check "staticcheck" "$*"
`)

	writeExec(t, filepath.Join(binDir, "govulncheck"), "#!/bin/sh\n"+relHelper+`
if [ "${1:-}" = "-version" ]; then
  echo "Go: go1.27.5"
  echo "Scanner: govulncheck@`+gvVer+`"
  exit 0
fi
record_and_check "govulncheck" "$*"
`)

	writeExec(t, filepath.Join(binDir, "cargo-deny"), "#!/bin/sh\n"+`
if [ "${1:-}" = "--version" ]; then
  echo "cargo-deny `+cdVer+`"
  exit 0
fi
exit 0
`)

	writeExec(t, filepath.Join(binDir, "cargo"), "#!/bin/sh\n"+relHelper+`
sub="${1:-}"
shift || true
case "$sub" in
clippy) record_and_check "cargo-clippy" "$*" ;;
fmt)    record_and_check "cargo-fmt" "$*" ;;
deny)   record_and_check "cargo-deny" "$*" ;;
esac
exit 0
`)
}

func TestLintCoversEveryStandaloneManifest(t *testing.T) {
	script, err := filepath.Abs("../../tools/ci/lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if repoRoot, err = filepath.EvalSymlinks(repoRoot); err != nil {
		t.Fatal(err)
	}

	goMods, cargoRoots, cargoMembers := repoManifests(t, repoRoot)
	if len(goMods) < 4 {
		t.Fatalf("expected at least 4 standalone go.mod manifests, got %v", goMods)
	}
	if len(cargoRoots) < 6 {
		t.Fatalf("expected at least 6 standalone Cargo.toml workspaces, got %v", cargoRoots)
	}

	// Verify every non-workspace-root Cargo.toml is an explicit member of root Cargo.toml.
	rootCargo, err := os.ReadFile(filepath.Join(repoRoot, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range cargoMembers {
		memberDir := filepath.Dir(m)
		if !strings.Contains(string(rootCargo), `"`+memberDir+`"`) {
			t.Errorf("nested Cargo.toml %s has no [workspace] and is not listed in root Cargo.toml members", m)
		}
	}

	t.Run("real_repo_all_manifests_covered", func(t *testing.T) {
		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "calls.log")
		installRecordingStubs(t, binDir, repoRoot, logPath, "")

		cmd := exec.Command("sh", script, "go-vet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repoRoot,
			"GOBIN="+binDir,
			"PATH="+binDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("lint.sh failed against stubbed real repo: %v\n%s", err, out)
		}

		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("failed to read stub log: %v", err)
		}
		seenGo := map[string]map[string]bool{
			"go-vet":      {},
			"staticcheck": {},
			"govulncheck": {},
		}
		seenCargo := map[string]map[string]bool{
			"cargo-clippy": {},
			"cargo-fmt":    {},
			"cargo-deny":   {},
		}
		uniffiClippyTargetPinned := false

		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			parts := strings.SplitN(line, "|", 3)
			if len(parts) != 3 {
				t.Fatalf("malformed log line: %q", line)
			}
			tool, cwd, args := parts[0], parts[1], parts[2]
			switch tool {
			case "go-vet", "staticcheck", "govulncheck":
				mod := "go.mod"
				if cwd != "." {
					mod = cwd + "/go.mod"
				}
				seenGo[tool][mod] = true
			case "cargo-clippy", "cargo-fmt", "cargo-deny":
				manifest := "Cargo.toml"
				fields := strings.Fields(args)
				for i := 0; i+1 < len(fields); i++ {
					if fields[i] == "--manifest-path" {
						manifest = fields[i+1]
					}
				}
				seenCargo[tool][manifest] = true
				if tool == "cargo-clippy" && manifest == uniffiManifest && strings.Contains(args, uniffiTargetDir) {
					uniffiClippyTargetPinned = true
				}
			}
		}

		for _, step := range []string{"go-vet", "staticcheck", "govulncheck"} {
			for _, m := range goMods {
				if !seenGo[step][m] {
					t.Errorf("%s did not cover Go module %s (covered: %v)", step, m, seenGo[step])
				}
			}
		}
		for _, step := range []string{"cargo-clippy", "cargo-fmt", "cargo-deny"} {
			for _, m := range cargoRoots {
				if !seenCargo[step][m] {
					t.Errorf("%s did not cover Cargo workspace %s (covered: %v)", step, m, seenCargo[step])
				}
			}
			for _, m := range cargoMembers {
				if seenCargo[step][m] {
					t.Errorf("%s double-linted workspace member %s", step, m)
				}
			}
		}
		if !uniffiClippyTargetPinned {
			t.Errorf("cargo-clippy on %s did not pass %q", uniffiManifest, uniffiTargetDir)
		}
	})

	t.Run("continues_all_manifests_after_failure_and_exits_nonzero", func(t *testing.T) {
		repo := initGitRepo(t, map[string]string{
			"go.mod":         "module example.invalid/root\n\ngo 1.27\n",
			"sub/go.mod":     "module example.invalid/sub\n\ngo 1.27\n",
			"Cargo.toml":     "[workspace]\nmembers = []\n",
			"sub/Cargo.toml": "[workspace]\nmembers = []\n",
		})
		if repo, err = filepath.EvalSymlinks(repo); err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "calls.log")
		// Fail on root (`.` for Go steps, and `Cargo.toml` without `sub/` via `|.`).
		// Specifically fail on the first sorted manifest: `Cargo.toml` (not `sub/Cargo.toml`)
		// and `go.mod` (`.` cwd). We match `|.|` for Go steps and `|--` / `check`? Better:
		// fail on `sub` so we verify both root and sub ran and step fails.
		installRecordingStubs(t, binDir, repo, logPath, "sub")

		cmd := exec.Command("sh", script, "go-vet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"GOBIN="+binDir,
			"PATH="+binDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit when a nested manifest fails:\n%s", out)
		}
		for _, step := range []string{"go-vet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny"} {
			if !strings.Contains(string(out), step+" FAIL") {
				t.Errorf("expected %s FAIL in output:\n%s", step, out)
			}
		}
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		// 6 steps * 2 manifests = 12 invocations (none skipped after failure).
		if len(lines) != 12 {
			t.Fatalf("expected 12 invocations across 6 steps x 2 manifests, got %d:\n%s", len(lines), string(raw))
		}
	})

	t.Run("zero_manifests_fails_closed", func(t *testing.T) {
		repo := initGitRepo(t, map[string]string{
			"README.md":               "empty\n",
			"testdata/go.mod":         "module example.invalid/td\n\ngo 1.27\n",
			"testdata/Cargo.toml":     "[workspace]\n",
			"sub/testdata/go.mod":     "module example.invalid/td2\n\ngo 1.27\n",
			"sub/testdata/Cargo.toml": "[workspace]\n",
		})
		if repo, err = filepath.EvalSymlinks(repo); err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "calls.log")
		installRecordingStubs(t, binDir, repo, logPath, "")

		cmd := exec.Command("sh", script, "go-vet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"PATH="+binDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected zero-manifest repo to fail closed, but it passed:\n%s", out)
		}
		for _, step := range []string{"go-vet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny"} {
			if !strings.Contains(string(out), step+" FAIL") {
				t.Errorf("expected %s FAIL on zero manifests:\n%s", step, out)
			}
		}
		if !strings.Contains(string(out), "discovered zero") {
			t.Errorf("expected fail-closed zero-manifest message in:\n%s", out)
		}
	})

	t.Run("untracked_non_ignored_manifest_is_discovered_and_testdata_ignored", func(t *testing.T) {
		repo := initGitRepo(t, map[string]string{
			".gitignore":          "ignored/\n",
			"go.mod":              "module example.invalid/root\n\ngo 1.27\n",
			"Cargo.toml":          "[workspace]\nmembers = [\"crates/m\"]\n",
			"crates/m/Cargo.toml": "[package]\nname = \"m\"\nversion = \"0.1.0\"\n",
		})
		if repo, err = filepath.EvalSymlinks(repo); err != nil {
			t.Fatal(err)
		}
		// Add untracked non-ignored manifests, ignored manifests, and testdata manifests.
		extraFiles := map[string]string{
			"extra/go.mod":            "module example.invalid/extra\n\ngo 1.27\n",
			"extra/Cargo.toml":        "[workspace]\n",
			"ignored/go.mod":          "module example.invalid/ignored\n\ngo 1.27\n",
			"ignored/Cargo.toml":      "[workspace]\n",
			"testdata/go.mod":         "module example.invalid/td\n\ngo 1.27\n",
			"testdata/Cargo.toml":     "[workspace]\n",
			"sub/testdata/go.mod":     "module example.invalid/td2\n\ngo 1.27\n",
			"sub/testdata/Cargo.toml": "[workspace]\n",
		}
		for name, body := range extraFiles {
			p := filepath.Join(repo, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		binDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "calls.log")
		installRecordingStubs(t, binDir, repo, logPath, "")

		cmd := exec.Command("sh", script, "go-vet", "cargo-clippy")
		cmd.Env = cleanEnv(
			[]string{"PATH", "GOBIN", "GOPATH", "LINT_ROOT"},
			"LINT_ROOT="+repo,
			"GOBIN="+binDir,
			"PATH="+binDir+":/usr/bin:/bin",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("lint.sh failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		log := string(raw)
		if !strings.Contains(log, "go-vet|extra|") {
			t.Errorf("untracked extra/go.mod was not discovered:\n%s", log)
		}
		if !strings.Contains(log, "cargo-clippy|.|--locked --manifest-path extra/Cargo.toml --target-dir extra/target") {
			t.Errorf("untracked extra/Cargo.toml was not discovered with isolated --target-dir:\n%s", log)
		}
		for _, forbidden := range []string{"ignored", "testdata", "crates/m"} {
			if strings.Contains(log, forbidden) {
				t.Errorf("unexpectedly linted %s:\n%s", forbidden, log)
			}
		}
	})
}
