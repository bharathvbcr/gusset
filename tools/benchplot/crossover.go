package main

import (
	"fmt"
	"slices"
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
// parallel, with 95% confidence intervals, median (min–max) spread, high-variance
// flagging, and the ratio of Gusset to raw cgo. parallel names the parallel
// columns' goroutine count. When PureGo, SemCgo, or IsolateIPC arms are present
// in tm, their columns are included alongside raw cgo and Gusset.
func renderCostTable(tm map[string][]benchfile.Sample, works []workPoint, parallel string) string {
	has := func(arm string) bool {
		return hasTransport(tm, "BenchmarkCrossoverSerial/"+arm+"/", works) &&
			hasTransport(tm, "BenchmarkCrossoverParallel/"+arm+"/", works)
	}
	type col struct{ label, arm string }
	cols := []col{{"cgo", "RawCgo"}, {"Gusset", "Gusset"}}
	ratioHeader := "ratio"
	if hasPure, hasSem, hasIPC := has("PureGo"), has("SemCgo"), has("IsolateIPC"); hasPure || hasSem || hasIPC {
		// Five transports in one row: spell out which two the ratio is of, and
		// use the names the prose defines.
		ratioHeader = "Gusset/RawCgo"
		cols = nil
		if hasPure {
			cols = append(cols, col{"PureGo", "PureGo"})
		}
		cols = append(cols, col{"RawCgo", "RawCgo"})
		if hasSem {
			cols = append(cols, col{"SemCgo", "SemCgo"})
		}
		cols = append(cols, col{"Gusset", "Gusset"})
		if hasIPC {
			cols = append(cols, col{"IsolateIPC", "IsolateIPC"})
		}
	}
	loads := []struct{ label, prefix string }{
		{"serial", "BenchmarkCrossoverSerial/"},
		{parallel, "BenchmarkCrossoverParallel/"},
	}

	var b strings.Builder
	b.WriteString("| work per call |")
	for _, l := range loads {
		for _, c := range cols {
			fmt.Fprintf(&b, " %s, %s |", c.label, l.label)
		}
		b.WriteString(" " + ratioHeader + " |")
	}
	b.WriteString("\n| --- |" + strings.Repeat(" ---: |", len(loads)*(len(cols)+1)) + "\n")

	var flagged []highSpreadNote
	for _, w := range works {
		b.WriteString("| " + w.label + " |")
		for _, l := range loads {
			for _, c := range cols {
				prefix := l.prefix + c.arm + "/"
				name, st := statsByIters(tm, prefix, w.iters, "ns/op")
				if st.isHighSpread() {
					flagged = append(flagged, highSpreadNote{name: name, stats: st})
				}
				b.WriteString(" " + fmtDurCISpread(st, summarizeByIters(tm, prefix, w.iters, "ns/op")) + " |")
			}
			_, raw := statsByIters(tm, l.prefix+"RawCgo/", w.iters, "ns/op")
			_, gus := statsByIters(tm, l.prefix+"Gusset/", w.iters, "ns/op")
			b.WriteString(" " + tableRatio(gus.med/raw.med) + " |")
		}
		b.WriteString("\n")
	}
	b.WriteString(renderHighSpreadNote(flagged))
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
	prefixes := []string{
		"BenchmarkCrossoverSerial/RawCgo/", "BenchmarkCrossoverSerial/Gusset/",
		"BenchmarkCrossoverParallel/RawCgo/", "BenchmarkCrossoverParallel/Gusset/",
	}
	for _, opt := range []string{
		"BenchmarkCrossoverSerial/PureGo/", "BenchmarkCrossoverParallel/PureGo/",
		"BenchmarkCrossoverSerial/SemCgo/", "BenchmarkCrossoverParallel/SemCgo/",
		"BenchmarkCrossoverSerial/IsolateIPC/", "BenchmarkCrossoverParallel/IsolateIPC/",
	} {
		if hasTransport(tm, opt, works) {
			prefixes = append(prefixes, opt)
		}
	}
	for _, w := range works {
		for _, prefix := range prefixes {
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
	for i, arm := range slices.Backward(arms) {
		if ratio(arm) > limit {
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
