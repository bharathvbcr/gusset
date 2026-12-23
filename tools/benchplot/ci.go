package main

import (
	"fmt"
	"math"
	"sort"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// medianCI returns the median and exact nonparametric 95% confidence interval
// [lo, hi] for a benchmark metric, matching benchstat's binomial quantile method.
//
// Below 6 samples, no two-sided 95% nonparametric CI exists for the median
// (2^-5 = 0.03125 > 0.025), so lo and hi are returned as NaN.
func medianCI(samples []benchfile.Sample, unit string) (med, lo, hi float64, ok bool) {
	var vs []float64
	for _, s := range samples {
		if v, exists := s[unit]; exists {
			vs = append(vs, v)
		}
	}
	n := len(vs)
	if n == 0 {
		return 0, math.NaN(), math.NaN(), false
	}
	sort.Float64s(vs)
	if n%2 == 1 {
		med = vs[n/2]
	} else {
		med = (vs[n/2-1] + vs[n/2]) / 2
	}
	k := binomial95Rank(n)
	if k == 0 {
		return med, math.NaN(), math.NaN(), true
	}
	return med, vs[k-1], vs[n-k], true
}

// binomial95Rank returns the largest 1-based order-statistic index k such that
// P(Binomial(n, 0.5) < k) <= 0.025, so [x[k-1], x[n-k]] is a >= 95% CI for
// the median. Returns 0 when n < 6.
func binomial95Rank(n int) int {
	if n < 6 {
		return 0
	}
	// Compute P(X = i) = C(n, i) / 2^n iteratively in log space to avoid
	// overflow for any sample count.
	const alphaHalf = 0.025
	cum := 0.0
	best := 0
	log2n := float64(n) * math.Ln2
	logC := 0.0 // log(C(n, 0)) = 0
	for i := 0; i <= n/2; i++ {
		if i > 0 {
			logC += math.Log(float64(n-i+1)) - math.Log(float64(i))
		}
		p := math.Exp(logC - log2n)
		if cum+p <= alphaHalf+1e-12 {
			cum += p
			best = i + 1
		} else {
			break
		}
	}
	return best
}

// ciPercent returns the symmetric half-width of [lo, hi] around med as a
// percentage, matching benchstat's "± X%" dispersion summary.
func ciPercent(med, lo, hi float64) (float64, bool) {
	if math.IsNaN(lo) || math.IsNaN(hi) || med <= 0 {
		return 0, false
	}
	half := math.Max(hi-med, med-lo)
	return (half / med) * 100, true
}

// fmtDurCI renders a benchmark metric's median and 95% confidence interval as
// "<dur> ± <pct>%" (or "<dur> ± ∞" when fewer than 6 samples exist).
func fmtDurCI(samples []benchfile.Sample, unit string) (string, bool) {
	med, lo, hi, ok := medianCI(samples, unit)
	if !ok {
		return "", false
	}
	pct, hasCI := ciPercent(med, lo, hi)
	if !hasCI {
		return fmt.Sprintf("%s ± ∞", fmtDur(med)), true
	}
	return fmt.Sprintf("%s ± %.0f%%", fmtDur(med), math.Round(pct)), true
}

func mustDurCI(m map[string][]benchfile.Sample, name, unit string) string {
	s, ok := m[name]
	if !ok {
		fatal(fmt.Errorf("benchmark %q not present in the committed results", name))
	}
	out, ok := fmtDurCI(s, unit)
	if !ok {
		fatal(fmt.Errorf("benchmark %q has no %q metric", name, unit))
	}
	return out
}

func durCIByIters(m map[string][]benchfile.Sample, prefix string, iters int, unit string) string {
	name := findByIters(m, prefix, iters)
	if name == "" {
		fatal(fmt.Errorf("no benchmark under %q for %d iterations in the committed results; "+
			"run `make bench-crossover`", prefix, iters))
	}
	return mustDurCI(m, name, unit)
}
