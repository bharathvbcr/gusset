package benchfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadToolchainFloorsFromRepo(t *testing.T) {
	floors, err := ReadToolchainFloors("../../../go.mod", "../../../Cargo.toml")
	if err != nil {
		t.Fatalf("ReadToolchainFloors: %v", err)
	}
	if floors.Go.Major != 1 || floors.Go.Minor < 27 {
		t.Errorf("unexpected Go floor %s from go.mod", floors.Go)
	}
	if floors.Rust.Major != 1 || floors.Rust.Minor < 100 {
		t.Errorf("unexpected Rust floor %s from Cargo.toml", floors.Rust)
	}
}

func TestParseToolchainVersions(t *testing.T) {
	for _, tc := range []struct {
		in     string
		want   SemVer
		isRust bool
		wantOK bool
	}{
		{"go version go1.27.4 linux/amd64", SemVer{1, 27, 4, false}, false, true},
		{"go version devel go1.28-abc123 linux/amd64", SemVer{1, 28, 0, true}, false, true},
		{"go1.27", SemVer{1, 27, 0, false}, false, true},
		{"unknown", SemVer{}, false, false},
		{"rustc 1.100.1 (20ddd0171 2026-11-25)", SemVer{1, 100, 1, false}, true, true},
		{"rustc 1.101.0-beta.1 (abcd 2026-12-01)", SemVer{1, 101, 0, true}, true, true},
		{"rustc 1.102.0-nightly (abcd 2026-12-01)", SemVer{1, 102, 0, true}, true, true},
		{"1.100", SemVer{1, 100, 0, false}, true, true},
		{"unknown", SemVer{}, true, false},
	} {
		var got SemVer
		var ok bool
		if tc.isRust {
			got, ok = ParseRustVersion(tc.in)
		} else {
			got, ok = ParseGoVersion(tc.in)
		}
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("parse(%q, rust=%v) = (%+v, %v), want (%+v, %v)", tc.in, tc.isRust, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestRequireToolchainFloor(t *testing.T) {
	floors := ToolchainFloors{
		Go:      SemVer{1, 27, 0, false},
		Rust:    SemVer{1, 100, 0, false},
		GoRaw:   "1.27",
		RustRaw: "1.100",
	}

	makeFile := func(t *testing.T, name, extraHeader string) *File {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		body := goodHeader + extraHeader + cleanTransport
		if err := writeFile(p, body); err != nil {
			t.Fatal(err)
		}
		f, err := Parse(p)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// Headers meeting floors pass in both default and strict modes.
	okFile := makeFile(t, "ok.txt",
		"# gusset-bench-go: go version go1.27.4 linux/amd64\n"+
			"# gusset-bench-rust: rustc 1.100.1 (20ddd0171 2026-11-25)\n")
	if err := okFile.RequireToolchainFloor(floors, false); err != nil {
		t.Fatalf("valid headers rejected (default): %v", err)
	}
	if err := okFile.RequireToolchainFloor(floors, true); err != nil {
		t.Fatalf("valid headers rejected (strict): %v", err)
	}

	// Rust below Cargo.toml floor is rejected even in default mode when header is present.
	oldRust := makeFile(t, "old.txt",
		"# gusset-bench-go: go version go1.27.4 linux/amd64\n"+
			"# gusset-bench-rust: rustc 1.99.0 (old)\n")
	if err := oldRust.RequireToolchainFloor(floors, false); err == nil || !strings.Contains(err.Error(), "below Cargo.toml") {
		t.Errorf("pre-1.100 Rust header was not rejected: %v", err)
	}

	// Go below go.mod floor is rejected even in default mode when header is present.
	oldGo := makeFile(t, "oldgo.txt",
		"# gusset-bench-go: go version go1.26.9 linux/amd64\n"+
			"# gusset-bench-rust: rustc 1.100.1 (ok)\n")
	if err := oldGo.RequireToolchainFloor(floors, false); err == nil || !strings.Contains(err.Error(), "below go.mod") {
		t.Errorf("pre-1.27 Go header was not rejected: %v", err)
	}

	// Legacy file with no toolchain headers: allowed in default mode, rejected in strict mode.
	legacy := makeFile(t, "darwin-arm64-go1.27.2-rust1.99.0.txt", "")
	if err := legacy.RequireToolchainFloor(floors, false); err != nil {
		t.Errorf("legacy file without headers rejected in non-strict mode: %v", err)
	}
	if err := legacy.RequireToolchainFloor(floors, true); err == nil || !strings.Contains(err.Error(), "below Cargo.toml") {
		t.Errorf("legacy pre-1.100 file was not rejected in strict mode: %v", err)
	}

	// Variant headers do not inflate variantCount in RequireProvenance, and are floor-checked.
	variantBody := `# gusset-bench: v1
# gusset-bench-recorded: 2026-12-14T12:00:00Z
# gusset-bench-host: baremetal
# gusset-bench-go: go version go1.27.4 linux/amd64
# gusset-bench-rust: rustc 1.100.1 (20ddd0171 2026-11-25)
# gusset-bench-count: 2
# gusset-bench-variant-go127: abc1234, 0 tracked path(s) modified, /tmp/a
# gusset-bench-variant-go127-go: go version go1.27.4 linux/amd64
# gusset-bench-variant-go127-rust: rustc 1.100.1 (20ddd0171 2026-11-25)
# gusset-bench-variant-gotip: abc1234, 0 tracked path(s) modified, /tmp/b
# gusset-bench-variant-gotip-go: go version devel go1.28-abc123 linux/amd64
# gusset-bench-variant-gotip-rust: rustc 1.101.0-beta.1 (2026-12-01)
# gusset-bench-cpu-idle-before: 90.0
# gusset-bench-cpu-idle-after: 89.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
variant: go127
BenchmarkGussetCallNoop-18 1000 1000 ns/op
BenchmarkGussetCallNoop-18 1000 1010 ns/op
variant: gotip
BenchmarkGussetCallNoop-18 1000 950 ns/op
BenchmarkGussetCallNoop-18 1000 960 ns/op
`
	vf, err := Parse(writeTemp(t, variantBody))
	if err != nil {
		t.Fatalf("Parse variant file: %v", err)
	}
	if err := vf.RequireProvenance(); err != nil {
		t.Fatalf("RequireProvenance on variant file with -go/-rust subkeys failed: %v", err)
	}
	if err := vf.RequireToolchainFloor(floors, true); err != nil {
		t.Fatalf("RequireToolchainFloor on valid variant file failed: %v", err)
	}
}

func TestRequireMinSamples(t *testing.T) {
	f, err := Parse(writeTemp(t, goodHeader+cleanTransport))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RequireMinSamples(2); err != nil {
		t.Fatalf("2 samples rejected when min=2: %v", err)
	}
	if err := f.RequireMinSamples(MinSamples); err == nil || !strings.Contains(err.Error(), "below the minimum of 6") {
		t.Errorf("2 samples accepted when min=6: %v", err)
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}
