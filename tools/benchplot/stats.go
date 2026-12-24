package main

import (
	"fmt"
	"math"
	"sort"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// statSummary holds a sample's median and its non-parametric 95% confidence
// interval, computed with the same binomial order-statistic method as
// benchstat (golang.org/x/perf/benchmath.AssumeNothing).
type statSummary struct {
	median float64
	lo     float64
	hi     float64
	n      int
	ok     bool
}

// hasCI reports whether the sample has enough repetitions for a finite 95%
// confidence interval (n >= 6).
func (s statSummary) hasCI() bool {
	return s.ok && !math.IsInf(s.lo, 0) && !math.IsInf(s.hi, 0)
}

// pctRange formats the 95% confidence interval half-width as a percentage,
// matching benchstat's Summary.PctRangeString().
func (s statSummary) pctRange() string {
	if !s.hasCI() {
		return "∞"
	}
	if sign(s.median) != sign(s.lo) || sign(s.median) != sign(s.hi) {
		return "?"
	}
	if s.median == 0 {
		return "0%"
	}
	v := math.Max(s.hi/s.median-1, 1-s.lo/s.median)
	return fmt.Sprintf("%.0f%%", 100*v)
}

func sign(x float64) int {
	switch {
	case x < 0:
		return -1
	case x > 0:
		return 1
	default:
		return 0
	}
}

// fmtWithCI appends " ± N%" to a formatted median when the sample has a finite
// 95% confidence interval, or " ± ∞" when there are fewer than 6 samples.
func fmtWithCI(formatted string, s statSummary) string {
	return formatted + " ± " + s.pctRange()
}

// medianCIOrders returns the 1-based lower and upper order statistics bounding
// a two-sided confidence interval for the median of n samples (q = 0.5).
//
// This mirrors github.com/aclements/go-moremath/stats.QuantileCI for q = 0.5:
// starting at the binomial mode floor((n+1)/2) (left-biased when n is odd), it
// accumulates exact Binomial(n, 0.5) probabilities outward until reaching at
// least confidence. Order 0 or n+1 means the bound lies outside the sample
// (-Inf or +Inf), which happens for n < 6 at 95% confidence.
func medianCIOrders(n int, confidence float64) (loOrder, hiOrder int) {
	if n <= 0 || confidence >= 1 {
		return 0, n + 1
	}
	pmf := func(k int) float64 {
		if k < 0 || k > n {
			return 0
		}
		lnN, _ := math.Lgamma(float64(n + 1))
		lnK, _ := math.Lgamma(float64(k + 1))
		lnNK, _ := math.Lgamma(float64(n - k + 1))
		return math.Exp(lnN - lnK - lnNK - float64(n)*math.Ln2)
	}

	x := int(math.Ceil(float64(n+1)*0.5) - 1)
	accum := pmf(x)
	l, r := x, x+1
	lp, rp := pmf(l-1), pmf(r)
	for accum < confidence && (lp > 0 || rp > 0) {
		if lp >= rp {
			accum += lp
			l--
			lp = pmf(l - 1)
		} else {
			accum += rp
			r++
			rp = pmf(r)
		}
	}
	if l < 0 {
		l = 0
	}
	if r > n+1 {
		r = n + 1
	}
	return l, r
}

// summarize computes the median and 95% confidence interval of one metric
// across a benchmark's repetitions.
func summarize(samples []benchfile.Sample, unit string) statSummary {
	var vs []float64
	for _, s := range samples {
		if v, ok := s[unit]; ok {
			vs = append(vs, v)
		}
	}
	n := len(vs)
	if n == 0 {
		return statSummary{}
	}
	sort.Float64s(vs)
	var med float64
	if n%2 == 1 {
		med = vs[n/2]
	} else {
		med = (vs[n/2-1] + vs[n/2]) / 2
	}
	loOrder, hiOrder := medianCIOrders(n, 0.95)
	lo := math.Inf(-1)
	if loOrder >= 1 {
		lo = vs[loOrder-1]
	}
	hi := math.Inf(1)
	if hiOrder <= n {
		hi = vs[hiOrder-1]
	}
	return statSummary{median: med, lo: lo, hi: hi, n: n, ok: true}
}

func mustSummarize(m map[string][]benchfile.Sample, name, unit string) statSummary {
	s, ok := m[name]
	if !ok {
		fatal(fmt.Errorf("benchmark %q not present in the committed results; "+
			"run `make bench-crossover` and `make bench-scaling`", name))
	}
	sum := summarize(s, unit)
	if !sum.ok {
		fatal(fmt.Errorf("benchmark %q has no %q metric", name, unit))
	}
	return sum
}

func summarizeByIters(m map[string][]benchfile.Sample, prefix string, iters int, unit string) statSummary {
	name := findByIters(m, prefix, iters)
	if name == "" {
		fatal(fmt.Errorf("no benchmark under %q for %d iterations in the committed results; "+
			"run `make bench-crossover`", prefix, iters))
	}
	return mustSummarize(m, name, unit)
}
