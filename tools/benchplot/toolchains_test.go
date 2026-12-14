package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func writeToolchainFixture(t *testing.T, dir, name, goVer, rustVer string, rounds int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("# gusset-bench-recorded: 2026-12-14T12:00:00Z\n")
	b.WriteString("# gusset-bench-commit: 0123456789abcdef\n")
	b.WriteString("# gusset-bench-dirty: no\n")
	b.WriteString("# gusset-bench-host: bm-linux-01\n")
	b.WriteString("# gusset-bench-uname: Linux 6.8.0 x86_64\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-go: %s\n", goVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-rust: %s\n", rustVer))
	b.WriteString("# gusset-bench-exclusive: yes\n")
	b.WriteString("# gusset-bench-cpu-idle-before: 99\n")
	b.WriteString("# gusset-bench-cpu-idle-after: 99\n")
	b.WriteString("# gusset-bench-min-idle: 60\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-count: %d\n", rounds))
	b.WriteString("# gusset-bench-order: abba\n")
	b.WriteString("# gusset-bench-variant-go127: .\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-go127-go: %s\n", goVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-go127-rust: %s\n", rustVer))
	b.WriteString("# gusset-bench-variant-go128: .\n")
	b.WriteString("# gusset-bench-variant-go128-go: go1.28-devel\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-go128-rust: %s\n", rustVer))
	for i := 0; i < rounds; i++ {
		b.WriteString("variant: go127\n")
		b.WriteString(fmt.Sprintf("BenchmarkGussetCallNoop-8\t1000000\t%.1f ns/op\t0 B/op\t0 allocs/op\n", 100.0+float64(i%2)))
		b.WriteString("variant: go128\n")
		b.WriteString(fmt.Sprintf("BenchmarkGussetCallNoop-8\t1000000\t%.1f ns/op\t0 B/op\t0 allocs/op\n", 112.0+float64(i%2)))
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestValidateToolchainDir(t *testing.T) {
	floors := benchfile.ToolchainFloors{
		Go:      benchfile.SemVer{Major: 1, Minor: 27},
		GoRaw:   "1.27",
		Rust:    benchfile.SemVer{Major: 1, Minor: 100},
		RustRaw: "1.100",
	}

	t.Run("accepts certified recording with 6+ samples and renders table", func(t *testing.T) {
		dir := t.TempDir()
		writeToolchainFixture(t, dir, "go.txt", "go1.27.2", "rustc 1.100.1", 6)
		res, err := validateToolchainDir(dir, floors)
		if err != nil {
			t.Fatalf("validateToolchainDir: %v", err)
		}
		rows := res["go.txt"]
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		if rows[0].nBase != 6 || rows[0].nCand != 6 {
			t.Fatalf("samples = %d/%d, want 6/6", rows[0].nBase, rows[0].nCand)
		}
		md := renderToolchainPlotTable("go127", "go128", rows)
		if !strings.Contains(md, "BenchmarkGussetCallNoop") || !strings.Contains(md, "n=6/6") {
			t.Errorf("unexpected table:\n%s", md)
		}
	})

	t.Run("rejects fewer than 6 samples", func(t *testing.T) {
		dir := t.TempDir()
		writeToolchainFixture(t, dir, "few.txt", "go1.27.2", "rustc 1.100.1", 5)
		_, err := validateToolchainDir(dir, floors)
		if err == nil || !strings.Contains(err.Error(), "below the minimum of 6") {
			t.Fatalf("expected <6 sample rejection, got: %v", err)
		}
	})

	t.Run("rejects below-floor Rust version", func(t *testing.T) {
		dir := t.TempDir()
		writeToolchainFixture(t, dir, "oldrust.txt", "go1.27.2", "rustc 1.99.0", 6)
		_, err := validateToolchainDir(dir, floors)
		if err == nil || !strings.Contains(err.Error(), "below Cargo.toml rust-version floor") {
			t.Fatalf("expected Rust floor rejection, got: %v", err)
		}
	})

	t.Run("rejects below-floor Go version", func(t *testing.T) {
		dir := t.TempDir()
		writeToolchainFixture(t, dir, "oldgo.txt", "go1.26.4", "rustc 1.100.1", 6)
		_, err := validateToolchainDir(dir, floors)
		if err == nil || !strings.Contains(err.Error(), "below go.mod floor") {
			t.Fatalf("expected Go floor rejection, got: %v", err)
		}
	})
}
