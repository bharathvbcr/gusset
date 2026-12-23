package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// highSpreadPct is the (max - min) / median percentage threshold above which a
// benchmark cell is flagged as high-variance in generated tables.
//
// Normal run-to-run jitter on an idle host is ~1–15%. Outlier spikes such as
// BenchmarkCrossoverSerial/Gusset/1000it-697ns (2050 ns to 20023 ns, 828.4%
// spread) or 100000it-71us (94.2% spread) are well above 50%.
const highSpreadPct = 50.0

// sampleStats summarizes one metric across a benchmark's repetitions.
type sampleStats struct {
	min, med, max float64
	count         int
}

// spreadPct returns (max - min) / median * 100, or 0 when median <= 0.
func (s sampleStats) spreadPct() float64 {
	if s.med <= 0 || s.count <= 1 {
		return 0
	}
	return (s.max - s.min) / s.med * 100
}

// isHighSpread reports whether the sample range is large enough relative to
// the median to warrant an explicit outlier warning.
func (s sampleStats) isHighSpread() bool {
	return s.count > 1 && s.spreadPct() >= highSpreadPct
}

// computeStats extracts min, median, max, and sample count for unit.
func computeStats(samples []benchfile.Sample, unit string) (sampleStats, bool) {
	var vs []float64
	for _, s := range samples {
		if v, ok := s[unit]; ok {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return sampleStats{}, false
	}
	slices.Sort(vs)
	n := len(vs)
	var med float64
	if n%2 == 1 {
		med = vs[n/2]
	} else {
		med = (vs[n/2-1] + vs[n/2]) / 2
	}
	return sampleStats{
		min:   vs[0],
		med:   med,
		max:   vs[n-1],
		count: n,
	}, true
}

func mustStats(m map[string][]benchfile.Sample, name, unit string) sampleStats {
	s, ok := m[name]
	if !ok {
		fatal(fmt.Errorf("benchmark %q not present in the committed results; "+
			"run `make bench-crossover` and `make bench-scaling`", name))
	}
	st, ok := computeStats(s, unit)
	if !ok {
		fatal(fmt.Errorf("benchmark %q has no %q metric", name, unit))
	}
	return st
}

func statsByIters(m map[string][]benchfile.Sample, prefix string, iters int, unit string) (string, sampleStats) {
	name := findByIters(m, prefix, iters)
	if name == "" {
		fatal(fmt.Errorf("no benchmark under %q for %d iterations in the committed results; "+
			"run `make bench-crossover`", prefix, iters))
	}
	return name, mustStats(m, name, unit)
}

// fmtDurSpread renders a duration median alongside its min–max sample range,
// flagging high-variance cells with a warning marker and spread percentage.
func fmtDurSpread(s sampleStats) string {
	if s.count <= 1 {
		return fmtDur(s.med)
	}
	cell := fmt.Sprintf("%s (%s–%s)", fmtDur(s.med), fmtDur(s.min), fmtDur(s.max))
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// fmtIntSpread renders an integer metric median alongside its min–max range.
func fmtIntSpread(s sampleStats) string {
	if s.count <= 1 {
		return fmt.Sprintf("%.0f", s.med)
	}
	cell := fmt.Sprintf("%.0f (%.0f–%.0f)", s.med, s.min, s.max)
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// fmtMiBSpread renders a MiB metric median alongside its min–max range.
func fmtMiBSpread(s sampleStats) string {
	if s.count <= 1 {
		return fmt.Sprintf("%.1f MiB", s.med)
	}
	cell := fmt.Sprintf("%.1f MiB (%.1f–%.1f)", s.med, s.min, s.max)
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// fmtDurCISpread renders a duration median with its 95% confidence interval
// ("± N%"), min–max sample spread, and high-variance warning marker.
func fmtDurCISpread(s sampleStats, sum statSummary) string {
	base := fmtWithCI(fmtDur(s.med), sum)
	if s.count <= 1 {
		return base
	}
	cell := fmt.Sprintf("%s (%s–%s)", base, fmtDur(s.min), fmtDur(s.max))
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// fmtIntCISpread renders an integer metric median with its 95% CI, min–max
// range, and high-variance warning marker.
func fmtIntCISpread(s sampleStats, sum statSummary) string {
	base := fmtWithCI(fmt.Sprintf("%.0f", s.med), sum)
	if s.count <= 1 {
		return base
	}
	cell := fmt.Sprintf("%s (%.0f–%.0f)", base, s.min, s.max)
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// fmtMiBCISpread renders a MiB metric median with its 95% CI, min–max range,
// and high-variance warning marker.
func fmtMiBCISpread(s sampleStats, sum statSummary) string {
	base := fmtWithCI(fmt.Sprintf("%.1f MiB", s.med), sum)
	if s.count <= 1 {
		return base
	}
	cell := fmt.Sprintf("%s (%.1f–%.1f)", base, s.min, s.max)
	if s.isHighSpread() {
		return fmt.Sprintf("%s ⚠ %.1f%%", cell, s.spreadPct())
	}
	return cell
}

// highSpreadNote describes one flagged high-variance benchmark for table notes.
type highSpreadNote struct {
	name  string
	stats sampleStats
}

// renderHighSpreadNote renders a Markdown callout listing every benchmark cell
// whose (max - min) / median spread reached or exceeded highSpreadPct.
func renderHighSpreadNote(flagged []highSpreadNote) string {
	if len(flagged) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n> **High-variance rows** (`⚠` marks `(max − min) / median ≥ %.0f%%`):\n", highSpreadPct))
	for _, f := range flagged {
		b.WriteString(fmt.Sprintf("> - `%s`: median %s, range %s–%s (**%.1f%%** spread across %d samples)\n",
			f.name, fmtDur(f.stats.med), fmtDur(f.stats.min), fmtDur(f.stats.max), f.stats.spreadPct(), f.stats.count))
	}
	return b.String()
}
