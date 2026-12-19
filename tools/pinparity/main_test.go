package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeGussetFixture(t *testing.T, goMod, rustToml, workflow string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if rustToml != "" {
		if err := os.WriteFile(filepath.Join(dir, "rust-toolchain.toml"), []byte(rustToml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "matrix.yml"), []byte(workflow), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGussetParity_Valid(t *testing.T) {
	dir := makeGussetFixture(
		t,
		"module github.com/bharathvbcr/gusset\n\ngo 1.27\n\ntoolchain go1.27.5\n",
		"[toolchain]\nchannel = \"1.100.0\"\n",
		"          toolchain: '1.100.0'\n          go-version: '1.27.5'\n",
	)
	if probs := checkGussetParity(options{Root: dir}); len(probs) != 0 {
		t.Fatalf("expected no problems, got: %v", probs)
	}
}

func TestGussetParity_DetectsFloatingWorkflowToolchains(t *testing.T) {
	dir := makeGussetFixture(
		t,
		"module github.com/bharathvbcr/gusset\n\ngo 1.27\n\ntoolchain go1.27.5\n",
		"[toolchain]\nchannel = \"1.100.0\"\n",
		"          toolchain: stable\n          go-version: '1.27.x'\n",
	)
	probs := strings.Join(checkGussetParity(options{Root: dir}), "\n")
	if !strings.Contains(probs, "floating go-version") || !strings.Contains(probs, "floating Rust stable") {
		t.Fatalf("expected floating toolchain errors, got: %s", probs)
	}
}

func TestGussetParity_DetectsMissingToolchainDirectiveWhenRequired(t *testing.T) {
	dir := makeGussetFixture(
		t,
		"module github.com/bharathvbcr/gusset\n\ngo 1.27\n",
		"[toolchain]\nchannel = \"1.100.0\"\n",
		"          toolchain: '1.100.0'\n          go-version: '1.27.5'\n",
	)
	probs := strings.Join(checkGussetParity(options{Root: dir}), "\n")
	if !strings.Contains(probs, "missing toolchain directive") {
		t.Fatalf("expected missing toolchain directive, got: %s", probs)
	}
}

func TestGussetParity_DetectsToolchainMismatch(t *testing.T) {
	dir := makeGussetFixture(
		t,
		"module github.com/bharathvbcr/gusset\n\ngo 1.27\n\ntoolchain go1.27.4\n",
		"[toolchain]\nchannel = \"1.100.0\"\n",
		"          toolchain: '1.100.0'\n          go-version: '1.27.5'\n",
	)
	probs := strings.Join(checkGussetParity(options{Root: dir}), "\n")
	if !strings.Contains(probs, "declares toolchain go1.27.4, expected toolchain go1.27.5") {
		t.Fatalf("expected toolchain mismatch error, got: %s", probs)
	}
}

func TestGussetParity_DetectsLagOverflow(t *testing.T) {
	dir := makeGussetFixture(
		t,
		"module github.com/bharathvbcr/gusset\n\ngo 1.27\n\ntoolchain go1.27.5\n",
		"[toolchain]\nchannel = \"1.100.0\"\n",
		"          toolchain: '1.100.0'\n          go-version: '1.27.5'\n",
	)
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"toolchains":{"go":"1.27.5","go_toolchain":"go1.27.5","rust":"1.100.0"},"lag_limits":{"max_commits":50},"upstreams":{"gusset":{"commit":"4bf426aeaa18a3f70908b87f7385835be553bd9a"}}}`), 0o644); err != nil {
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
