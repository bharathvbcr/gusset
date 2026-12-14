package main

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// toolchainPlotRow summarizes one benchmark's baseline vs candidate median and
// IQR-based spread directly from a certified ABBA recording.
type toolchainPlotRow struct {
	benchmark string
	baseMed   float64
	baseIQR   float64
	candMed   float64
	candIQR   float64
	deltaPct  float64
	nBase     int
	nCand     int
}

// validateToolchainDir checks every certified ABBA recording under dir against
// provenance, go.mod/Cargo.toml toolchain floors, and the >= 6 samples floor.
// It returns parsed delta tables suitable for rendering or plotting.
func validateToolchainDir(dir string, floors benchfile.ToolchainFloors) (map[string][]toolchainPlotRow, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	sort.Strings(entries)

	out := make(map[string][]toolchainPlotRow, len(entries))
	for _, path := range entries {
		f, err := benchfile.Parse(path)
		if err != nil {
			return nil, err
		}
		if err := f.RequireProvenance(); err != nil {
			return nil, err
		}
		if err := f.RequireToolchainFloor(floors, true); err != nil {
			return nil, err
		}
		if err := f.RequireMinSamples(benchfile.MinSamples); err != nil {
			return nil, err
		}
		rows, err := summarizeToolchainFile(path, f)
		if err != nil {
			return nil, err
		}
		out[filepath.Base(path)] = rows
	}
	return out, nil
}

// summarizeToolchainFile computes per-benchmark median and relative delta
// between the first two variants recorded in f.
func summarizeToolchainFile(path string, f *benchfile.File) ([]toolchainPlotRow, error) {
	// Discover variants in file order.
	var variants []string
	seen := make(map[string]bool)
	byVarBench := make(map[string]map[string][]float64)
	benchOrder := make([]string, 0)
	benchSeen := make(map[string]bool)

	for _, b := range f.Rows {
		v := b.Variant
		if v == "" {
			continue
		}
		if !seen[v] {
			seen[v] = true
			variants = append(variants, v)
		}
		ns, ok := b.Sample["ns/op"]
		if !ok {
			continue
		}
		name := b.Name
		if !benchSeen[name] {
			benchSeen[name] = true
			benchOrder = append(benchOrder, name)
		}
		if byVarBench[v] == nil {
			byVarBench[v] = make(map[string][]float64)
		}
		byVarBench[v][name] = append(byVarBench[v][name], ns)
	}
	if len(variants) < 2 {
		return nil, fmt.Errorf("%s: expected at least 2 ABBA variants, found %d", path, len(variants))
	}
	baseVar, candVar := variants[0], variants[1]
	var rows []toolchainPlotRow
	for _, name := range benchOrder {
		bs := byVarBench[baseVar][name]
		cs := byVarBench[candVar][name]
		if len(bs) < benchfile.MinSamples || len(cs) < benchfile.MinSamples {
			return nil, fmt.Errorf("%s: %s has %d/%d samples for %s/%s; need at least %d",
				path, name, len(bs), len(cs), baseVar, candVar, benchfile.MinSamples)
		}
		bMed, bIQR := medianAndIQR(bs)
		cMed, cIQR := medianAndIQR(cs)
		delta := 0.0
		if bMed > 0 {
			delta = (cMed - bMed) / bMed * 100
		}
		rows = append(rows, toolchainPlotRow{
			benchmark: name,
			baseMed:   bMed,
			baseIQR:   bIQR,
			candMed:   cMed,
			candIQR:   cIQR,
			deltaPct:  delta,
			nBase:     len(bs),
			nCand:     len(cs),
		})
	}
	return rows, nil
}

func medianAndIQR(vals []float64) (med, iqr float64) {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	n := len(cp)
	if n == 0 {
		return 0, 0
	}
	if n%2 == 1 {
		med = cp[n/2]
	} else {
		med = (cp[n/2-1] + cp[n/2]) / 2
	}
	q1 := cp[n/4]
	q3 := cp[(3*n)/4]
	return med, math.Abs(q3 - q1)
}

// renderToolchainPlotTable renders a Markdown cross-toolchain delta table from
// summarized plot rows.
func renderToolchainPlotTable(baseVar, candVar string, rows []toolchainPlotRow) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("| Benchmark | %s median (IQR) | %s median (IQR) | Delta | Samples |\n", baseVar, candVar))
	b.WriteString("| :--- | ---: | ---: | ---: | ---: |\n")
	for _, r := range rows {
		b.WriteString(fmt.Sprintf("| `%s` | %s (± %s) | %s (± %s) | %+.2f%% | n=%d/%d |\n",
			r.benchmark, fmtDur(r.baseMed), fmtDur(r.baseIQR), fmtDur(r.candMed), fmtDur(r.candIQR),
			r.deltaPct, r.nBase, r.nCand))
	}
	return b.String()
}
