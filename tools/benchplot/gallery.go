package main

// The benchmark gallery: every certified results file under bench/results/,
// drawn, so that docs/benchmarks.md can show a shape where it used to show a
// column of numbers.
//
// Same contract as the rest of benchplot. Each chart is read out of committed
// raw output, every file goes through mustLoad (so one without a provenance
// header is fatal, not charted), and `-check` fails when an SVG drifts.
//
// What is deliberately absent: the linux-amd64-vm files with no header
// (inline-*, ring-*, waitchan-*, seed-micro, simd*). They were run by hand, so
// nothing certifies the machine was idle, and charting them would present an
// unverified run as a measurement. docs/benchmarks.md names them instead.
//
// Also absent: the VM's transport (crossover) recording. It has a header, but
// checkCalibrationAgreement refuses it: the arms disagree by 11% about how long
// the same Rust loop takes, over the 10% tolerance. The check is not loosened
// to get a chart; the file needs re-recording on that host.

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

const (
	darwinResultsDir = "bench/results"
	vmResultsDir     = "bench/results/linux-amd64-vm"

	// A "before" arm is drawn in grey, in the same slot its "after" arm takes
	// in blue, so the reader compares a pair rather than decoding two hues.
	colBefore = "#8c959f"
)

func nan() float64 { return math.NaN() }

// ---------------------------------------------------------------------------
// Bar chart primitive
// ---------------------------------------------------------------------------

// barRange holds an optional dispersion interval [lo, hi] for a single bar.
type barRange struct {
	lo float64
	hi float64
	ok bool
}

// barSeries is one colour of bar. A NaN value leaves its slot empty, which is
// how a group that has no "before" measurement stays honest about it.
type barSeries struct {
	label string
	col   string
	vals  []float64
}

// barSeriesErr is barSeries with optional per-bar dispersion whiskers.
type barSeriesErr struct {
	label  string
	col    string
	vals   []float64
	ranges []barRange
}

// barChart draws grouped bars. A log axis is the default because the suites
// span 56 ns to 45 µs on one chart; linear is for counts, where a log axis
// would make 255 threads against 21 look like a modest gap.
func barChart(title, sub, yLabel string, groups []string, ss []barSeries, logY bool, vf func(float64) string) string {
	return barChartLabeled(title, sub, yLabel, groups, ss, nil, logY, vf)
}

func barChartLabeled(title, sub, yLabel string, groups []string, ss []barSeries, labels [][]string, logY bool, vf func(float64) string) string {
	es := make([]barSeriesErr, len(ss))
	for i, s := range ss {
		es[i] = barSeriesErr{label: s.label, col: s.col, vals: s.vals}
	}
	return barChartErrLabeled(title, sub, yLabel, groups, es, labels, logY, vf)
}

func barChartErr(title, sub, yLabel string, groups []string, ss []barSeriesErr, logY bool, vf func(float64) string) string {
	return barChartErrLabeled(title, sub, yLabel, groups, ss, nil, logY, vf)
}

func barChartErrLabeled(title, sub, yLabel string, groups []string, ss []barSeriesErr, labels [][]string, logY bool, vf func(float64) string) string {
	var lo, hi float64
	maxV, minV := 0.0, math.Inf(1)
	for _, s := range ss {
		for g, v := range s.vals {
			if math.IsNaN(v) {
				continue
			}
			maxV = math.Max(maxV, v)
			minV = math.Min(minV, v)
			if g < len(s.ranges) && s.ranges[g].ok {
				r := s.ranges[g]
				if r.hi > maxV {
					maxV = r.hi
				}
				if r.lo > 0 && r.lo < minV {
					minV = r.lo
				}
			}
		}
	}
	if maxV <= 0 {
		fatal(fmt.Errorf("bar chart %q has no positive values to draw", title))
	}
	var frac func(float64) float64
	var ticks []float64
	if logY {
		// Headroom of at least 0.35 decades so the value label above the
		// tallest bar stays inside the plot.
		lo = math.Pow(10, math.Floor(math.Log10(minV)))
		hi = math.Pow(10, math.Ceil(math.Log10(maxV)+0.35))
		a, b := math.Log10(lo), math.Log10(hi)
		frac = func(v float64) float64 { return (math.Log10(v) - a) / (b - a) }
		for t := lo; t <= hi*1.0001; t *= 10 {
			ticks = append(ticks, t)
		}
	} else {
		step := niceStep(maxV * 1.15 / 4)
		hi = step * math.Ceil(maxV*1.15/step)
		frac = func(v float64) float64 { return v / hi }
		for t := 0.0; t <= hi*1.0001; t += step {
			ticks = append(ticks, t)
		}
	}

	// At least wide enough for the title and a three-entry key to share the
	// header strip, and for three value labels to sit side by side without touching.
	w := max(130*len(groups)+112, 880)
	c := newChart(w, 400, title, sub)
	for _, t := range ticks {
		c.gridY(frac(math.Max(t, lo)), vf(t), false)
	}
	c.axes("", yLabel)
	legendSeries := make([]barSeries, len(ss))
	for i, s := range ss {
		legendSeries[i] = barSeries{label: s.label, col: s.col}
	}
	c.legendRow(legendSeries)

	slot := float64(c.plotW()) / float64(len(groups))
	// Capped so a lone series does not become a wall, but wide enough that three
	// adjacent value labels ("362.8 ms") do not run together.
	bw := math.Min(slot*0.8/float64(len(ss)), 56)
	const capHalf = 4.0
	for g, name := range groups {
		cx := float64(c.padL) + (float64(g)+0.5)*slot
		_, yAxis := c.xy(0, 0)
		fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11" text-anchor="middle" fill="%s">%s</text>`,
			cx, yAxis+19, colMuted, esc(name))
		for i, s := range ss {
			v := s.vals[g]
			if math.IsNaN(v) {
				continue
			}
			x := cx - bw*float64(len(ss))/2 + bw*float64(i)
			_, y := c.xy(0, frac(v))
			fmt.Fprintf(&c.b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" rx="2"/>`,
				x+1, y, bw-2, yAxis-y, s.col)
			labelY := y
			if g < len(s.ranges) && s.ranges[g].ok {
				r := s.ranges[g]
				rLo := r.lo
				if logY && rLo < lo {
					rLo = lo
				}
				if r.hi > rLo {
					_, yLo := c.xy(0, max(0.0, min(1.0, frac(rLo))))
					_, yHi := c.xy(0, max(0.0, min(1.0, frac(r.hi))))
					mx := x + bw/2
					fmt.Fprintf(&c.b, `<g class="whisker" stroke="%s" stroke-width="1.3">`, colText)
					fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, mx, yLo, mx, yHi)
					fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, mx-capHalf, yLo, mx+capHalf, yLo)
					fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, mx-capHalf, yHi, mx+capHalf, yHi)
					c.b.WriteString(`</g>`)
					if yHi < labelY {
						labelY = yHi
					}
				}
			}
			lbl := vf(v)
			if i < len(labels) && g < len(labels[i]) && labels[i][g] != "" {
				lbl = labels[i][g]
			}
			fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="middle" fill="%s">%s</text>`,
				x+bw/2, labelY-5, colText, esc(lbl))
		}
	}
	return c.done()
}

// niceStep rounds a raw step up to 1, 2 or 5 times a power of ten.
func niceStep(raw float64) float64 {
	p := math.Pow(10, math.Floor(math.Log10(raw)))
	for _, m := range []float64{1, 2, 5, 10} {
		if raw <= m*p {
			return m * p
		}
	}
	return 10 * p
}

// legendRow puts a horizontal key at the right of the title strip. A box inside
// the plot would sit on top of the tallest bars; there is nothing in this strip.
func (c *chart) legendRow(ss []barSeries) {
	if len(ss) < 2 {
		return
	}
	x := float64(c.w - c.padR)
	for _, s := range slices.Backward(ss) {
		tw := float64(len(s.label)) * 6.8
		x -= tw
		fmt.Fprintf(&c.b, `<text x="%.1f" y="24" font-size="11.5" fill="%s">%s</text>`, x, colText, esc(s.label))
		x -= 17
		fmt.Fprintf(&c.b, `<rect x="%.1f" y="15" width="11" height="11" fill="%s" rx="2"/>`, x, s.col)
		x -= 18
	}
}

// ---------------------------------------------------------------------------
// Suites
// ---------------------------------------------------------------------------

// suiteGroups are Gusset's own benchmarks, in the order bench/bench_test.go
// declares them, with the label a reader would use.
var suiteGroups = []struct{ bench, label string }{
	{"BenchmarkGussetCallNoop", "Call, no-op"},
	{"BenchmarkGussetCallParallel", "Call, parallel"},
	{"BenchmarkGussetSubmitWait", "Submit + Wait"},
	{"BenchmarkGussetBufferLarge", "64 KiB, copy"},
	{"BenchmarkGussetBufferLargeZeroCopy", "64 KiB, zero-copy"},
	{"BenchmarkChannelHop", "Go channel hop (floor)"},
}

func suiteLabels() []string {
	out := make([]string, len(suiteGroups))
	for i, g := range suiteGroups {
		out[i] = g.label
	}
	return out
}

func suiteValsAndRanges(m map[string][]benchfile.Sample) ([]float64, []barRange) {
	vals := make([]float64, len(suiteGroups))
	ranges := make([]barRange, len(suiteGroups))
	for i, g := range suiteGroups {
		sum := mustSummarize(m, g.bench, "ns/op")
		st := mustStats(m, g.bench, "ns/op")
		vals[i] = sum.median
		if lo, hi, ok := summaryBounds(sum, st); ok {
			ranges[i] = barRange{lo: lo, hi: hi, ok: true}
		}
	}
	return vals, ranges
}

func darwinSuiteChart(m map[string][]benchfile.Sample) string {
	vals, ranges := suiteValsAndRanges(m)
	return barChartErr(
		"Gusset's own suite: cost per operation",
		"Median with 95% CI whiskers of the committed samples. Log scale. The channel hop is the pure-Go floor, not a Gusset call.",
		"time per operation",
		suiteLabels(),
		[]barSeriesErr{{"Gusset", colGus, vals, ranges}},
		true, fmtDur)
}

func vmSuiteChart(before, after map[string][]benchfile.Sample) string {
	bv, br := suiteValsAndRanges(before)
	av, ar := suiteValsAndRanges(after)
	return barChartErr(
		"Gusset's own suite on a 4 vCPU Linux VM: before and after",
		"Same benchmark file, same host. Before = original main; after = spin-then-park completion path. Whiskers show 95% CI. Log scale.",
		"time per operation",
		suiteLabels(),
		[]barSeriesErr{{"before", colBefore, bv, br}, {"after", colGus, av, ar}},
		true, fmtDur)
}

// ---------------------------------------------------------------------------
// Concurrency
// ---------------------------------------------------------------------------

// scalingTimeChart plots wall-clock for one batch of N in-flight calls. The
// claim it supports is "the bound costs a few percent", so it needs the raw
// times side by side, not a derived percentage that hides the scale.
func scalingTimeChart(raw, before, after map[string][]benchfile.Sample, concs []int) string {
	groups := make([]string, len(concs))
	var rv, bv, av []float64
	var rr, br, ar []barRange
	for i, n := range concs {
		groups[i] = strconv.Itoa(n) + " in flight"
		rName := fmt.Sprintf("BenchmarkThreadScaling/RawCgo/conc%d", n)
		gName := fmt.Sprintf("BenchmarkThreadScaling/Gusset/conc%d", n)
		rSum, rSt := mustSummarize(raw, rName, "ns/op"), mustStats(raw, rName, "ns/op")
		bSum, bSt := mustSummarize(before, gName, "ns/op"), mustStats(before, gName, "ns/op")
		aSum, aSt := mustSummarize(after, gName, "ns/op"), mustStats(after, gName, "ns/op")
		rv, bv, av = append(rv, rSum.median), append(bv, bSum.median), append(av, aSum.median)
		rLo, rHi, rOK := summaryBounds(rSum, rSt)
		bLo, bHi, bOK := summaryBounds(bSum, bSt)
		aLo, aHi, aOK := summaryBounds(aSum, aSt)
		rr = append(rr, barRange{lo: rLo, hi: rHi, ok: rOK})
		br = append(br, barRange{lo: bLo, hi: bHi, ok: bOK})
		ar = append(ar, barRange{lo: aLo, hi: aHi, ok: aOK})
	}
	return barChartErr(
		"Wall time for a batch of concurrent calls (Linux VM)",
		"Each call does one 10M-iteration Rust loop. Whiskers show 95% CI. Before and after should match.",
		"wall time per batch",
		groups,
		[]barSeriesErr{{"blocking cgo", colRaw, rv, rr}, {"Gusset, before", colBefore, bv, br}, {"Gusset, after", colGus, av, ar}},
		true, fmtDur)
}

// scalingThreadsChart plots peak OS threads per concurrency level for the VM,
// with both Gusset recordings. Bars rather than lines: before and after differ
// by about one thread, and two near-coincident lines would hide one of them
// and collide their labels.
func scalingThreadsChart(raw, before, after map[string][]benchfile.Sample, concs []int) string {
	groups := make([]string, len(concs))
	var rv, bv, av []float64
	var rr, br, ar []barRange
	for i, n := range concs {
		groups[i] = strconv.Itoa(n) + " in flight"
		rName := fmt.Sprintf("BenchmarkThreadScaling/RawCgo/conc%d", n)
		gName := fmt.Sprintf("BenchmarkThreadScaling/Gusset/conc%d", n)
		rSum, rSt := mustSummarize(raw, rName, "peakThreads"), mustStats(raw, rName, "peakThreads")
		bSum, bSt := mustSummarize(before, gName, "peakThreads"), mustStats(before, gName, "peakThreads")
		aSum, aSt := mustSummarize(after, gName, "peakThreads"), mustStats(after, gName, "peakThreads")
		rv, bv, av = append(rv, rSum.median), append(bv, bSum.median), append(av, aSum.median)
		rLo, rHi, rOK := summaryBounds(rSum, rSt)
		bLo, bHi, bOK := summaryBounds(bSum, bSt)
		aLo, aHi, aOK := summaryBounds(aSum, aSt)
		rr = append(rr, barRange{lo: rLo, hi: rHi, ok: rOK})
		br = append(br, barRange{lo: bLo, hi: bHi, ok: bOK})
		ar = append(ar, barRange{lo: aLo, hi: aHi, ok: aOK})
	}
	return barChartErr(
		"OS threads under concurrent in-flight calls (Linux VM)",
		"Each call does one 10M-iteration Rust loop. One transport per process — Go never destroys a thread. Whiskers show 95% CI.",
		"peak OS threads",
		groups,
		[]barSeriesErr{{"blocking cgo", colRaw, rv, rr}, {"Gusset, before", colBefore, bv, br}, {"Gusset, after", colGus, av, ar}},
		false, func(v float64) string { return fmt.Sprintf("%.0f", v) })
}

// pressureChart compares peak OS threads at 512 in-flight calls, one group per
// recorded platform. Linear, because the point is bounded vs unbounded threads.
//
// Existing single-run recordings (n=1) remain readable with an explicit "(n=1)"
// label; multi-process recordings (n>=6) display their 95% confidence interval.
func pressureChart(darwinRaw, darwinGus, vmRaw, vmBefore, vmAfter map[string][]benchfile.Sample) string {
	return pressureChartWithBaselines("darwin arm64, 18 cores", darwinRaw, nil, darwinGus, vmRaw, vmBefore, vmAfter)
}

func pressureChartWithBaselines(primaryLabel string, primaryRaw, primarySem, primaryGus, vmRaw, vmBefore, vmAfter map[string][]benchfile.Sample) string {
	summarizePressure := func(m map[string][]benchfile.Sample, transport string) statSummary {
		samples := pressureSamples(m, transport)
		if len(samples) == 0 {
			fatal(fmt.Errorf("no ThreadPressure/%s benchmark in the committed results; run `make bench-crossover`", transport))
		}
		sum := summarize(samples, "peakThreads")
		if !sum.ok {
			fatal(fmt.Errorf("ThreadPressure/%s has no %q metric", transport, "peakThreads"))
		}
		return sum
	}
	fmtBar := func(s statSummary) string {
		base := fmt.Sprintf("%.0f", s.median)
		if s.hasCI() {
			return fmtWithCI(base, s)
		}
		return fmt.Sprintf("%s (n=%d)", base, s.n)
	}

	dr := summarizePressure(primaryRaw, "RawCgo")
	dg := summarizePressure(primaryGus, "Gusset")
	vr := summarizePressure(vmRaw, "RawCgo")
	vb := summarizePressure(vmBefore, "Gusset")
	va := summarizePressure(vmAfter, "Gusset")

	summaries := []statSummary{dr, dg, vr, vb, va}
	series := []barSeries{
		{"blocking cgo", colRaw, []float64{dr.median, vr.median}},
	}
	labels := [][]string{
		{fmtBar(dr), fmtBar(vr)},
	}
	if primarySem != nil {
		ds := summarizePressure(primarySem, "SemCgo")
		summaries = append(summaries, ds)
		series = append(series, barSeries{"SemCgo", colSem, []float64{ds.median, nan()}})
		labels = append(labels, []string{fmtBar(ds), ""})
	}
	series = append(series,
		barSeries{"Gusset, before", colBefore, []float64{nan(), vb.median}},
		barSeries{"Gusset", colGus, []float64{dg.median, va.median}},
	)
	labels = append(labels,
		[]string{"", fmtBar(vb)},
		[]string{fmtBar(dg), fmtBar(va)},
	)

	hasSingle := false
	for _, s := range summaries {
		if s.n == 1 {
			hasSingle = true
			break
		}
	}
	sub := "ThreadPressure: 512 concurrent calls, 10M-iter Rust loop. Medians ± 95% CI across isolated processes."
	if hasSingle {
		sub = "ThreadPressure: 512 concurrent calls, 10M-iter Rust loop. Medians ± 95% CI where n≥6; n=1 marks single-run recordings."
	}

	return barChartLabeled(
		"Peak OS threads with 512 calls in flight",
		sub,
		"peak OS threads",
		[]string{primaryLabel, "linux amd64 VM, 4 vCPU"},
		series,
		labels,
		false, func(v float64) string { return fmt.Sprintf("%.0f", v) })
}

// pressureSamples collects every ThreadPressure sample for transport across all
// calibrated duration labels ("10000000it-7105us", "10000000it-7112us", ...).
// Isolated single-count processes calibrate independently, so samples from one
// recording may sit under slightly different calibrated names.
func pressureSamples(m map[string][]benchfile.Sample, transport string) []benchfile.Sample {
	var names []string
	for name := range m {
		if (strings.HasPrefix(name, "BenchmarkThreadPressure/10000000it-") ||
			strings.HasPrefix(name, "BenchmarkThreadPressure/10000000it/")) &&
			strings.Contains(name, "/"+transport+"/") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var out []benchfile.Sample
	for _, name := range names {
		out = append(out, m[name]...)
	}
	return out
}

// ---------------------------------------------------------------------------

// galleryCharts loads every certified file the gallery draws from and returns
// the SVGs by file name.
func galleryCharts() map[string]string {
	darwin := mustLoad(mustOne(darwinResultsDir, "darwin-*.txt"))
	// SemCgo is recorded on Linux only.
	pressure := func(dir, arm string) map[string][]benchfile.Sample {
		return mustLoad(mustOne(dir, "threads-"+arm+"-*.txt"))
	}

	vm := func(name string) map[string][]benchfile.Sample { return mustLoad(filepath.Join(vmResultsDir, name)) }
	mainBefore, mainAfter := vm("main-before.txt"), vm("main-after.txt")
	scRaw, scBefore, scAfter := vm("scaling-rawcgo.txt"), vm("scaling-gusset-before.txt"), vm("scaling-gusset-after.txt")
	thRaw, thBefore, thAfter := vm("threads-rawcgo.txt"), vm("threads-gusset-before.txt"), vm("threads-gusset-after.txt")

	concs := discoverConcurrencies(scRaw)
	return map[string]string{
		"darwin-suite.svg":    darwinSuiteChart(darwin),
		"vm-suite.svg":        vmSuiteChart(mainBefore, mainAfter),
		"vm-scaling-time.svg": scalingTimeChart(scRaw, scBefore, scAfter, concs),
		"vm-threads.svg":      scalingThreadsChart(scRaw, scBefore, scAfter, concs),
		"vm-memory.svg": memChart(scRaw, nil, scAfter, concs,
			"Peak resident memory under the same load (4 vCPU Linux VM)",
			"Measured with ps(1), not derived from a stack size. The thread cost is mostly not a memory cost."),
		"thread-pressure.svg": pressureChart(pressure(resultsDir, "rawcgo"), pressure(resultsDir, "gusset"),
			thRaw, thBefore, thAfter),
		"thread-pressure-linux-amd64.svg": pressureChartWithBaselines("linux amd64, 4 vCPU",
			pressure(linuxCrossoverDir, "rawcgo"), pressure(linuxCrossoverDir, "semcgo"), pressure(linuxCrossoverDir, "gusset"),
			thRaw, thBefore, thAfter),
	}
}
