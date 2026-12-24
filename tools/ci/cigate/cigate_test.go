package main

import (
	"bytes"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPrependGoBinPrecedesSystemPath(t *testing.T) {
	gobin := t.TempDir()
	sysbin := t.TempDir()
	env := []string{
		"GOBIN=" + gobin,
		"PATH=" + sysbin + string(os.PathListSeparator) + "/usr/bin",
	}
	got := prependGoBin(env)
	pathVal := getEnv(got, "PATH")
	parts := filepath.SplitList(pathVal)
	if len(parts) < 2 || parts[0] != gobin || parts[1] != sysbin {
		t.Fatalf("PATH=%q: want %q prepended before %q", pathVal, gobin, sysbin)
	}

	// Fallback to GOPATH/bin when GOBIN is unset.
	gopath := t.TempDir()
	envFallback := []string{
		"GOBIN=",
		"GOPATH=" + gopath,
		"PATH=" + sysbin,
	}
	gotFallback := prependGoBin(envFallback)
	wantBin := filepath.Join(gopath, "bin")
	partsFallback := filepath.SplitList(getEnv(gotFallback, "PATH"))
	if len(partsFallback) < 2 || partsFallback[0] != wantBin || partsFallback[1] != sysbin {
		t.Fatalf("fallback PATH=%q: want %q prepended before %q", getEnv(gotFallback, "PATH"), wantBin, sysbin)
	}
}

func TestDiscoverGoModulesAndBuildTagsInRepo(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	mods, err := discoverGoModules(root)
	if err != nil {
		t.Fatal(err)
	}
	wantMods := []string{".", "bench/alternatives", "bench/r14/host", "bench/seed/esc", "bench/seed/go", "bench/wasm"}
	if !slices.Equal(mods, wantMods) {
		t.Fatalf("discoverGoModules = %v, want %v", mods, wantMods)
	}

	tags, err := discoverModuleBuildTags(root, ".", mods)
	if err != nil {
		t.Fatal(err)
	}
	for _, wantOS := range []string{"darwin", "linux", "windows"} {
		if !slices.Contains(tags.osTags, wantOS) {
			t.Errorf("osTags = %v, missing %q", tags.osTags, wantOS)
		}
	}
	for _, wantCustom := range []string{"gusset_uniffi_engine"} {
		if !slices.Contains(tags.customTags, wantCustom) {
			t.Errorf("customTags = %v, missing %q", tags.customTags, wantCustom)
		}
	}
	// tests/pitfalls/asanflag_on_test.go is `//go:build asan`. That tag is
	// set by `go test -asan`, like race and msan; vetting it with -tags asan
	// built the runtime's asan files without the sanitizer, which fails to
	// type-check on darwin (runtime2.go: constant overflows uintptr).
	for _, toolchainTag := range []string{"asan", "race", "msan"} {
		if slices.Contains(tags.customTags, toolchainTag) {
			t.Errorf("customTags = %v includes the toolchain-set tag %q", tags.customTags, toolchainTag)
		}
	}
	if !slices.Contains(tags.experimentTags, "simd") {
		t.Errorf("experimentTags = %v, missing %q", tags.experimentTags, "simd")
	}
}

// The forbidden-patterns audit greps every tracked .go file, this one's
// source included, so neither a pattern nor its message may spell a pattern
// out whole.
func TestForbiddenPatternsDoNotMatchTheirOwnSource(t *testing.T) {
	src, err := os.ReadFile("lint.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(forbiddenPatterns) == 0 {
		t.Fatal("no forbidden patterns; the audit checks nothing")
	}
	for _, p := range forbiddenPatterns {
		if strings.Contains(string(src), p.pattern) {
			t.Errorf("lint.go contains %q verbatim, so the audit reports its own source", p.pattern)
		}
	}
}

func TestDiscoverStandaloneCargoManifestsInRepo(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	got, err := discoverStandaloneCargoManifests(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Cargo.toml",
		"bench/alternatives/rs/Cargo.toml",
		"bench/r14/engine_a/Cargo.toml",
		"bench/r14/engine_b/Cargo.toml",
		"bench/seed/rs/Cargo.toml",
		"bench/wasm/rs/Cargo.toml",
		"examples/uniffi_bindgen_go/rust/Cargo.toml",
		"fuzz/Cargo.toml",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("discoverStandaloneCargoManifests = %v, want %v", got, want)
	}
}

func TestTestFilteredGoJSONPassesAndRejectsZeroMatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sample\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte("package sample\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	var out, errBuf bytes.Buffer
	code := run([]string{"test-filtered", "--", "go", "test", "-run", "^TestAlpha$", "."}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("matching go test failed (exit %d):\nstdout: %s\nstderr: %s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "1 test(s) passed") {
		t.Errorf("expected pass count in stdout, got:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"test-filtered", "--", "go", "test", "-run", "^TestDoesNotExist$", "."}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("zero-match go test exited 0:\nstdout: %s\nstderr: %s", out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "0 test(s) passed") {
		t.Errorf("expected zero-match diagnostic in stderr, got:\n%s", errBuf.String())
	}
}

func TestTestFilteredGoBinAndEnvPreservation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "hammer.test")
	script := `#!/bin/sh
echo "ENV:$GLIBC_TUNABLES|$ASAN_OPTIONS|$MIRIFLAGS"
if [ "$PASS_ONE" = "1" ]; then
  echo "--- PASS: TestHammer (0.01s)"
fi
echo "PASS"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ASAN_OPTIONS", "detect_leaks=0:halt_on_error=1")
	t.Setenv("MIRIFLAGS", "-Zmiri-disable-isolation")

	var out, errBuf bytes.Buffer
	code := run([]string{
		"test-filtered",
		"-env", "GLIBC_TUNABLES=glibc.malloc.tcache_count=0",
		"-env", "PASS_ONE=1",
		"--", bin, "-test.run", "Hammer",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("matching .test binary failed (exit %d):\nstdout: %s\nstderr: %s", code, out.String(), errBuf.String())
	}
	wantEnv := "ENV:glibc.malloc.tcache_count=0|detect_leaks=0:halt_on_error=1|-Zmiri-disable-isolation"
	if !strings.Contains(out.String(), wantEnv) {
		t.Errorf("child env not preserved; want %q in:\n%s", wantEnv, out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"test-filtered", "-env", "PASS_ONE=0", "--", bin, "-test.run", "Missing"}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("zero-match .test binary exited 0:\nstdout: %s\nstderr: %s", out.String(), errBuf.String())
	}
}

func TestTestFilteredCargoAndMiri(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	dir := t.TempDir()
	cargoShim := filepath.Join(dir, "cargo")
	script := `#!/bin/sh
echo "MIRIFLAGS=$MIRIFLAGS"
if [ "$CARGO_PASSED" = "0" ]; then
  echo "test result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 5 filtered out; finished in 0.00s"
else
  echo "test result: ok. 3 passed; 0 failed; 0 ignored; 0 measured; 2 filtered out; finished in 0.01s"
fi
`
	if err := os.WriteFile(cargoShim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MIRIFLAGS", "-Zmiri-many-seeds=0..32")

	var out, errBuf bytes.Buffer
	code := run([]string{"test-filtered", "-env", "CARGO_PASSED=3", "--", "cargo", "miri", "test", "-p", "gusset", "--lib", "pool::ring"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("matching cargo miri test failed (exit %d):\nstdout: %s\nstderr: %s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "3 test(s) passed") || !strings.Contains(out.String(), "MIRIFLAGS=-Zmiri-many-seeds=0..32") {
		t.Errorf("unexpected output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"test-filtered", "-env", "CARGO_PASSED=0", "--", "cargo", "test", "--locked", "-p", "gusset", "--lib", "no_such_test"}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("zero-match cargo test exited 0:\nstdout: %s\nstderr: %s", out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "0 test(s) passed") {
		t.Errorf("expected zero-match error in stderr, got:\n%s", errBuf.String())
	}
}

func TestInstallPCAtomicPermissionsAndCleanup(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "gusset.pc.in")
	if err := os.WriteFile(tmpl, []byte("libdir=@LIBDIR@\nincludedir=@INCLUDEDIR@\nVersion: @VERSION@\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(dir, "pkgconfig")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(destDir, "gusset.pc")

	// Special characters (|, &, \) must be preserved byte-for-byte.
	libdir := `/opt/a&b|c\d/lib`
	incdir := `/opt/a&b|c\d/include`
	var out, errBuf bytes.Buffer
	code := run([]string{
		"install-pc",
		"-in", tmpl,
		"-out", outPath,
		"-libdir", libdir,
		"-includedir", incdir,
		"-version", "0.0.3",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("install-pc failed (exit %d): %s", code, errBuf.String())
	}

	body, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "libdir=" + libdir + "\nincludedir=" + incdir + "\nVersion: 0.0.3\n"
	if string(body) != want {
		t.Fatalf("gusset.pc content = %q, want %q", string(body), want)
	}
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("gusset.pc mode = %04o, want 0644", info.Mode().Perm())
	}

	// No stray temp files left in destDir.
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "gusset.pc" {
		t.Fatalf("unexpected files in destDir: %v", entries)
	}

	// Failing invocation (missing template) must leave existing gusset.pc intact
	// and leave no temp files behind.
	errBuf.Reset()
	code = run([]string{
		"install-pc",
		"-in", filepath.Join(dir, "missing.pc.in"),
		"-out", outPath,
		"-libdir", "/x/lib",
		"-includedir", "/x/inc",
		"-version", "0.0.4",
	}, &out, &errBuf)
	if code == 0 {
		t.Fatal("missing template exited 0")
	}
	afterBody, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBody) != want {
		t.Fatalf("failed install-pc overwrote existing gusset.pc: %q", string(afterBody))
	}

	// Whitespace in libdir is refused.
	errBuf.Reset()
	code = run([]string{
		"install-pc",
		"-in", tmpl,
		"-out", outPath,
		"-libdir", "/opt/has space/lib",
		"-includedir", "/opt/inc",
		"-version", "0.0.3",
	}, &out, &errBuf)
	if code == 0 || !strings.Contains(errBuf.String(), "whitespace") {
		t.Fatalf("whitespace libdir was not rejected: exit=%d stderr=%q", code, errBuf.String())
	}

	// Verify no temp files remain even when destination is a directory (rename fails).
	badOut := filepath.Join(destDir, "as_dir")
	if err := os.Mkdir(badOut, 0o755); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	code = run([]string{
		"install-pc",
		"-in", tmpl,
		"-out", badOut,
		"-libdir", "/opt/lib",
		"-includedir", "/opt/inc",
		"-version", "0.0.3",
	}, &out, &errBuf)
	if code == 0 {
		t.Fatal("rename over directory exited 0")
	}
	entries, err = os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".gusset.pc.tmp.") {
			t.Errorf("temp file leaked after failed rename: %s", e.Name())
		}
	}
}

// Keep unused imports out; ensure stdlib-only check compiles cleanly.
var (
	_ = exec.Command
	_ = math.IsNaN
)

// cigate lint called directly (not through lint.sh's own `need`) must also
// refuse to report a step whose pinned tool is missing as passed: it is a
// FAIL in the summary, the run exits non-zero, and the reason names the tool.
func TestLintMissingToolIsNeverAPass(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module a\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	versions := filepath.Join(root, "versions.env")
	if err := os.WriteFile(versions, []byte("STATICCHECK_VERSION=v0.8.2\nGOVULNCHECK_VERSION=v1.9.0\nCARGO_DENY_VERSION=0.20.2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An empty GOBIN and a PATH with no Go tools: prependGoBin must not find them.
	t.Setenv("GOBIN", t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin")
	steps := []string{"staticcheck", "govulncheck", "cargo-deny"}
	var stdout, stderr bytes.Buffer
	code := runLint(append([]string{"-root", root, "-versions", versions}, steps...), &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if code == 0 {
		t.Fatalf("cigate lint exited 0 with every pinned tool missing:\n%s", out)
	}
	if strings.Contains(out, "lint: every step passed") {
		t.Errorf("cigate lint claimed every step passed:\n%s", out)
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

// A versions.env that does not pin a tool must not turn the version check off:
// with the pin absent any installed build would otherwise be accepted.
func TestLintUnpinnedToolIsRefused(t *testing.T) {
	root := t.TempDir()
	versions := filepath.Join(root, "versions.env")
	if err := os.WriteFile(versions, []byte("# no pins\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runLint([]string{"-root", root, "-versions", versions, "staticcheck"}, &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if code == 0 || strings.Contains(out, "staticcheck PASS") || !strings.Contains(out, "STATICCHECK_VERSION") {
		t.Fatalf("staticcheck ran without a pin (exit %d):\n%s", code, out)
	}
}

// Every nested module without a shim of its own gets the R4/R5 module scan;
// the root (covered by the shim run) and a module that holds a shim do not.
func TestNestedModulesWithoutShimAreScanned(t *testing.T) {
	mods := []string{".", "bench/r14/host", "bench/seed/esc", "examples/x"}
	exportDirs := []string{"internal/ffi", "examples/x/ffi"}
	got := nestedModulesWithoutShim(mods, exportDirs)
	want := []string{"bench/r14/host", "bench/seed/esc"}
	if !slices.Equal(got, want) {
		t.Fatalf("nestedModulesWithoutShim = %v, want %v", got, want)
	}
	// A planted module that is not listed anywhere is still scanned.
	got = nestedModulesWithoutShim(append(mods, "planted/mod"), exportDirs)
	if !slices.Contains(got, "planted/mod") {
		t.Fatalf("planted module was not scanned: %v", got)
	}
}

// Ported from #177's TestPlantedManifestDriftIsCaught: a manifest added
// anywhere in the tree must be linted without anyone editing a list. cigate
// discovers manifests from git, so the drift check is that a planted
// standalone Cargo.toml and a planted go.mod are found, and a workspace
// member is not linted a second time as if it were standalone.
func TestPlantedManifestsAreDiscovered(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"Cargo.toml":            "[workspace]\nmembers = [\"crates/a\"]\nresolver = \"2\"\n",
		"crates/a/Cargo.toml":   "[package]\nname = \"a\"\nversion = \"0.1.0\"\n",
		"planted/rs/Cargo.toml": "[package]\nname = \"planted\"\nversion = \"0.1.0\"\n[workspace]\n",
		"go.mod":                "module example.com/root\n\ngo 1.27\n",
		"planted/go/go.mod":     "module example.com/planted\n\ngo 1.27\n",
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	cargo, err := discoverStandaloneCargoManifests(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Cargo.toml", "planted/rs/Cargo.toml"}; !slices.Equal(cargo, want) {
		t.Errorf("standalone manifests = %v, want %v", cargo, want)
	}
	mods, err := discoverGoModules(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".", "planted/go"}; !slices.Equal(mods, want) {
		t.Errorf("go modules = %v, want %v", mods, want)
	}
}

// -require-pass (ported from #181): an alternation filter whose second name
// matches nothing still satisfies -min-passed, so each required name must be
// among the passed tests.
func TestTestFilteredRequirePassNamesEachTest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sample\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package sample\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n\nfunc TestBeta(t *testing.T) {}\n"
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	var out, errBuf bytes.Buffer
	code := run([]string{"test-filtered", "-require-pass", "^TestAlpha$", "-require-pass", "^TestBeta$", "--",
		"go", "test", "-run", "^(TestAlpha|TestBeta)$", "."}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("both required tests ran and passed, exit %d:\nstdout: %s\nstderr: %s", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	// TestGamma does not exist: TestAlpha alone satisfies -min-passed 1.
	code = run([]string{"test-filtered", "-require-pass", "^TestAlpha$", "-require-pass", "^TestGamma$", "--",
		"go", "test", "-run", "^(TestAlpha|TestGamma)$", "."}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("a required test that matched nothing exited 0:\nstdout: %s\nstderr: %s", out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), `-require-pass "^TestGamma$"`) {
		t.Errorf("diagnostic does not name the missing pattern:\n%s", errBuf.String())
	}

	errBuf.Reset()
	if code := run([]string{"test-filtered", "-require-pass", "", "--", "go", "test", "."}, &out, &errBuf); code != 2 {
		t.Errorf("an empty -require-pass pattern was accepted (exit %d): %s", code, errBuf.String())
	}
}

func TestCountersCollectPassedNames(t *testing.T) {
	cargo, err := countCargoPassed(strings.NewReader("running 2 tests\ntest pool::ring::a ... ok\ntest pool::ring::b ... ignored\n\ntest result: ok. 1 passed; 0 failed; 1 ignored\n"))
	if err != nil || cargo.count != 1 || !slices.Equal(cargo.names, []string{"pool::ring::a"}) {
		t.Errorf("cargo: got %+v, %v", cargo, err)
	}
	gobin, err := countGoBinPassed(strings.NewReader("=== RUN   TestX\n--- PASS: TestX (0.00s)\n--- FAIL: TestY (0.00s)\n"))
	if err != nil || gobin.count != 1 || !slices.Equal(gobin.names, []string{"TestX"}) {
		t.Errorf("go-bin: got %+v, %v", gobin, err)
	}
}

// Under MIRIFLAGS=-Zmiri-many-seeds=..., parallel Miri interpreter processes
// share stdout and interleave libtest's separate writes ("test result: ", "ok",
// and ". N passed; 0 failed; ... filtered out") across lines or onto the same
// line. countCargoPassed must count every passing seed without counting
// zero-passed or FAILED summaries.
func TestCountCargoPassedHandlesInterleavedMiriManySeeds(t *testing.T) {
	interleaved := strings.Join([]string{
		"test result: oktest result: ",
		"okoktest pool::ring::tests::waiter_is_taken_exactly_once ... . 4 passed; 0 failed; 0 ignored; 0 measured; 102 filtered out. 4 passed; 0 failed; 0 ignored; 0 measured; 102 filtered out; finished in 12.29s; finished in 12.28s",
		"test result: ",
		"ok",
		". 4 passed; 0 failed; 0 ignored; 0 measured; 102 filtered out; finished in 12.47s",
		"test result: ok. 4 passed; 0 failed; 0 ignored; 0 measured; 102 filtered out; finished in 12.55s",
	}, "\n") + "\n"
	got, err := countCargoPassed(strings.NewReader(interleaved))
	if err != nil {
		t.Fatalf("countCargoPassed error: %v", err)
	}
	if got.count != 16 {
		t.Errorf("interleaved 4-seed count = %d, want 16", got.count)
	}

	// Zero-passed interleaved summaries must still yield 0.
	zeroInterleaved := "test result: ok\n. 0 passed; 0 failed; 0 ignored; 0 measured; 106 filtered out; finished in 0.01s\n"
	gotZero, err := countCargoPassed(strings.NewReader(zeroInterleaved))
	if err != nil || gotZero.count != 0 {
		t.Errorf("zero-passed interleaved = %+v, %v; want count 0", gotZero, err)
	}

	// FAILED summaries (even with 0 failed or non-zero failed) must not be counted.
	failed := strings.Join([]string{
		"test result: FAILED. 3 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.10s",
		"test result: FAILED. 3 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.10s",
	}, "\n") + "\n"
	gotFailed, err := countCargoPassed(strings.NewReader(failed))
	if err != nil || gotFailed.count != 0 {
		t.Errorf("FAILED summaries = %+v, %v; want count 0", gotFailed, err)
	}
}

// A scanner that stops on a read error has not seen the rest of the output:
// a pass line after the unreadable one must not be counted as a full run
// (each counter returns the error, and the runners then fail closed).
func TestCountersReportScanErrors(t *testing.T) {
	huge := strings.Repeat("x", 5<<20) // longer than the 4 MiB line buffer
	if _, err := countCargoPassed(strings.NewReader(huge + "\ntest result: ok. 3 passed; 0 failed;\n")); err == nil {
		t.Error("countCargoPassed swallowed a scanner error")
	}
	if _, err := countGoBinPassed(strings.NewReader(huge + "\n--- PASS: TestX (0.00s)\n")); err == nil {
		t.Error("countGoBinPassed swallowed a scanner error")
	}
	if _, err := parseGoTestJSON(strings.NewReader(huge+"\n"), io.Discard); err == nil {
		t.Error("parseGoTestJSON swallowed a scanner error")
	}
}

// End to end: a go-bin runner whose output overflows the scanner fails even
// though the binary exited 0 and printed a PASS line.
func TestTestFilteredFailsClosedOnUnreadableOutput(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	script := filepath.Join(t.TempDir(), "fake.test")
	body := "#!" + sh + "\nhead -c 5242880 /dev/zero | tr '\\0' x\necho\necho '--- PASS: TestX (0.00s)'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := run([]string{"test-filtered", "-kind", "go-bin", "--", script}, &out, &errBuf); code == 0 {
		t.Fatalf("unreadable output was reported as a pass:\n%s", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "pass count not trusted") {
		t.Errorf("diagnostic does not say the count is untrusted:\n%s", errBuf.String())
	}
}

func TestDiscoverCgoShimTagsExtractsCgoDirectiveTags(t *testing.T) {
	dir := t.TempDir()
	src := `package ffi

/*
#cgo CFLAGS: -I${SRCDIR}
#cgo !gusset_pkgconfig LDFLAGS: -L${SRCDIR} -lgusset
#cgo gusset_pkgconfig pkg-config: gusset
#cgo linux,amd64 LDFLAGS: -lm
#cgo noescape gusset_init
*/
import "C"
`
	if err := os.WriteFile(filepath.Join(dir, "ffi.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	hasDefault, tags := discoverCgoShimTags(dir)
	if !hasDefault {
		t.Fatalf("hasDefault = false, want true")
	}
	want := []string{"gusset_pkgconfig"}
	if !slices.Equal(tags, want) {
		t.Fatalf("customTags = %v, want %v", tags, want)
	}
}
