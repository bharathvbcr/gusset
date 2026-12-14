package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	toolchainFileRe = regexp.MustCompile(`-go([0-9]+\.[0-9]+\.[0-9]+)-rust([0-9]+\.[0-9]+\.[0-9]+)\.txt$`)
	commitSHARe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// checkDocProvenance verifies that:
//  1. Every Go/Rust toolchain pair encoded in committed darwin/arm64 result
//     filenames is accurately cited in docs/choosing.md and docs/benchmarks.md.
//  2. Every certified file under bench/results/linux-amd64-vm/ that declares
//     `# gusset-bench-commit:` carries a valid 40-hex-character commit SHA.
//  3. The "No provenance header." list in docs/benchmarks.md agrees with the
//     actual provenance state of every .txt file in bench/results/linux-amd64-vm/.
func checkDocProvenance(root string) error {
	var problems []string

	// 1. Toolchain version parity between committed darwin files and docs.
	pairs, err := discoverDarwinToolchains(root)
	if err != nil {
		return err
	}
	for _, docRel := range []string{"docs/choosing.md", "docs/benchmarks.md"} {
		data, err := os.ReadFile(filepath.Join(root, docRel))
		if err != nil {
			return err
		}
		text := normalizeWhitespace(string(data))
		for _, pair := range pairs {
			want := fmt.Sprintf("Go %s, Rust %s", pair[0], pair[1])
			if !strings.Contains(text, want) {
				problems = append(problems, fmt.Sprintf("%s does not cite committed darwin toolchain %q", docRel, want))
			}
		}
	}

	// 2 & 3. Linux VM provenance parity + commit SHA validation.
	vmDir := filepath.Join(root, vmResultsDir)
	entries, err := os.ReadDir(vmDir)
	if err != nil {
		return err
	}
	benchDocRaw, err := os.ReadFile(filepath.Join(root, "docs/benchmarks.md"))
	if err != nil {
		return err
	}
	noProvSection := extractNoProvenanceParagraph(string(benchDocRaw))
	if noProvSection == "" {
		problems = append(problems, "docs/benchmarks.md is missing the `**No provenance header.**` section")
	}

	var certifiedNames, uncertifiedNames []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		path := filepath.Join(vmDir, e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		hasProv, commitVal := scanProvenanceHeader(string(raw))
		if hasProv {
			certifiedNames = append(certifiedNames, e.Name())
			if commitVal != "" && !commitSHARe.MatchString(commitVal) {
				problems = append(problems, fmt.Sprintf("%s has invalid gusset-bench-commit %q (want 40-char lowercase hex SHA)", filepath.Join(vmResultsDir, e.Name()), commitVal))
			}
		} else {
			uncertifiedNames = append(uncertifiedNames, e.Name())
		}
	}

	if noProvSection != "" {
		patterns := extractBacktickTokens(noProvSection)
		for _, name := range uncertifiedNames {
			if !matchesAnyDocPattern(name, patterns) {
				problems = append(problems, fmt.Sprintf("%s has no provenance header on disk but is not listed under `**No provenance header.**` in docs/benchmarks.md", filepath.Join(vmResultsDir, name)))
			}
		}
		for _, name := range certifiedNames {
			if matchesAnyDocPattern(name, patterns) {
				problems = append(problems, fmt.Sprintf("%s carries a provenance header on disk but is still listed under `**No provenance header.**` in docs/benchmarks.md", filepath.Join(vmResultsDir, name)))
			}
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("provenance/toolchain doc check failed:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

func discoverDarwinToolchains(root string) ([][2]string, error) {
	globs := []string{
		filepath.Join(root, darwinResultsDir, "darwin-*.txt"),
		filepath.Join(root, resultsDir, "*-darwin-*.txt"),
	}
	seen := map[[2]string]bool{}
	for _, g := range globs {
		hits, err := filepath.Glob(g)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			m := toolchainFileRe.FindStringSubmatch(filepath.Base(h))
			if m != nil {
				seen[[2]string{m[1], m[2]}] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no darwin toolchain versions found in committed results under %s or %s", darwinResultsDir, resultsDir)
	}
	out := make([][2]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out, nil
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func scanProvenanceHeader(content string) (hasProv bool, commit string) {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "# gusset-bench:") {
			hasProv = true
		}
		if v, ok := strings.CutPrefix(line, "# gusset-bench-commit:"); ok {
			commit = strings.TrimSpace(v)
		}
	}
	return hasProv, commit
}

func extractNoProvenanceParagraph(doc string) string {
	const marker = "**No provenance header.**"
	idx := strings.Index(doc, marker)
	if idx < 0 {
		return ""
	}
	rest := doc[idx:]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		return rest[:end]
	}
	return rest
}

var backtickRe = regexp.MustCompile("`([^`\n]+)`")

func extractBacktickTokens(s string) []string {
	var out []string
	for _, m := range backtickRe.FindAllStringSubmatch(s, -1) {
		tok := strings.TrimSpace(m[1])
		// Skip directory paths like bench/results/linux-amd64-vm/.
		if strings.Contains(tok, "/") {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func matchesAnyDocPattern(filename string, patterns []string) bool {
	base := strings.TrimSuffix(filename, ".txt")
	for _, p := range patterns {
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(filename, strings.TrimSuffix(p, "*")) {
				return true
			}
		} else if base == p || filename == p {
			return true
		}
	}
	return false
}
