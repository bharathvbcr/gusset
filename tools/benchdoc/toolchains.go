package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

// toolchainDeltaRow is one benchmark comparison row parsed from
// `benchstat -col variant -format csv`.
type toolchainDeltaRow struct {
	benchmark string
	metric    string
	baseVal   string
	baseCI    string
	candVal   string
	candCI    string
	delta     string
	pValue    string
}

// toolchainTable holds one cross-toolchain comparison summary.
type toolchainTable struct {
	file          string
	baseVariant   string
	candVariant   string
	baseToolchain string
	candToolchain string
	host          string
	uname         string
	samples       string
	rows          []toolchainDeltaRow
}

// syncToolchainDeltas validates every certified ABBA recording under dir and
// regenerates (or checks) dir/README.md with structured benchstat delta tables.
// When dir does not exist or contains no .txt recordings, it is a no-op.
// When regressThresholdPct > 0, any row whose candidate regresses by more than
// regressThresholdPct% with non-overlapping 95% confidence intervals returns
// an error listing every regression.
func syncToolchainDeltas(dir string, floors benchfile.ToolchainFloors, check bool, regressThresholdPct float64) (bool, error) {
	if dir == "" {
		return false, nil
	}
	entries, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return false, nil
	}
	sort.Strings(entries)

	var tables []toolchainTable
	for _, path := range entries {
		f, err := benchfile.Parse(path)
		if err != nil {
			return false, err
		}
		if err := f.RequireProvenance(); err != nil {
			return false, err
		}
		if err := f.RequireToolchainFloor(floors, true); err != nil {
			return false, err
		}
		if err := f.RequireMinSamples(benchfile.MinSamples); err != nil {
			return false, err
		}
		csvOut, err := runBenchstatVariantsCSV(path)
		if err != nil {
			return false, err
		}
		tbl, err := parseBenchstatDeltaCSV(path, f, csvOut)
		if err != nil {
			return false, err
		}
		tables = append(tables, tbl)
	}

	rendered := renderToolchainDeltas(tables)
	docPath := filepath.Join(dir, "README.md")
	stale := false
	existing, err := os.ReadFile(docPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return false, err
		}
		if check {
			fmt.Fprintf(os.Stderr, "benchdoc: %s is missing; run `make docs` and commit the result.\n", docPath)
			stale = true
		} else {
			full := "# Cross-Toolchain Benchmarks\n\n" +
				"<!-- " + toolchainBlockName + ":BEGIN -->\n" +
				rendered +
				"<!-- " + toolchainBlockName + ":END -->\n"
			if err := os.WriteFile(docPath, []byte(full), 0o644); err != nil {
				return false, err
			}
			fmt.Printf("benchdoc: wrote %s from %d toolchain recording(s)\n", docPath, len(tables))
		}
	} else {
		updated, err := docblock.Replace(string(existing), docPath, toolchainBlockName, rendered)
		if err != nil {
			return false, err
		}
		if check {
			if updated != string(existing) {
				fmt.Fprintf(os.Stderr, "benchdoc: %s is out of date with %s/*.txt.\nRun `make docs` and commit the result.\n", docPath, dir)
				stale = true
			} else {
				fmt.Printf("benchdoc: %s matches benchstat over %d toolchain recording(s)\n", docPath, len(tables))
			}
		} else if updated == string(existing) {
			fmt.Printf("benchdoc: %s already current\n", docPath)
		} else {
			if err := os.WriteFile(docPath, []byte(updated), 0o644); err != nil {
				return false, err
			}
			fmt.Printf("benchdoc: regenerated %s from %d toolchain recording(s)\n", docPath, len(tables))
		}
	}

	if regressThresholdPct > 0 {
		if regs := detectToolchainRegressions(tables, regressThresholdPct); len(regs) > 0 {
			return stale, fmt.Errorf("toolchain regressions exceeding %.1f%% with non-overlapping 95%% CI:\n  %s",
				regressThresholdPct, strings.Join(regs, "\n  "))
		}
	}
	return stale, nil
}

// detectToolchainRegressions checks every delta row for a statistically
// significant regression exceeding thresholdPct% whose 95% confidence
// intervals do not overlap.
func detectToolchainRegressions(tables []toolchainTable, thresholdPct float64) []string {
	var regs []string
	for _, t := range tables {
		for _, r := range t.rows {
			pct, ok := parseDeltaPct(r.delta)
			if !ok || pct <= thresholdPct {
				continue
			}
			if !ciNonOverlapping(r.baseVal, r.baseCI, r.candVal, r.candCI, r.pValue) {
				continue
			}
			regs = append(regs, fmt.Sprintf("%s: %s (%s) %s -> %s (%s %s vs %s %s, delta %s %s)",
				filepath.Base(t.file), r.benchmark, r.metric,
				t.baseVariant, t.candVariant,
				r.baseVal, r.baseCI, r.candVal, r.candCI, r.delta, r.pValue))
		}
	}
	return regs
}

func parseDeltaPct(delta string) (float64, bool) {
	s := strings.TrimSpace(delta)
	if s == "" || s == "~" || !strings.HasSuffix(s, "%") {
		return 0, false
	}
	s = strings.TrimSuffix(s, "%")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func parseBenchstatValue(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	// Strip optional unit suffixes (ns, µs, us, ms, s, Ki, Mi, Gi, B).
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "ns"):
		s = strings.TrimSuffix(s, "ns")
		mult = 1e-9
	case strings.HasSuffix(s, "µs"):
		s = strings.TrimSuffix(s, "µs")
		mult = 1e-6
	case strings.HasSuffix(s, "us"):
		s = strings.TrimSuffix(s, "us")
		mult = 1e-6
	case strings.HasSuffix(s, "ms"):
		s = strings.TrimSuffix(s, "ms")
		mult = 1e-3
	case strings.HasSuffix(s, "s"):
		s = strings.TrimSuffix(s, "s")
		mult = 1.0
	case strings.HasSuffix(s, "Gi"):
		s = strings.TrimSuffix(s, "Gi")
		mult = 1024 * 1024 * 1024
	case strings.HasSuffix(s, "Mi"):
		s = strings.TrimSuffix(s, "Mi")
		mult = 1024 * 1024
	case strings.HasSuffix(s, "Ki"):
		s = strings.TrimSuffix(s, "Ki")
		mult = 1024
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
		mult = 1.0
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v * mult, true
}

func parseCIPct(ci string) (float64, bool) {
	s := strings.TrimSpace(ci)
	s = strings.TrimPrefix(s, "±")
	s = strings.TrimPrefix(s, "+/-")
	s = strings.TrimSpace(s)
	if !strings.HasSuffix(s, "%") {
		return 0, false
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "%"))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

// ciNonOverlapping returns true when the candidate's lower 95% CI bound sits
// strictly above the baseline's upper 95% CI bound.
func ciNonOverlapping(baseVal, baseCI, candVal, candCI, pValue string) bool {
	b, okB := parseBenchstatValue(baseVal)
	c, okC := parseBenchstatValue(candVal)
	bCI, okBCI := parseCIPct(baseCI)
	cCI, okCCI := parseCIPct(candCI)
	if okB && okC && okBCI && okCCI {
		baseHi := b * (1 + bCI/100)
		candLo := c * (1 - cCI/100)
		return candLo > baseHi
	}
	// If CI is unparseable (e.g., ∞ on degenerate zero-alloc rows), do not
	// report a non-overlapping CI regression.
	_ = pValue
	return false
}

func runBenchstatVariantsCSV(path string) (string, error) {
	cmd := exec.Command("benchstat", "-col", "variant", "-format", "csv", path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("benchstat -col variant -format csv %s failed: %v\n%s", path, err, stderr.String())
	}
	return stdout.String(), nil
}

// parseBenchstatDeltaCSV parses `benchstat -col variant -format csv` output
// into a structured toolchainTable.
func parseBenchstatDeltaCSV(path string, f *benchfile.File, csvText string) (toolchainTable, error) {
	cr := csv.NewReader(strings.NewReader(csvText))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	records, err := cr.ReadAll()
	if err != nil {
		return toolchainTable{}, fmt.Errorf("%s: parse benchstat csv: %w", path, err)
	}

	tbl := toolchainTable{
		file: path,
	}
	if f != nil && f.Env != nil {
		tbl.host = f.Env.Host
		tbl.uname = f.Env.Uname
		tbl.samples = f.Env.Raw["count"]
	}

	var curMetric string
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		if rec[0] == "" {
			// Header line 1: ",baseName,,candName,,vs base,"
			// Header line 2: ",sec/op,vs base,sec/op,vs base,delta,p" or ",sec/op,CI,sec/op,CI,vs base,p"
			if len(rec) >= 4 && (rec[1] == "sec/op" || rec[1] == "B/op" || rec[1] == "allocs/op") {
				curMetric = rec[1]
				continue
			}
			// Variant name header row: first non-empty after col 0 is base, next is candidate.
			var cols []string
			for _, cell := range rec[1:] {
				c := strings.TrimSpace(cell)
				if c != "" && c != "vs base" {
					cols = append(cols, c)
				}
			}
			if len(cols) >= 2 && tbl.baseVariant == "" {
				tbl.baseVariant = cols[0]
				tbl.candVariant = cols[1]
			}
			curMetric = ""
			continue
		}
		if curMetric == "" {
			continue
		}
		name := strings.TrimSpace(rec[0])
		if name == "geomean" || strings.HasPrefix(name, "goos:") || strings.HasPrefix(name, "goarch:") || strings.HasPrefix(name, "pkg:") || strings.HasPrefix(name, "cpu:") {
			continue
		}
		if len(rec) < 7 {
			continue
		}
		tbl.rows = append(tbl.rows, toolchainDeltaRow{
			benchmark: stripProcs(name),
			metric:    curMetric,
			baseVal:   strings.TrimSpace(rec[1]),
			baseCI:    strings.TrimSpace(rec[2]),
			candVal:   strings.TrimSpace(rec[3]),
			candCI:    strings.TrimSpace(rec[4]),
			delta:     strings.TrimSpace(rec[5]),
			pValue:    strings.TrimSpace(rec[6]),
		})
	}

	if len(tbl.rows) == 0 {
		return toolchainTable{}, fmt.Errorf("%s: benchstat -col variant produced no comparison rows", path)
	}
	if f != nil && f.Env != nil {
		tbl.baseToolchain = describeVariantToolchain(f.Env, tbl.baseVariant)
		tbl.candToolchain = describeVariantToolchain(f.Env, tbl.candVariant)
	}
	return tbl, nil
}

func describeVariantToolchain(env *benchfile.Env, variant string) string {
	var parts []string
	if v := env.VariantGo[variant]; v != "" {
		parts = append(parts, v)
	} else if env.GoVersion != "" {
		parts = append(parts, env.GoVersion)
	}
	if v := env.VariantRust[variant]; v != "" {
		parts = append(parts, v)
	} else if env.RustVersion != "" {
		parts = append(parts, env.RustVersion)
	}
	return strings.Join(parts, " / ")
}

func renderToolchainDeltas(tables []toolchainTable) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchdoc). Do not edit by hand. -->\n\n")
	for i, t := range tables {
		if i > 0 {
			b.WriteString("\n")
		}
		baseLabel := t.baseVariant
		if baseLabel == "" {
			baseLabel = "base"
		}
		candLabel := t.candVariant
		if candLabel == "" {
			candLabel = "candidate"
		}
		b.WriteString(fmt.Sprintf("### %s vs %s (`%s`)\n\n", baseLabel, candLabel, filepath.Base(t.file)))
		b.WriteString(fmt.Sprintf("- **Strongest baseline**: `%s`", baseLabel))
		if t.baseToolchain != "" {
			b.WriteString(fmt.Sprintf(" (%s)", t.baseToolchain))
		}
		b.WriteString("\n")
		b.WriteString(fmt.Sprintf("- **Candidate**: `%s`", candLabel))
		if t.candToolchain != "" {
			b.WriteString(fmt.Sprintf(" (%s)", t.candToolchain))
		}
		b.WriteString("\n")
		scale := "per-op"
		if t.samples != "" {
			scale = fmt.Sprintf("per-op, n=%s rounds per variant (ABBA interleaved)", t.samples)
		}
		if t.uname != "" {
			scale += ", " + t.uname
		}
		b.WriteString(fmt.Sprintf("- **Scale**: %s\n", scale))
		b.WriteString("- **Noise floor**: 95% confidence interval (`± CI`) per variant; `~` indicates no statistically significant delta.\n\n")

		b.WriteString(fmt.Sprintf("| Benchmark | Metric | %s (baseline ± 95%% CI) | %s (candidate ± 95%% CI) | Delta | Significance |\n",
			baseLabel, candLabel))
		b.WriteString("| :--- | :--- | ---: | ---: | ---: | :--- |\n")
		for _, r := range t.rows {
			label := friendly[r.benchmark]
			if label == "" {
				label = r.benchmark
			}
			baseCell := r.baseVal
			if r.baseCI != "" {
				baseCell += " " + r.baseCI
			}
			candCell := r.candVal
			if r.candCI != "" {
				candCell += " " + r.candCI
			}
			b.WriteString(fmt.Sprintf("| **%s** | `%s` | %s | %s | %s | %s |\n",
				label, r.metric, baseCell, candCell, dash(r.delta), dash(r.pValue)))
		}
	}
	return b.String()
}
