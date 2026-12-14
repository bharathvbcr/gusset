package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestParseAndRenderToolchainDeltas(t *testing.T) {
	csvInput := `goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset
,go1.27,,go1.28,,vs base,
,sec/op,CI,sec/op,CI,vs base,p
GussetCallNoop-8,100.0n,± 1%,105.0n,± 2%,+5.00%,(p=0.002 n=6)
GussetCallParallel-8,5.00µ,± 2%,4.90µ,± 2%,~,(p=0.310 n=6)
geomean,707.1n,,717.3n,,+1.44%,
,B/op,CI,B/op,CI,vs base,p
GussetCallNoop-8,0.00,± 0%,0.00,± 0%,~,(p=1.000 n=6)
`
	f := &benchfile.File{
		Env: &benchfile.Env{
			Host:        "bm-linux-01",
			Uname:       "Linux 6.8.0 x86_64",
			GoVersion:   "go1.27.2",
			RustVersion: "rustc 1.100.1",
			VariantGo: map[string]string{
				"go1.27": "go1.27.2",
				"go1.28": "go1.28-devel",
			},
			VariantRust: map[string]string{
				"go1.27": "rustc 1.100.1",
				"go1.28": "rustc 1.100.1",
			},
			Raw: map[string]string{"count": "6"},
		},
	}

	tbl, err := parseBenchstatDeltaCSV("bench/results/toolchains/go-1.27-vs-1.28.txt", f, csvInput)
	if err != nil {
		t.Fatalf("parseBenchstatDeltaCSV: %v", err)
	}
	if tbl.baseVariant != "go1.27" || tbl.candVariant != "go1.28" {
		t.Fatalf("variants = (%q, %q), want (go1.27, go1.28)", tbl.baseVariant, tbl.candVariant)
	}
	if len(tbl.rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(tbl.rows))
	}

	md := renderToolchainDeltas([]toolchainTable{tbl})
	for _, want := range []string{
		"Strongest baseline",
		"`go1.27` (go1.27.2 / rustc 1.100.1)",
		"`go1.28` (go1.28-devel / rustc 1.100.1)",
		"**Scale**:",
		"**Noise floor**:",
		"Gusset Call No-op",
		"`sec/op`",
		"+5.00%",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("rendered markdown missing %q:\n%s", want, md)
		}
	}
}

func TestDetectToolchainRegressions(t *testing.T) {
	tables := []toolchainTable{
		{
			file:        "bench/results/toolchains/go.txt",
			baseVariant: "go1.27",
			candVariant: "go1.28",
			rows: []toolchainDeltaRow{
				// >10% regression with non-overlapping CIs: MUST trigger.
				{
					benchmark: "GussetCallNoop",
					metric:    "sec/op",
					baseVal:   "100ns",
					baseCI:    "± 2%",
					candVal:   "115ns",
					candCI:    "± 2%",
					delta:     "+15.00%",
					pValue:    "(p=0.002 n=6)",
				},
				// >10% delta but overlapping 95% CIs (100*1.10=110 > 112*0.90=100.8): must NOT trigger.
				{
					benchmark: "GussetSubmitWait",
					metric:    "sec/op",
					baseVal:   "100ns",
					baseCI:    "± 10%",
					candVal:   "112ns",
					candCI:    "± 10%",
					delta:     "+12.00%",
					pValue:    "(p=0.040 n=6)",
				},
				// <=10% regression: must NOT trigger.
				{
					benchmark: "GussetCallParallel",
					metric:    "sec/op",
					baseVal:   "100ns",
					baseCI:    "± 1%",
					candVal:   "108ns",
					candCI:    "± 1%",
					delta:     "+8.00%",
					pValue:    "(p=0.002 n=6)",
				},
				// Improvement: must NOT trigger.
				{
					benchmark: "ChannelHop",
					metric:    "sec/op",
					baseVal:   "100ns",
					baseCI:    "± 1%",
					candVal:   "80ns",
					candCI:    "± 1%",
					delta:     "-20.00%",
					pValue:    "(p=0.002 n=6)",
				},
				// Insignificant (~): must NOT trigger.
				{
					benchmark: "GussetBufferLarge",
					metric:    "sec/op",
					baseVal:   "100ns",
					baseCI:    "± 1%",
					candVal:   "120ns",
					candCI:    "± 1%",
					delta:     "~",
					pValue:    "(p=0.200 n=6)",
				},
			},
		},
	}

	regs := detectToolchainRegressions(tables, 10.0)
	if len(regs) != 1 {
		t.Fatalf("got %d regressions %v, want 1", len(regs), regs)
	}
	if !strings.Contains(regs[0], "GussetCallNoop") {
		t.Errorf("unexpected regression entry: %s", regs[0])
	}
}

func makeABBAFixture(t *testing.T, dir, name, goVer, rustVer string, rounds int) string {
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
	b.WriteString("# gusset-bench-variant-base: .\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-base-go: %s\n", goVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-base-rust: %s\n", rustVer))
	b.WriteString("# gusset-bench-variant-cand: .\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-cand-go: %s\n", goVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-variant-cand-rust: %s\n", rustVer))
	for i := 0; i < rounds; i++ {
		b.WriteString("variant: base\n")
		b.WriteString("goos: linux\ngoarch: amd64\npkg: github.com/bharathvbcr/gusset\n")
		b.WriteString(fmt.Sprintf("BenchmarkGussetCallNoop-8\t1000000\t%.1f ns/op\t0 B/op\t0 allocs/op\n", 100.0+float64(i%2)))
		b.WriteString("variant: cand\n")
		b.WriteString("goos: linux\ngoarch: amd64\npkg: github.com/bharathvbcr/gusset\n")
		b.WriteString(fmt.Sprintf("BenchmarkGussetCallNoop-8\t1000000\t%.1f ns/op\t0 B/op\t0 allocs/op\n", 101.0+float64(i%2)))
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSyncToolchainDeltasRejectsFewSamplesAndOldToolchain(t *testing.T) {
	floors := benchfile.ToolchainFloors{
		Go:      benchfile.SemVer{Major: 1, Minor: 27},
		GoRaw:   "1.27",
		Rust:    benchfile.SemVer{Major: 1, Minor: 100},
		RustRaw: "1.100",
	}

	t.Run("rejects fewer than 6 samples", func(t *testing.T) {
		dir := t.TempDir()
		makeABBAFixture(t, dir, "few.txt", "go1.27.2", "rustc 1.100.1", 5)
		_, err := syncToolchainDeltas(dir, floors, false, 0)
		if err == nil || !strings.Contains(err.Error(), "below the minimum of 6") {
			t.Fatalf("expected <6 sample rejection, got: %v", err)
		}
	})

	t.Run("rejects below-floor Rust toolchain", func(t *testing.T) {
		dir := t.TempDir()
		makeABBAFixture(t, dir, "oldrust.txt", "go1.27.2", "rustc 1.99.0", 6)
		_, err := syncToolchainDeltas(dir, floors, false, 0)
		if err == nil || !strings.Contains(err.Error(), "below Cargo.toml rust-version floor") {
			t.Fatalf("expected Rust floor rejection, got: %v", err)
		}
	})

	t.Run("rejects below-floor Go toolchain", func(t *testing.T) {
		dir := t.TempDir()
		makeABBAFixture(t, dir, "oldgo.txt", "go1.26.9", "rustc 1.100.1", 6)
		_, err := syncToolchainDeltas(dir, floors, false, 0)
		if err == nil || !strings.Contains(err.Error(), "below go.mod floor") {
			t.Fatalf("expected Go floor rejection, got: %v", err)
		}
	})
}
