package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validWorkflow = "env:\n  RUST_NIGHTLY: nightly-2026-12-18\njobs:\n" +
	"          toolchain: '1.100.1'\n          go-version: '1.27.5'\n" +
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
		"matrix.yml: go-version 1.27.x, expected 1.27.5",
		"matrix.yml: Rust toolchain stable, expected 1.100.1",
		"musl.yml: Rust toolchain stable, expected 1.100.1",
		"musl.yml: Rust toolchain stable, expected 1.100.1 (RUSTUP_TOOLCHAIN)",
	} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing %q in:\n%s", want, probs)
		}
	}
	if n := strings.Count(probs, "musl.yml: Rust toolchain stable"); n != 3 {
		t.Errorf("musl.yml: %d stable findings, want 3 (rustup-init, cargo +, RUSTUP_TOOLCHAIN):\n%s", n, probs)
	}
}

// The workflow check is an allow list: any spelling it does not recognise
// fails, so a new way to float is refused rather than missed. Each value here
// passed the deny-list version of this tool.
func TestGussetParity_UnlistedToolchainSpellingsAreRefused(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"bare beta", "          toolchain: beta\n", "Rust toolchain beta,"},
		{"bare nightly", "          toolchain: nightly\n", "Rust toolchain nightly,"},
		{"matrix expression", "          toolchain: ${{ matrix.channel }}\n", "Rust toolchain ${{ matrix.channel }},"},
		{"undefined env", "          toolchain: ${{ env.RUST_NIGHTLY }}\n", "Rust toolchain ${{ env.RUST_NIGHTLY }},"},
		{"unknown env", "env:\n  RUST_X: 1.100.1\njobs:\n          toolchain: ${{ env.RUST_X }}\n", "Rust toolchain ${{ env.RUST_X }},"},
		{"undated nightly env", "env:\n  RUST_NIGHTLY: nightly\n", "RUST_NIGHTLY is \"nightly\", which is not a dated toolchain"},
		{"undated beta env", "env:\n  RUST_BETA: beta\n", "RUST_BETA is \"beta\", which is not a dated toolchain"},
		{"two-part go", "          go-version: '1.27'\n", "go-version 1.27, expected 1.27.5"},
		{"caret go", "          go-version: ^1.27\n", "go-version ^1.27, expected 1.27.5"},
		{"go expression", "          go-version: ${{ matrix.go }}\n", "go-version ${{ matrix.go }}, expected 1.27.5"},
		{"stable go alias", "          go-version: stable\n", "go-version stable, expected 1.27.5"},
		{"go release candidate", "          go-version: '1.28.0-rc.1'\n", "go-version 1.28.0-rc.1, expected 1.27.5"},
		{"rustup default", "          rustup default stable\n", "Rust toolchain stable,"},
		{"rustup-init from a variable", "          /tmp/rustup-init -y --default-toolchain \"$RUST_CHANNEL\"\n", "Rust toolchain $RUST_CHANNEL,"},
		{"GOTOOLCHAIN auto", "          GOTOOLCHAIN=auto go build\n", "GOTOOLCHAIN auto, expected local or go1.27.5"},
		{"unlisted two-part rust", "          toolchain: '1.98'\n", "Rust toolchain 1.98,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := baseFixture()
			files[".github/workflows/extra.yml"] = tc.body
			if probs := problemsFor(t, files); !strings.Contains(probs, tc.want) {
				t.Errorf("missing %q in:\n%s", tc.want, probs)
			}
		})
	}
}

func TestGussetParity_LeadingEdgeWorkflowScopedAllowances(t *testing.T) {
	files := baseFixture()
	files[".github/workflows/leading-edge.yml"] = "jobs:\n" +
		"  go-rc:\n" +
		"          toolchain: '1.100.1'\n" +
		"          go-version: '1.28.0-rc.1'\n" +
		"  rust-leading-edge:\n" +
		"          toolchain: ${{ matrix.channel }}\n" +
		"          go-version: '1.27.5'\n" +
		"  rust-leading-edge-musl:\n" +
		"          /tmp/rustup-init -y --default-toolchain \"$RUST_CHANNEL\" --profile minimal\n"
	if probs := problemsFor(t, files); probs != "" {
		t.Fatalf("expected leading-edge.yml scoped channels to pass, got:\n%s", probs)
	}

	files[".github/workflows/leading-edge.yml"] += "          toolchain: stable\n          go-version: '1.27.x'\n"
	probs := problemsFor(t, files)
	for _, want := range []string{
		"leading-edge.yml: Rust toolchain stable, expected 1.100.1",
		"leading-edge.yml: go-version 1.27.x, expected 1.27.5",
	} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing %q in:\n%s", want, probs)
		}
	}
}

func TestGussetParity_DatedChannelsPass(t *testing.T) {
	files := baseFixture()
	files[".github/workflows/nightly.yml"] = "env:\n  RUST_NIGHTLY: nightly-2026-12-18\n  RUST_BETA: beta-2026-12-18\njobs:\n" +
		"          toolchain: ${{ env.RUST_NIGHTLY }}\n" +
		"          toolchain: ${{ env.RUST_BETA }}\n" +
		"          /tmp/rustup-init -y --default-toolchain \"$RUST_NIGHTLY\" --profile minimal\n" +
		"          /tmp/rustup-init -y --default-toolchain \"$RUST_BETA\" --profile minimal\n" +
		"          RUSTFLAGS=-Zsanitizer=address cargo +${{ env.RUST_NIGHTLY }} build\n" +
		"          go-version: '1.27.5'\n" +
		"          GOTOOLCHAIN: local\n          rustup toolchain install \"$RUST_NIGHTLY\" --profile minimal\n"
	if probs := problemsFor(t, files); probs != "" {
		t.Fatalf("expected no problems, got:\n%s", probs)
	}
}

// A listing that does not return the exempt module either missed nested
// modules or the module moved; neither may pass.
func TestGussetParity_MissingExemptModuleFails(t *testing.T) {
	files := baseFixture()
	delete(files, "bench/seed/esc/go.mod")
	if probs := problemsFor(t, files); !strings.Contains(probs, "bench/seed/esc/go.mod: exempt module not found") {
		t.Errorf("a missing exempt module passed:\n%s", probs)
	}
}

func TestGussetParity_WorkflowsThatNameNoToolchainFail(t *testing.T) {
	files := baseFixture()
	files[".github/workflows/matrix.yml"] = "name: x\non: push\n"
	if probs := problemsFor(t, files); !strings.Contains(probs, "names no Go or Rust toolchain anywhere") {
		t.Errorf("workflows with nothing to check passed:\n%s", probs)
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

func TestGussetParity_ReusableWorkflowDatedNightlyInput(t *testing.T) {
	reusable := "name: Miri\non:\n  workflow_call:\n    inputs:\n      rust_nightly:\n        required: true\n        type: string\njobs:\n  miri:\n    env:\n      RUST_NIGHTLY: ${{ inputs.rust_nightly }}\n    steps:\n      - uses: dtolnay/rust-toolchain@e2a55d2ffb04f378e9626c28d38b36d230d1e12f\n        with:\n          toolchain: ${{ env.RUST_NIGHTLY }}\n"

	t.Run("valid caller passes dated nightly", func(t *testing.T) {
		files := baseFixture()
		files[".github/workflows/miri-reusable.yml"] = reusable
		files[".github/workflows/caller.yml"] = "jobs:\n  miri:\n    uses: ./.github/workflows/miri-reusable.yml\n    with:\n      rust_nightly: nightly-2026-12-18\n"
		if probs := problemsFor(t, files); probs != "" {
			t.Fatalf("expected no problems, got:\n%s", probs)
		}
	})

	t.Run("caller passes floating nightly", func(t *testing.T) {
		files := baseFixture()
		files[".github/workflows/miri-reusable.yml"] = reusable
		files[".github/workflows/caller.yml"] = "jobs:\n  miri:\n    uses: ./.github/workflows/miri-reusable.yml\n    with:\n      rust_nightly: nightly\n"
		if probs := problemsFor(t, files); !strings.Contains(probs, `passes rust_nightly="nightly"`) {
			t.Fatalf("expected floating caller input failure, got:\n%s", probs)
		}
	})

	t.Run("caller omits rust_nightly input", func(t *testing.T) {
		files := baseFixture()
		files[".github/workflows/miri-reusable.yml"] = reusable
		files[".github/workflows/caller.yml"] = "jobs:\n  miri:\n    uses: ./.github/workflows/miri-reusable.yml\n    with:\n      timeout_minutes: 30\n"
		if probs := problemsFor(t, files); !strings.Contains(probs, `passes rust_nightly=""`) {
			t.Fatalf("expected missing caller input failure, got:\n%s", probs)
		}
	})

	t.Run("no caller calls reusable workflow", func(t *testing.T) {
		files := baseFixture()
		files[".github/workflows/miri-reusable.yml"] = reusable
		if probs := problemsFor(t, files); !strings.Contains(probs, "no workflow calls ./.github/workflows/miri-reusable.yml") {
			t.Fatalf("expected missing caller failure, got:\n%s", probs)
		}
	})

	t.Run("non-reusable workflow uses inputs.rust_nightly", func(t *testing.T) {
		files := baseFixture()
		files[".github/workflows/bad.yml"] = "on: push\njobs:\n  miri:\n    env:\n      RUST_NIGHTLY: ${{ inputs.rust_nightly }}\n    steps:\n      - with:\n          toolchain: ${{ env.RUST_NIGHTLY }}\n"
		if probs := problemsFor(t, files); !strings.Contains(probs, "workflow has no workflow_call trigger") {
			t.Fatalf("expected non-reusable trigger failure, got:\n%s", probs)
		}
	})
}
