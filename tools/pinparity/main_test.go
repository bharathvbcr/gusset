package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validWorkflow = "          toolchain: '1.100.1'\n          go-version: '1.27.5'\n" +
	"          toolchain: '1.100'\n          toolchain: '1.97'\n          toolchain: ${{ env.RUST_NIGHTLY }}\n" +
	"          /tmp/rustup-init -y --default-toolchain 1.100.1 --profile minimal\n"

// makeFixture writes files (path -> body) under a fresh directory. It is not a
// git checkout, so goModules walks the tree.
func makeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func baseFixture() map[string]string {
	return map[string]string{
		"go.mod":                       "module github.com/bharathvbcr/gusset\n\ngo 1.27.5\n",
		"bench/seed/esc/go.mod":        "module esc\n\ngo 1.24\n",
		"bench/r14/host/go.mod":        "module host\n\ngo 1.27.5\n",
		".github/workflows/matrix.yml": validWorkflow,
	}
}

func problemsFor(t *testing.T, files map[string]string) string {
	t.Helper()
	return strings.Join(checkGussetParity(options{Root: makeFixture(t, files)}), "\n")
}

func TestGussetParity_Valid(t *testing.T) {
	if probs := problemsFor(t, baseFixture()); probs != "" {
		t.Fatalf("expected no problems, got:\n%s", probs)
	}
}

// The repository itself must pass: the gate is not red on the commit that
// adds it.
func TestGussetParity_RepositoryPasses(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if probs := checkGussetParity(options{Root: root}); len(probs) != 0 {
		t.Fatalf("repository fails its own pin parity:\n%s", strings.Join(probs, "\n"))
	}
}

// bench/seed/esc stays at go 1.24 (Fable item 0, owner decision 9): the
// exemption is by name, holds that exact line, and covers no other module.
func TestGussetParity_SeedEscExemptionIsByNameOnly(t *testing.T) {
	files := baseFixture()
	files["bench/r14/host/go.mod"] = "module host\n\ngo 1.24\n"
	probs := problemsFor(t, files)
	if !strings.Contains(probs, "bench/r14/host/go.mod: declares go 1.24, expected go 1.27.5") {
		t.Errorf("another module at go 1.24 passed:\n%s", probs)
	}
	if strings.Contains(probs, "bench/seed/esc") {
		t.Errorf("the exempt module was reported:\n%s", probs)
	}

	files = baseFixture()
	files["bench/seed/esc/go.mod"] = "module esc\n\ngo 1.27.5\n"
	if probs := problemsFor(t, files); !strings.Contains(probs, "exempt only at go 1.24") {
		t.Errorf("moving the exempt module was not caught:\n%s", probs)
	}
}

func TestGussetParity_DetectsFloatingWorkflowToolchains(t *testing.T) {
	files := baseFixture()
	files[".github/workflows/matrix.yml"] = "          toolchain: stable\n          go-version: '1.27.x'\n"
	files[".github/workflows/musl.yml"] = "          /tmp/rustup-init -y --default-toolchain stable --profile minimal\n          cargo +stable build --locked\n          RUSTUP_TOOLCHAIN=stable cargo build\n"
	probs := problemsFor(t, files)
	for _, want := range []string{
		"matrix.yml: contains floating go-version",
		"matrix.yml: contains floating Rust stable",
		"musl.yml: contains floating Rust stable",
	} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing %q in:\n%s", want, probs)
		}
	}
}

func TestGussetParity_DetectsWrongExactVersions(t *testing.T) {
	files := baseFixture()
	files[".github/workflows/matrix.yml"] = "          toolchain: '1.99.1'\n          go-version: '1.27.4'\n" +
		"          /tmp/rustup-init -y --default-toolchain 1.99.0 --profile minimal\n          cargo +1.98.0 build\n          RUSTUP_TOOLCHAIN=1.97.0 cargo build\n" +
		"          toolchain: 1.100.0\n"
	probs := problemsFor(t, files)
	if strings.Contains(probs, "1.100.0") {
		t.Errorf("the floor's first release was refused:\n%s", probs)
	}
	for _, want := range []string{"go-version 1.27.4, expected 1.27.5", "Rust toolchain 1.99.1, expected 1.100.1", "Rust toolchain 1.99.0, expected 1.100.1", "Rust toolchain 1.98.0, expected 1.100.1", "Rust toolchain 1.97.0, expected 1.100.1"} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing %q in:\n%s", want, probs)
		}
	}
}

func TestGussetParity_RustToolchainFileIsOptionalButChecked(t *testing.T) {
	files := baseFixture()
	files["rust-toolchain.toml"] = "[toolchain]\nchannel = \"1.100.0\"\n"
	if probs := problemsFor(t, files); !strings.Contains(probs, `rust-toolchain.toml: channel is "1.100.0", expected "1.100.1"`) {
		t.Errorf("a wrong rust-toolchain.toml passed:\n%s", probs)
	}
}

func TestGussetParity_NoWorkflowsIsNotAPass(t *testing.T) {
	files := baseFixture()
	delete(files, ".github/workflows/matrix.yml")
	if probs := problemsFor(t, files); probs == "" {
		t.Fatal("a tree with no workflows passed")
	}
}

func TestGussetParity_DetectsMissingToolchainDirectiveWhenRequired(t *testing.T) {
	files := baseFixture()
	files["go.mod"] = "module github.com/bharathvbcr/gusset\n\ngo 1.27.0\n"
	files["bench/r14/host/go.mod"] = "module host\n\ngo 1.27.0\n"
	dir := makeFixture(t, files)
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"toolchains":{"go":"1.27.0","go_toolchain":"go1.27.5","rust":"1.100.1"},"lag_limits":{"max_commits":50}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	probs := strings.Join(checkGussetParity(options{Root: dir, ManifestPath: manifestPath}), "\n")
	if !strings.Contains(probs, "missing toolchain directive") {
		t.Fatalf("expected missing toolchain directive, got: %s", probs)
	}
}

func TestGussetParity_UnreadableManifestIsAFailure(t *testing.T) {
	dir := makeFixture(t, baseFixture())
	probs := strings.Join(checkGussetParity(options{Root: dir, ManifestPath: filepath.Join(dir, "absent.json")}), "\n")
	if !strings.Contains(probs, "cannot read manifest") {
		t.Fatalf("a named manifest that does not exist passed: %s", probs)
	}
}

func TestGussetParity_DetectsLagOverflow(t *testing.T) {
	dir := makeFixture(t, baseFixture())
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"toolchains":{"go":"1.27.5","go_toolchain":"go1.27.5","rust":"1.100.1"},"lag_limits":{"max_commits":50},"upstreams":{"gusset":{"commit":"4bf426aeaa18a3f70908b87f7385835be553bd9a"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	probs := strings.Join(checkGussetParity(options{
		Root:         dir,
		ManifestPath: manifestPath,
		LagOverrides: map[string]int{"gusset": 65},
	}), "\n")
	if !strings.Contains(probs, "lags HEAD by 65 commits (limit: 50)") {
		t.Fatalf("expected lag overflow error, got: %s", probs)
	}
}
