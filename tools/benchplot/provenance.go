package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

// fileProvenance is the machine, toolchain, and recording metadata for one
// committed results file.
type fileProvenance struct {
	File        string
	Host        string
	CPU         string
	Goos        string
	Goarch      string
	GoVersion   string
	RustVersion string
	Recorded    string // YYYY-MM-DD when ISO timestamp is present
}

var (
	goVerRe   = regexp.MustCompile(`(?:^|-)go([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
	rustVerRe = regexp.MustCompile(`(?:^|-)rust([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
)

// extractProvenance reads host, platform, toolchain, and recording date from a
// parsed benchfile.File. Toolchain versions come from `# gusset-bench-go` /
// `# gusset-bench-rust` headers when present, falling back to the filename
// convention (`-go<ver>-rust<ver>`).
func extractProvenance(f *benchfile.File) fileProvenance {
	p := fileProvenance{
		File:   filepath.Base(f.Path),
		Goos:   f.Goos,
		Goarch: f.Goarch,
		CPU:    f.CPU,
	}
	if f.Env != nil {
		p.Host = f.Env.Host
		p.Recorded = recordedDate(f.Env.Raw["recorded"])
		if v := f.Env.Raw["go"]; v != "" {
			p.GoVersion = strings.TrimPrefix(v, "go")
		}
		if v := f.Env.Raw["rust"]; v != "" {
			p.RustVersion = strings.TrimPrefix(v, "rust")
		}
	}
	base := strings.TrimSuffix(p.File, filepath.Ext(p.File))
	if p.GoVersion == "" {
		if m := goVerRe.FindStringSubmatch(base); m != nil {
			p.GoVersion = m[1]
		}
	}
	if p.RustVersion == "" {
		if m := rustVerRe.FindStringSubmatch(base); m != nil {
			p.RustVersion = m[1]
		}
	}
	return p
}

func recordedDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 10 && raw[4] == '-' && raw[7] == '-' {
		return raw[:10]
	}
	return raw
}

func (p fileProvenance) platform() string {
	if p.Goos != "" && p.Goarch != "" {
		return p.Goos + "/" + p.Goarch
	}
	return ""
}

func (p fileProvenance) toolchain() string {
	var parts []string
	if p.GoVersion != "" {
		parts = append(parts, "Go "+p.GoVersion)
	}
	if p.RustVersion != "" {
		parts = append(parts, "Rust "+p.RustVersion)
	}
	return strings.Join(parts, ", ")
}

// formatCaption renders a Markdown provenance line for one or more files that
// share a table (e.g. scaling-rawcgo and scaling-gusset).
func formatCaption(ps ...fileProvenance) string {
	if len(ps) == 0 {
		return ""
	}
	first := ps[0]
	files := make([]string, len(ps))
	for i, p := range ps {
		files[i] = "`" + p.File + "`"
	}

	var details []string
	var hostParts []string
	if first.Host != "" {
		hostParts = append(hostParts, fmt.Sprintf("host `%s`", first.Host))
	}
	var hw []string
	if first.CPU != "" {
		hw = append(hw, first.CPU)
	}
	if plat := first.platform(); plat != "" {
		hw = append(hw, plat)
	}
	if len(hw) > 0 {
		if len(hostParts) > 0 {
			hostParts[len(hostParts)-1] += " (" + strings.Join(hw, ", ") + ")"
		} else {
			hostParts = append(hostParts, strings.Join(hw, ", "))
		}
	}
	if len(hostParts) > 0 {
		details = append(details, strings.Join(hostParts, ", "))
	}
	if tc := first.toolchain(); tc != "" {
		details = append(details, tc)
	}
	if first.Recorded != "" {
		details = append(details, "recorded "+first.Recorded)
	}
	return fmt.Sprintf("*Provenance: %s — %s.*\n", strings.Join(files, " + "), strings.Join(details, ", "))
}

// checkPairProvenance refuses to combine two files into a single table when
// they were recorded on different platforms or toolchains.
func checkPairProvenance(a, b *benchfile.File) error {
	pa, pb := extractProvenance(a), extractProvenance(b)
	if pa.platform() != pb.platform() {
		return fmt.Errorf("cannot combine %s (%s) and %s (%s) in one table: platform mismatch",
			pa.File, pa.platform(), pb.File, pb.platform())
	}
	if pa.GoVersion != pb.GoVersion || pa.RustVersion != pb.RustVersion {
		return fmt.Errorf("cannot combine %s (%s) and %s (%s) in one table: toolchain mismatch",
			pa.File, pa.toolchain(), pb.File, pb.toolchain())
	}
	return nil
}

// checkMixedToolchainHeader refuses a document whose introductory prose claims
// one toolchain for all tables when the transport and scaling datasets come
// from different toolchains.
//
// Specifically, when transport and scaling differ in Go or Rust version:
//  1. The generated block must carry distinct provenance captions for both.
//  2. The prose outside the generated block must not mention the transport
//     toolchain version without also acknowledging the scaling toolchain
//     version (or deferring to per-table provenance captions).
func checkMixedToolchainHeader(doc string, transport, scaling *benchfile.File) error {
	pt, ps := extractProvenance(transport), extractProvenance(scaling)
	if pt.GoVersion == "" || ps.GoVersion == "" {
		return fmt.Errorf("missing Go version provenance: transport=%q (%s), scaling=%q (%s)",
			pt.GoVersion, pt.File, ps.GoVersion, ps.File)
	}
	if pt.RustVersion == "" || ps.RustVersion == "" {
		return fmt.Errorf("missing Rust version provenance: transport=%q (%s), scaling=%q (%s)",
			pt.RustVersion, pt.File, ps.RustVersion, ps.File)
	}
	if pt.GoVersion == ps.GoVersion && pt.RustVersion == ps.RustVersion {
		return nil
	}

	begin, _ := docblock.Markers(docBlockName)
	header := doc
	if idx := strings.Index(doc, begin); idx >= 0 {
		header = doc[:idx]
	}

	mentionsTransportGo := strings.Contains(header, "Go "+pt.GoVersion) || strings.Contains(header, "Go\n"+pt.GoVersion)
	mentionsScalingGo := strings.Contains(header, "Go "+ps.GoVersion) || strings.Contains(header, "Go\n"+ps.GoVersion)
	if mentionsTransportGo && !mentionsScalingGo {
		return fmt.Errorf("mixed-toolchain datasets (%s has %s, %s has %s) share an unannotated header in %s "+
			"that mentions Go %s without Go %s; annotate each dataset's toolchain or remove the single-toolchain header",
			pt.File, pt.toolchain(), ps.File, ps.toolchain(), docPath, pt.GoVersion, ps.GoVersion)
	}

	mentionsTransportRust := strings.Contains(header, "Rust "+pt.RustVersion) || strings.Contains(header, "Rust\n"+pt.RustVersion)
	mentionsScalingRust := strings.Contains(header, "Rust "+ps.RustVersion) || strings.Contains(header, "Rust\n"+ps.RustVersion)
	if mentionsTransportRust && !mentionsScalingRust {
		return fmt.Errorf("mixed-toolchain datasets (%s has %s, %s has %s) share an unannotated header in %s "+
			"that mentions Rust %s without Rust %s; annotate each dataset's toolchain or remove the single-toolchain header",
			pt.File, pt.toolchain(), ps.File, ps.toolchain(), docPath, pt.RustVersion, ps.RustVersion)
	}
	return nil
}
