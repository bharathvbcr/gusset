package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckDocProvenanceCatchesDrift(t *testing.T) {
	makeTree := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "bench/results/darwin-arm64-go1.27.2-rust1.99.0.txt"), "# gusset-bench: v1\n")
		writeFile(t, filepath.Join(dir, "bench/results/crossover/scaling-rawcgo-darwin-arm64-go1.27.1-rust1.98.0.txt"), "# gusset-bench: v1\n")
		writeFile(t, filepath.Join(dir, "bench/results/linux-amd64-vm/inline-after.txt"), "goos: linux\n")
		writeFile(t, filepath.Join(dir, "bench/results/linux-amd64-vm/seed-micro.txt"),
			"# gusset-bench: v1\n# gusset-bench-commit: 0123456789abcdef0123456789abcdef01234567\ngoos: linux\n")
		writeFile(t, filepath.Join(dir, "docs/choosing.md"),
			"Darwin: Go 1.27.2, Rust 1.99.0; scaling: Go 1.27.1, Rust 1.98.0.\n")
		writeFile(t, filepath.Join(dir, "docs/benchmarks.md"),
			"Darwin: Go 1.27.2, Rust 1.99.0; scaling: Go 1.27.1, Rust 1.98.0.\n\n"+
				"**No provenance header.** Hand-run: `inline-*` in `bench/results/linux-amd64-vm/`.\n")
		return dir
	}

	t.Run("clean tree passes", func(t *testing.T) {
		dir := makeTree(t)
		if err := checkDocProvenance(dir); err != nil {
			t.Fatalf("clean tree failed: %v", err)
		}
	})

	t.Run("missing toolchain in choosing.md is caught", func(t *testing.T) {
		dir := makeTree(t)
		writeFile(t, filepath.Join(dir, "docs/choosing.md"), "Darwin: Go 1.27.2, Rust 1.99.0 only.\n")
		err := checkDocProvenance(dir)
		if err == nil || !strings.Contains(err.Error(), "Go 1.27.1, Rust 1.98.0") {
			t.Fatalf("expected missing toolchain error, got %v", err)
		}
	})

	t.Run("invalid commit SHA is caught", func(t *testing.T) {
		dir := makeTree(t)
		writeFile(t, filepath.Join(dir, "bench/results/linux-amd64-vm/seed-micro.txt"),
			"# gusset-bench: v1\n# gusset-bench-commit: unknown\ngoos: linux\n")
		err := checkDocProvenance(dir)
		if err == nil || !strings.Contains(err.Error(), "invalid gusset-bench-commit") {
			t.Fatalf("expected invalid commit error, got %v", err)
		}
	})

	t.Run("certified file falsely listed as uncertified is caught", func(t *testing.T) {
		dir := makeTree(t)
		writeFile(t, filepath.Join(dir, "docs/benchmarks.md"),
			"Darwin: Go 1.27.2, Rust 1.99.0; scaling: Go 1.27.1, Rust 1.98.0.\n\n"+
				"**No provenance header.** Hand-run: `inline-*` and `seed-micro` in `bench/results/linux-amd64-vm/`.\n")
		err := checkDocProvenance(dir)
		if err == nil || !strings.Contains(err.Error(), "seed-micro.txt carries a provenance header") {
			t.Fatalf("expected provenance contradiction error, got %v", err)
		}
	})

	t.Run("uncertified file omitted from docs is caught", func(t *testing.T) {
		dir := makeTree(t)
		writeFile(t, filepath.Join(dir, "bench/results/linux-amd64-vm/waitchan-after.txt"), "goos: linux\n")
		err := checkDocProvenance(dir)
		if err == nil || !strings.Contains(err.Error(), "waitchan-after.txt has no provenance header") {
			t.Fatalf("expected omitted uncertified file error, got %v", err)
		}
	})
}
