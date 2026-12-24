package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func writeBenchFixture(t *testing.T, dir, name, content string) *benchfile.File {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := benchfile.Parse(path)
	if err != nil {
		t.Fatalf("Parse(%s): %v", name, err)
	}
	return f
}

func TestExtractProvenanceAndFormatCaption(t *testing.T) {
	dir := t.TempDir()
	f := writeBenchFixture(t, dir, "transport-darwin-arm64-go1.27.2-rust1.99.0.txt", `# gusset-bench: v1
# gusset-bench-recorded: 2026-10-10T17:15:51Z
# gusset-bench-host: Bharaths-MacBook-Pro.local
# gusset-bench-uname: Darwin 27.0.0 arm64
# gusset-bench-count: 1
# gusset-bench-cpu-idle-before: 80.0
# gusset-bench-cpu-idle-after: 80.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: darwin
goarch: arm64
cpu: Apple M5 Pro
BenchmarkCrossoverSerial/RawCgo/noop-18	1000	16.0 ns/op
`)
	p := extractProvenance(f)
	if p.Host != "Bharaths-MacBook-Pro.local" || p.CPU != "Apple M5 Pro" ||
		p.Goos != "darwin" || p.Goarch != "arm64" ||
		p.GoVersion != "1.27.2" || p.RustVersion != "1.99.0" || p.Recorded != "2026-10-10" {
		t.Fatalf("unexpected provenance: %+v", p)
	}

	caption := formatCaption(p)
	for _, want := range []string{
		"`transport-darwin-arm64-go1.27.2-rust1.99.0.txt`",
		"host `Bharaths-MacBook-Pro.local`",
		"Apple M5 Pro, darwin/arm64",
		"Go 1.27.2, Rust 1.99.0",
		"recorded 2026-10-10",
	} {
		if !strings.Contains(caption, want) {
			t.Errorf("caption %q missing %q", caption, want)
		}
	}
}

func TestCheckPairProvenanceRejectsMismatch(t *testing.T) {
	dir := t.TempDir()
	body := `# gusset-bench: v1
# gusset-bench-recorded: 2026-09-21T03:05:46Z
# gusset-bench-host: Mac.lan
# gusset-bench-count: 1
# gusset-bench-cpu-idle-before: 80.0
# gusset-bench-cpu-idle-after: 80.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: darwin
goarch: arm64
BenchmarkThreadScaling/RawCgo/conc32-18	3	15000000 ns/op
`
	f1 := writeBenchFixture(t, dir, "scaling-rawcgo-darwin-arm64-go1.27.1-rust1.98.0.txt", body)
	f2 := writeBenchFixture(t, dir, "scaling-gusset-darwin-arm64-go1.27.1-rust1.98.0.txt", body)
	fMismatch := writeBenchFixture(t, dir, "scaling-gusset-darwin-arm64-go1.27.2-rust1.99.0.txt", body)

	if err := checkPairProvenance(f1, f2); err != nil {
		t.Fatalf("matching pair rejected: %v", err)
	}
	err := checkPairProvenance(f1, fMismatch)
	if err == nil || !strings.Contains(err.Error(), "toolchain mismatch") {
		t.Fatalf("mismatched pair error = %v, want toolchain mismatch", err)
	}
}

func TestCheckMixedToolchainHeader(t *testing.T) {
	dir := t.TempDir()
	base := `# gusset-bench: v1
# gusset-bench-recorded: 2026-10-10T17:15:51Z
# gusset-bench-host: host
# gusset-bench-count: 1
# gusset-bench-cpu-idle-before: 80.0
# gusset-bench-cpu-idle-after: 80.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: darwin
goarch: arm64
BenchmarkCrossoverSerial/RawCgo/noop-18	1000	16.0 ns/op
`
	transport := writeBenchFixture(t, dir, "transport-darwin-arm64-go1.27.2-rust1.99.0.txt", base)
	scalingOld := writeBenchFixture(t, dir, "scaling-rawcgo-darwin-arm64-go1.27.1-rust1.98.0.txt", base)
	scalingSame := writeBenchFixture(t, dir, "scaling-rawcgo-darwin-arm64-go1.27.2-rust1.99.0.txt", base)

	unannotatedDoc := `The numbers come from one machine — Go 1.27.2, Rust 1.99.0.
<!-- BENCHPLOT:BEGIN -->
<!-- BENCHPLOT:END -->
`
	if err := checkMixedToolchainHeader(unannotatedDoc, transport, scalingOld); err == nil {
		t.Fatal("mixed-toolchain datasets under a single Go 1.27.2 header were accepted")
	}

	annotatedDoc := `Crossover was recorded on Go 1.27.2 / Rust 1.99.0 and scaling on Go 1.27.1 / Rust 1.98.0.
<!-- BENCHPLOT:BEGIN -->
<!-- BENCHPLOT:END -->
`
	if err := checkMixedToolchainHeader(annotatedDoc, transport, scalingOld); err != nil {
		t.Fatalf("properly annotated mixed-toolchain header rejected: %v", err)
	}

	if err := checkMixedToolchainHeader(unannotatedDoc, transport, scalingSame); err != nil {
		t.Fatalf("matching toolchains under single header rejected: %v", err)
	}
}
