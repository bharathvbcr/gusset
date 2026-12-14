package benchfile

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// MinSamples is the fewest samples per variant benchstat needs to compute a
// 95% confidence interval. Any plotted or published dataset below this floor
// is rejected.
const MinSamples = 6

// SemVer is a parsed major.minor.patch toolchain version.
type SemVer struct {
	Major int
	Minor int
	Patch int
	Pre   bool
}

func (v SemVer) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre {
		s += "-pre"
	}
	return s
}

// AtLeast reports whether v meets or exceeds floor.
func (v SemVer) AtLeast(floor SemVer) bool {
	if v.Major != floor.Major {
		return v.Major > floor.Major
	}
	if v.Minor != floor.Minor {
		return v.Minor > floor.Minor
	}
	if v.Patch != floor.Patch {
		return v.Patch > floor.Patch
	}
	if v.Pre && !floor.Pre {
		return false
	}
	return true
}

// ToolchainFloors holds the minimum Go and Rust versions declared by go.mod
// and Cargo.toml.
type ToolchainFloors struct {
	Go      SemVer
	Rust    SemVer
	GoRaw   string
	RustRaw string
}

var (
	goModRe     = regexp.MustCompile(`(?m)^go\s+([0-9]+\.[0-9]+(?:\.[0-9]+)?)\b`)
	cargoRustRe = regexp.MustCompile(`(?m)^rust-version\s*=\s*"([0-9]+\.[0-9]+(?:\.[0-9]+)?)"`)
	goVerRe     = regexp.MustCompile(`go([0-9]+)\.([0-9]+)(?:\.([0-9]+))?(?:-([A-Za-z0-9._-]+))?`)
	rustVerRe   = regexp.MustCompile(`(?:rustc\s+|rust|^)([0-9]+)\.([0-9]+)(?:\.([0-9]+))?(?:-([A-Za-z0-9._-]+))?`)
	fileGoRe    = regexp.MustCompile(`(?:^|[-_])go([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
	fileRustRe  = regexp.MustCompile(`(?:^|[-_])rust([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
)

// ParseGoVersion extracts a Go version from `go version`, `go1.27.2`, or
// `devel go1.28-...`.
func ParseGoVersion(s string) (SemVer, bool) {
	m := goVerRe.FindStringSubmatch(s)
	if m == nil {
		return SemVer{}, false
	}
	return buildSemVer(m[1], m[2], m[3], m[4] != "" || strings.Contains(s, "devel"))
}

// ParseRustVersion extracts a Rust version from `rustc --version` or a
// bare version like `1.100` or `1.101.0-beta.1`.
func ParseRustVersion(s string) (SemVer, bool) {
	m := rustVerRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return SemVer{}, false
	}
	return buildSemVer(m[1], m[2], m[3], m[4] != "")
}

func buildSemVer(majS, minS, patS string, pre bool) (SemVer, bool) {
	maj, err := strconv.Atoi(majS)
	if err != nil {
		return SemVer{}, false
	}
	min, err := strconv.Atoi(minS)
	if err != nil {
		return SemVer{}, false
	}
	pat := 0
	if patS != "" {
		pat, err = strconv.Atoi(patS)
		if err != nil {
			return SemVer{}, false
		}
	}
	return SemVer{Major: maj, Minor: min, Patch: pat, Pre: pre}, true
}

// ReadToolchainFloors reads the Go floor from go.mod and the Rust MSRV floor
// from Cargo.toml.
func ReadToolchainFloors(goModPath, cargoTomlPath string) (ToolchainFloors, error) {
	goBytes, err := os.ReadFile(goModPath)
	if err != nil {
		return ToolchainFloors{}, fmt.Errorf("read %s: %w", goModPath, err)
	}
	gm := goModRe.FindSubmatch(goBytes)
	if gm == nil {
		return ToolchainFloors{}, fmt.Errorf("%s: no `go X.Y` directive found", goModPath)
	}
	goFloor, ok := ParseGoVersion("go" + string(gm[1]))
	if !ok {
		return ToolchainFloors{}, fmt.Errorf("%s: cannot parse go version %q", goModPath, string(gm[1]))
	}

	cargoBytes, err := os.ReadFile(cargoTomlPath)
	if err != nil {
		return ToolchainFloors{}, fmt.Errorf("read %s: %w", cargoTomlPath, err)
	}
	cm := cargoRustRe.FindSubmatch(cargoBytes)
	if cm == nil {
		return ToolchainFloors{}, fmt.Errorf("%s: no `rust-version = \"X.Y\"` field found", cargoTomlPath)
	}
	rustFloor, ok := ParseRustVersion(string(cm[1]))
	if !ok {
		return ToolchainFloors{}, fmt.Errorf("%s: cannot parse rust-version %q", cargoTomlPath, string(cm[1]))
	}

	return ToolchainFloors{
		Go:      goFloor,
		Rust:    rustFloor,
		GoRaw:   string(gm[1]),
		RustRaw: string(cm[1]),
	}, nil
}

// RequireToolchainFloor enforces that the Go and Rust versions recorded in the
// file meet floors (from go.mod and Cargo.toml).
//
// When provenance headers `# gusset-bench-go:` or `# gusset-bench-rust:` (or
// per-variant toolchain headers) are present, they are ALWAYS checked. When
// strict is true, files lacking those headers are also checked by filename and
// rejected if either version is absent or below the floor.
func (f *File) RequireToolchainFloor(floors ToolchainFloors, strict bool) error {
	if f.Env == nil {
		if strict {
			return fmt.Errorf("%s: no provenance header to verify Go >= %s and Rust >= %s", f.Path, floors.GoRaw, floors.RustRaw)
		}
		return nil
	}

	checkGo := func(label, raw string) error {
		v, ok := ParseGoVersion(raw)
		if !ok {
			return fmt.Errorf("%s: unreadable %s Go version %q (floor: Go %s)", f.Path, label, raw, floors.GoRaw)
		}
		if !v.AtLeast(floors.Go) {
			return fmt.Errorf("%s: %s Go version %s (%q) is below go.mod floor %s; re-record on Go %s+",
				f.Path, label, v, raw, floors.GoRaw, floors.GoRaw)
		}
		return nil
	}
	checkRust := func(label, raw string) error {
		v, ok := ParseRustVersion(raw)
		if !ok {
			return fmt.Errorf("%s: unreadable %s Rust version %q (floor: Rust %s)", f.Path, label, raw, floors.RustRaw)
		}
		if !v.AtLeast(floors.Rust) {
			return fmt.Errorf("%s: %s Rust version %s (%q) is below Cargo.toml rust-version floor %s; re-record on Rust %s+",
				f.Path, label, v, raw, floors.RustRaw, floors.RustRaw)
		}
		return nil
	}

	if f.Env.GoVersion != "" {
		if err := checkGo("recorded", f.Env.GoVersion); err != nil {
			return err
		}
	} else if strict {
		base := filepath.Base(f.Path)
		if m := fileGoRe.FindStringSubmatch(base); m != nil {
			if err := checkGo("filename", "go"+m[1]); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("%s: missing `# gusset-bench-go:` provenance header (go.mod floor: Go %s)", f.Path, floors.GoRaw)
		}
	}

	if f.Env.RustVersion != "" {
		if err := checkRust("recorded", f.Env.RustVersion); err != nil {
			return err
		}
	} else if strict {
		base := filepath.Base(f.Path)
		if m := fileRustRe.FindStringSubmatch(base); m != nil {
			if err := checkRust("filename", m[1]); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("%s: missing `# gusset-bench-rust:` provenance header (Cargo.toml floor: Rust %s)", f.Path, floors.RustRaw)
		}
	}

	// Per-variant toolchains (ABBA multi-toolchain recordings) are always checked.
	vnames := make([]string, 0, len(f.Env.VariantGo))
	for name := range f.Env.VariantGo {
		vnames = append(vnames, name)
	}
	sort.Strings(vnames)
	for _, name := range vnames {
		if err := checkGo("variant "+name, f.Env.VariantGo[name]); err != nil {
			return err
		}
	}

	rnames := make([]string, 0, len(f.Env.VariantRust))
	for name := range f.Env.VariantRust {
		rnames = append(rnames, name)
	}
	sort.Strings(rnames)
	for _, name := range rnames {
		if err := checkRust("variant "+name, f.Env.VariantRust[name]); err != nil {
			return err
		}
	}

	return nil
}

// RequireMinSamples rejects any benchmark in f with fewer than minPerVariant
// samples per variant. benchstat cannot quote a 95% confidence interval below 6.
func (f *File) RequireMinSamples(minPerVariant int) error {
	variants := max(f.variantCount(), 1)
	names := make([]string, 0, len(f.ByName))
	for name := range f.ByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		got := len(f.ByName[name]) / variants
		if got < minPerVariant {
			return fmt.Errorf("%s: benchmark %q has %d sample(s) per variant, below the minimum of %d "+
				"(benchstat requires >= %d samples for a 95%% confidence interval); re-record with COUNT >= %d",
				f.Path, name, got, minPerVariant, minPerVariant, minPerVariant)
		}
	}
	return nil
}
