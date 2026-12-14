package main

import (
	"fmt"
	"math"
	"sort"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// sampleStats summarizes dispersion and a nonparametric 95% confidence interval
// for the median of a benchmark metric.
type sampleStats struct {
	N      int
	Min    float64
	Q1     float64
	Median float64
	Q3     float64
	Max    float64
	IQR    float64
	CILo   float64
	CIHi   float64
	HasCI  bool
}

// summarize extracts unit from samples and computes median, quartiles, IQR,
// min, max, and (when N >= 6) the exact nonparametric 95% confidence interval
// for the median.
func summarize(samples []benchfile.Sample, unit string) (sampleStats, bool) {
	var vs []float64
	for _, s := range samples {
		if v, ok := s[unit]; ok {
			vs = append(vs, v)
		}
	}
	return summarizeValues(vs)
}

// summarizeValues computes sampleStats over a slice of float64 observations
// without mutating the caller's slice.
func summarizeValues(values []float64) (sampleStats, bool) {
	if len(values) == 0 {
		return sampleStats{}, false
	}
	vs := make([]float64, len(values))
	copy(vs, values)
	sort.Float64s(vs)

	n := len(vs)
	med := sortedMedian(vs)
	q1, q3 := sortedQuartiles(vs)
	ciLo, ciHi, hasCI := medianCI95(vs)

	return sampleStats{
		N:      n,
		Min:    vs[0],
		Q1:     q1,
		Median: med,
		Q3:     q3,
		Max:    vs[n-1],
		IQR:    q3 - q1,
		CILo:   ciLo,
		CIHi:   ciHi,
		HasCI:  hasCI,
	}, true
}

func sortedMedian(vs []float64) float64 {
	n := len(vs)
	if n%2 == 1 {
		return vs[n/2]
	}
	return (vs[n/2-1] + vs[n/2]) / 2
}

// sortedQuartiles computes Q1 and Q3 as the medians of the lower and upper
// halves (excluding the middle observation when n is odd). For n == 1 both
// quartiles equal the lone observation.
func sortedQuartiles(vs []float64) (q1, q3 float64) {
	n := len(vs)
	if n == 1 {
		return vs[0], vs[0]
	}
	lo := vs[:n/2]
	hi := vs[(n+1)/2:]
	return sortedMedian(lo), sortedMedian(hi)
}

// medianCI95 computes the exact distribution-free 95% confidence interval for
// the median from order statistics of a sorted sample, using Binomial(n, 0.5).
//
// For n < 6, even [min, max] has coverage 1 - 2/2^n < 95% (e.g. 93.75% at n=5),
// matching benchstat's refusal to report a 95% CI below 6 samples.
// For n == 6, [vs[0], vs[5]] has 96.875% coverage.
// For n == 10, [vs[1], vs[8]] has 97.85% coverage.
func medianCI95(vs []float64) (lo, hi float64, ok bool) {
	n := len(vs)
	if n < 6 {
		return 0, 0, false
	}
	const alpha = 0.05
	// Find the largest 0-based order index k < n/2 such that the two-sided tail
	// probability 2 * sum_{j=0}^{k} C(n, j) / 2^n <= alpha.
	best := -1
	cdf := 0.0
	for j := 0; j < n/2; j++ {
		cdf += binomPMFHalf(n, j)
		if 2*cdf <= alpha+1e-12 {
			best = j
		} else {
			break
		}
	}
	if best < 0 {
		return 0, 0, false
	}
	return vs[best], vs[n-1-best], true
}

// binomPMFHalf returns P(X = k) for X ~ Binomial(n, 0.5), computed in log space
// so it stays accurate without overflow for any sample size.
func binomPMFHalf(n, k int) float64 {
	lnN, _ := math.Lgamma(float64(n + 1))
	lnK, _ := math.Lgamma(float64(k + 1))
	lnNK, _ := math.Lgamma(float64(n - k + 1))
	return math.Exp(lnN - lnK - lnNK - float64(n)*math.Ln2)
}

// whiskerBounds returns the dispersion interval to plot as SVG error bars:
// the 95% median CI when available (N >= 6), or [Min, Max] when 2 <= N < 6.
// Single-sample series (N < 2) return ok=false so no error bar is fabricated.
func (s sampleStats) whiskerBounds() (lo, hi float64, ok bool) {
	if s.N < 2 {
		return 0, 0, false
	}
	if s.HasCI {
		return s.CILo, s.CIHi, true
	}
	return s.Min, s.Max, true
}

// ciHalfPct returns the symmetric 95% CI half-width as a percentage of the
// median (matching benchstat's ±% convention).
func (s sampleStats) ciHalfPct() (float64, bool) {
	if !s.HasCI || s.Median <= 0 {
		return 0, false
	}
	half := math.Max(s.Median-s.CILo, s.CIHi-s.Median)
	return (half / s.Median) * 100, true
}

func mustStats(m map[string][]benchfile.Sample, name, unit string) sampleStats {
	samples, ok := m[name]
	if !ok {
		fatal(fmt.Errorf("benchmark %q not present in the committed results; "+
			"run `make bench-crossover` and `make bench-scaling`", name))
	}
	st, ok := summarize(samples, unit)
	if !ok {
		fatal(fmt.Errorf("benchmark %q has no %q metric", name, unit))
	}
	return st
}

func statsByIters(m map[string][]benchfile.Sample, prefix string, iters int, unit string) sampleStats {
	name := findByIters(m, prefix, iters)
	if name == "" {
		fatal(fmt.Errorf("no benchmark under %q for %d iterations in the committed results; "+
			"run `make bench-crossover`", prefix, iters))
	}
	return mustStats(m, name, unit)
}

// fmtPctSpread renders a nonnegative spread percentage concisely.
func fmtPctSpread(pct float64) string {
	switch {
	case pct >= 10:
		return fmt.Sprintf("%.0f%%", pct)
	case pct >= 1:
		return fmt.Sprintf("%.1f%%", pct)
	default:
		return fmt.Sprintf("%.2f%%", pct)
	}
}

// fmtDurCell formats a duration statistic for the cost-per-call table:
// median ± 95% CI% (n=N) when N >= 6, or median (IQR ..., n=N) otherwise.
func fmtDurCell(s sampleStats) string {
	if pct, ok := s.ciHalfPct(); ok {
		return fmt.Sprintf("%s ± %s (n=%d)", fmtDur(s.Median), fmtPctSpread(pct), s.N)
	}
	return fmt.Sprintf("%s (IQR %s, n=%d)", fmtDur(s.Median), fmtDur(s.IQR), s.N)
}

// fmtDurFull formats a duration with median, IQR, 95% CI, and sample count.
func fmtDurFull(s sampleStats) string {
	if s.HasCI {
		return fmt.Sprintf("%s (IQR %s, 95%% CI %s–%s, n=%d)",
			fmtDur(s.Median), fmtDur(s.IQR), fmtDur(s.CILo), fmtDur(s.CIHi), s.N)
	}
	return fmt.Sprintf("%s (IQR %s, n=%d)", fmtDur(s.Median), fmtDur(s.IQR), s.N)
}

// fmtCountFull formats a thread count with median, IQR, 95% CI, and sample count.
func fmtCountFull(s sampleStats) string {
	if s.HasCI {
		return fmt.Sprintf("%.0f (IQR %.0f, 95%% CI %.0f–%.0f, n=%d)",
			s.Median, s.IQR, s.CILo, s.CIHi, s.N)
	}
	return fmt.Sprintf("%.0f (IQR %.0f, n=%d)", s.Median, s.IQR, s.N)
}

// fmtMiBFull formats a MiB measurement with median, IQR, 95% CI, and sample count.
func fmtMiBFull(s sampleStats) string {
	if s.HasCI {
		return fmt.Sprintf("%.1f MiB (IQR %.1f, 95%% CI %.1f–%.1f, n=%d)",
			s.Median, s.IQR, s.CILo, s.CIHi, s.N)
	}
	return fmt.Sprintf("%.1f MiB (IQR %.1f, n=%d)", s.Median, s.IQR, s.N)
}

// fmtSignedPct formats a relative percentage delta such as +10.0% or −3.2%.
func fmtSignedPct(delta float64) string {
	pct := delta * 100
	if pct >= 0 {
		return fmt.Sprintf("+%.1f%%", pct)
	}
	return fmt.Sprintf("−%.1f%%", -pct)
}
