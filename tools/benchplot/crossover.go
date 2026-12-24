package main

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// The crossover summary in docs/choosing.md's generated block.
//
// The cost-per-call table above it gives every ratio; this answers the question
// an adopter actually asks of it, "from what work size does Gusset stop being a
// problem", without leaving them to eyeball a column. It is derived from the
// same medians, in the same block, so `make docs-check` holds it to the data.
//
// Two limits are stated, not one: within 2x is where the overhead stops being
// the dominant cost, within 1.10x is where it stops being worth measuring on
// the call. Neither is a target Gusset was built to hit: it caps overhead, it
// does not promise a ratio to raw cgo, so these report where the measured line
// falls and do not assert that it clears one.
const (
	crossoverLoose = 2.0
	crossoverTight = 1.10
)

// parallelGoroutines names the parallel arm's row ("18 goroutines") from the
// recording, not from the host that made the committed one.
//
// BenchmarkCrossoverParallel is b.RunParallel with the default parallelism
// (bench/seed/go/crossover_test.go never calls SetParallelism), which starts
// GOMAXPROCS goroutines, and `go test` writes that GOMAXPROCS on every
// benchmark name. A recording that cannot say so unambiguously is refused.
func parallelGoroutines(f *benchfile.File) (string, error) {
	procs, err := f.ProcsOf("BenchmarkCrossoverParallel/")
	if err != nil {
		return "", err
	}
	if procs == 1 {
		return "1 goroutine", nil
	}
	return fmt.Sprintf("%d goroutines", procs), nil
}

// renderCostTable is the cost-per-call table: every work size, serial and
// parallel, with 95% confidence intervals and the ratio of each pair. parallel
// names the parallel columns' goroutine count.
func renderCostTable(tm map[string][]benchfile.Sample, works []workPoint, parallel string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("| work per call | cgo, serial | Gusset, serial | ratio | cgo, %s | Gusset, %s | ratio |\n",
		parallel, parallel))
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		sr := summarizeByIters(tm, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		sg := summarizeByIters(tm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		pr := summarizeByIters(tm, "BenchmarkCrossoverParallel/RawCgo/", w.iters, "ns/op")
		pg := summarizeByIters(tm, "BenchmarkCrossoverParallel/Gusset/", w.iters, "ns/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s |\n",
			w.label,
			fmtWithCI(fmtDur(sr.median), sr),
			fmtWithCI(fmtDur(sg.median), sg),
			tableRatio(sg.median/sr.median),
			fmtWithCI(fmtDur(pr.median), pr),
			fmtWithCI(fmtDur(pg.median), pg),
			tableRatio(pg.median/pr.median)))
	}
	return b.String()
}

// crossoverArm is one work size's Gusset ÷ raw-cgo ratio, serial and parallel,
// along with conservative upper 95% confidence bounds (Gusset_hi ÷ RawCgo_lo)
// when both sides have finite 95% confidence intervals (0 otherwise).
type crossoverArm struct {
	label      string
	serial     float64
	serialHi   float64
	parallel   float64
	parallelHi float64
}

func ratioUpperBound(g, r statSummary) float64 {
	if !g.hasCI() || !r.hasCI() || r.lo <= 0 {
		return 0
	}
	return g.hi / r.lo
}

// crossoverArms reads the ratios out of the committed transport recording, in
// the order of works (noop first, then ascending iteration count).
func crossoverArms(tm map[string][]benchfile.Sample, works []workPoint) []crossoverArm {
	arms := make([]crossoverArm, 0, len(works))
	for _, w := range works {
		sr := summarizeByIters(tm, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		sg := summarizeByIters(tm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		pr := summarizeByIters(tm, "BenchmarkCrossoverParallel/RawCgo/", w.iters, "ns/op")
		pg := summarizeByIters(tm, "BenchmarkCrossoverParallel/Gusset/", w.iters, "ns/op")
		arms = append(arms, crossoverArm{
			label:      w.label,
			serial:     sg.median / sr.median,
			serialHi:   ratioUpperBound(sg, sr),
			parallel:   pg.median / pr.median,
			parallelHi: ratioUpperBound(pg, pr),
		})
	}
	return arms
}

// repetitions is the fewest and most samples any arm of the transport
// recording has, so the block can say how many runs each median stands on.
func repetitions(tm map[string][]benchfile.Sample, works []workPoint) (lo, hi int) {
	for _, w := range works {
		for _, prefix := range []string{
			"BenchmarkCrossoverSerial/RawCgo/", "BenchmarkCrossoverSerial/Gusset/",
			"BenchmarkCrossoverParallel/RawCgo/", "BenchmarkCrossoverParallel/Gusset/",
		} {
			n := len(tm[findByIters(tm, prefix, w.iters)])
			if lo == 0 || n < lo {
				lo = n
			}
			if n > hi {
				hi = n
			}
		}
	}
	return lo, hi
}

// holdsFrom is the smallest arm index from which every larger arm is within
// limit, or len(arms) when even the largest arm is not.
//
// "From an arm upward" rather than "the first arm under the limit": a noisy
// dip at one size must not read as a crossover that the next size contradicts.
func holdsFrom(arms []crossoverArm, limit float64, ratio func(crossoverArm) float64) int {
	from := len(arms)
	for i := len(arms) - 1; i >= 0; i-- {
		if ratio(arms[i]) > limit {
			break
		}
		from = i
	}
	return from
}

// withinCell renders one cell of the crossover table without interval overlap
// qualification.
func withinCell(arms []crossoverArm, limit float64, ratio func(crossoverArm) float64) string {
	return withinCellWithCI(arms, limit, ratio, nil)
}

// withinCellWithCI renders one cell of the crossover table, noting when the
// crossover arm's (or a larger arm's) upper 95% confidence bound exceeds limit.
func withinCellWithCI(arms []crossoverArm, limit float64, ratio, ratioHi func(crossoverArm) float64) string {
	from := holdsFrom(arms, limit, ratio)
	if from == len(arms) {
		last := arms[len(arms)-1]
		return fmt.Sprintf("no arm; the largest, %s, is %s", last.label, tableRatio(ratio(last)))
	}
	overlapNote := ""
	if ratioHi != nil {
		worstHi := 0.0
		for i := from; i < len(arms); i++ {
			if hi := ratioHi(arms[i]); hi > worstHi {
				worstHi = hi
			}
		}
		if worstHi > limit {
			overlapNote = fmt.Sprintf("; 95%% CI up to %s crosses %g×", tableRatio(worstHi), limit)
		}
	}
	if from == 0 {
		return fmt.Sprintf("every arm, down to %s (%s%s)", arms[0].label, tableRatio(ratio(arms[0])), overlapNote)
	}
	return fmt.Sprintf("from %s (%s%s); not at %s (%s)",
		arms[from].label, tableRatio(ratio(arms[from])), overlapNote,
		arms[from-1].label, tableRatio(ratio(arms[from-1])))
}

// aheadCell lists the arms where Gusset's median beat raw cgo's.
func aheadCell(arms []crossoverArm, ratio func(crossoverArm) float64) string {
	var ahead []string
	for _, a := range arms {
		if ratio(a) < 1 {
			ahead = append(ahead, fmt.Sprintf("%s (%s)", a.label, tableRatio(ratio(a))))
		}
	}
	if len(ahead) == 0 {
		return fmt.Sprintf("none of the %d arms", len(arms))
	}
	return strings.Join(ahead, ", ")
}

// renderCrossover is the generated crossover summary. repsLo and repsHi are the
// fewest and most repetitions behind any median; parallel names the parallel
// row ("18 goroutines"), which parallelGoroutines reads off the recording.
func renderCrossover(arms []crossoverArm, repsLo, repsHi int, parallel string) string {
	serialRatio := func(a crossoverArm) float64 { return a.serial }
	serialHi := func(a crossoverArm) float64 { return a.serialHi }
	parallelRatio := func(a crossoverArm) float64 { return a.parallel }
	parallelHi := func(a crossoverArm) float64 { return a.parallelHi }

	labels := make([]string, len(arms))
	for i, a := range arms {
		labels[i] = a.label
	}
	reps := fmt.Sprintf("%d", repsLo)
	if repsLo != repsHi {
		reps = fmt.Sprintf("%d to %d", repsLo, repsHi)
	}

	var b strings.Builder
	b.WriteString("\n**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, " +
		"the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, " +
		"so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound " +
		"(Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.\n\n")
	b.WriteString(fmt.Sprintf("| | within %g× of raw cgo | within %g× of raw cgo | Gusset ahead of raw cgo |\n",
		crossoverLoose, crossoverTight))
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, row := range []struct {
		name    string
		ratio   func(crossoverArm) float64
		ratioHi func(crossoverArm) float64
	}{
		{"serial", serialRatio, serialHi},
		{parallel, parallelRatio, parallelHi},
	} {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", row.name,
			withinCellWithCI(arms, crossoverLoose, row.ratio, row.ratioHi),
			withinCellWithCI(arms, crossoverTight, row.ratio, row.ratioHi),
			aheadCell(arms, row.ratio)))
	}
	b.WriteString(fmt.Sprintf("\nThe arms recorded are %s, %s repetitions each. "+
		"A crossover is bracketed by those arms, not interpolated between them.\n",
		joinAnd(labels), reps))
	return b.String()
}

// joinAnd renders "a, b and c".
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// renderCPUCostTable compares serial (1-caller) wall-clock ns/op and process
// cpu-ns/op side by side for raw cgo and Gusset, exposing multi-core spin-wait
// CPU cost that wall-clock latency alone hides.
func renderCPUCostTable(cm map[string][]benchfile.Sample, works []workPoint) string {
	var b strings.Builder
	b.WriteString("| work per call | cgo wall | cgo CPU | Gusset wall | Gusset CPU | Gusset CPU ÷ wall | CPU ratio |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		rw := medianByIters(cm, "BenchmarkCrossoverConcurrency/RawCgo/conc1/", w.iters, "ns/op")
		rc := medianByIters(cm, "BenchmarkCrossoverConcurrency/RawCgo/conc1/", w.iters, "cpu-ns/op")
		gw := medianByIters(cm, "BenchmarkCrossoverConcurrency/Gusset/conc1/", w.iters, "ns/op")
		gc := medianByIters(cm, "BenchmarkCrossoverConcurrency/Gusset/conc1/", w.iters, "cpu-ns/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %.2f cores | %s |\n",
			w.label, fmtDur(rw), fmtDur(rc), fmtDur(gw), fmtDur(gc), gc/gw, tableRatio(gc/rc)))
	}
	return b.String()
}

// renderConcurrencyTable renders the low-concurrency sweep (1, 2, 4, 8, and
// GOMAXPROCS callers) with both wall-clock ns/op and process cpu-ns/op.
func renderConcurrencyTable(cm map[string][]benchfile.Sample, works []workPoint, callers []int) string {
	var b strings.Builder
	b.WriteString("| work per call | callers | cgo ns/op | cgo cpu-ns/op | Gusset ns/op | Gusset cpu-ns/op | wall ratio | CPU ratio |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		for _, c := range callers {
			rPre := fmt.Sprintf("BenchmarkCrossoverConcurrency/RawCgo/conc%d/", c)
			gPre := fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", c)
			rw := medianByIters(cm, rPre, w.iters, "ns/op")
			rc := medianByIters(cm, rPre, w.iters, "cpu-ns/op")
			gw := medianByIters(cm, gPre, w.iters, "ns/op")
			gc := medianByIters(cm, gPre, w.iters, "cpu-ns/op")
			b.WriteString(fmt.Sprintf("| %s | %d | %s | %s | %s | %s | %s | %s |\n",
				w.label, c, fmtDur(rw), fmtDur(rc), fmtDur(gw), fmtDur(gc),
				tableRatio(gw/rw), tableRatio(gc/rc)))
		}
	}
	return b.String()
}

// renderWakeupTable renders median (p50) and p95 wakeup lateness of a
// co-located 200 us sleeper beside 1-caller and 2-caller Gusset streams
// across the recorded GOMAXPROCS values.
func renderWakeupTable(wf *benchfile.File) string {
	type key struct {
		name  string
		procs int
	}
	byKey := map[key][]benchfile.Sample{}
	procsSet := map[int]bool{}
	for _, row := range wf.Rows {
		if !strings.HasPrefix(row.Name, "BenchmarkCoLocatedWakeup/") || row.Procs <= 0 {
			continue
		}
		byKey[key{row.Name, row.Procs}] = append(byKey[key{row.Name, row.Procs}], row.Sample)
		procsSet[row.Procs] = true
	}
	procs := make([]int, 0, len(procsSet))
	for p := range procsSet {
		procs = append(procs, p)
	}
	// Simple insertion sort to keep crossover.go imports minimal.
	for i := 1; i < len(procs); i++ {
		for j := i; j > 0 && procs[j] < procs[j-1]; j-- {
			procs[j], procs[j-1] = procs[j-1], procs[j]
		}
	}

	med := func(name string, p int, unit string) float64 {
		v, ok := median(byKey[key{name, p}], unit)
		if !ok {
			fatal(fmt.Errorf("wakeup benchmark %q at GOMAXPROCS=%d missing %q", name, p, unit))
		}
		return v
	}

	var b strings.Builder
	b.WriteString("| GOMAXPROCS | 1 caller p50 late | 1 caller p95 late | 2 callers p50 late | 2 callers p95 late |\n")
	b.WriteString("| ---: | ---: | ---: | ---: | ---: |\n")
	for _, p := range procs {
		c1p50 := med("BenchmarkCoLocatedWakeup/callers1", p, "p50-late-ns/op")
		c1p95 := med("BenchmarkCoLocatedWakeup/callers1", p, "p95-late-ns/op")
		c2p50 := med("BenchmarkCoLocatedWakeup/callers2", p, "p50-late-ns/op")
		c2p95 := med("BenchmarkCoLocatedWakeup/callers2", p, "p95-late-ns/op")
		b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s |\n",
			p, fmtDur(c1p50), fmtDur(c1p95), fmtDur(c2p50), fmtDur(c2p95)))
	}
	return b.String()
}
