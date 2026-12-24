// Command benchplot renders the adoption charts in docs/ from committed
// benchmark output.
//
// Same contract as tools/benchdoc, for the same reason: a chart is a
// performance claim, and a hand-drawn one is a claim with nothing behind it.
// Every number here is read out of bench/results/, so a chart cannot drift from
// the data it describes, and `-check` fails CI when the committed SVGs no
// longer match the committed measurements.
//
//	go run ./tools/benchplot          # regenerate docs/img/*.svg
//	go run ./tools/benchplot -check   # fail if they are stale
package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/cliexit"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

const (
	resultsDir        = "bench/results/crossover"
	linuxCrossoverDir = "bench/results/crossover/linux-amd64"
	outDir            = "docs/img"

	// The adoption guide's measured tables, generated from the same medians as
	// the charts that sit beside them. tools/internal/docblock owns the marker
	// mechanics, shared with tools/benchdoc.
	docPath      = "docs/choosing.md"
	docBlockName = "BENCHPLOT"
)

// median of one metric across a benchmark's repetitions.
//
// Median, not mean: these runs include thread-creation and scheduler effects
// with long tails, and one unlucky repetition should not move the chart.
func median(samples []benchfile.Sample, unit string) (float64, bool) {
	var vs []float64
	for _, s := range samples {
		if v, ok := s[unit]; ok {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return 0, false
	}
	slices.Sort(vs)
	n := len(vs)
	if n%2 == 1 {
		return vs[n/2], true
	}
	return (vs[n/2-1] + vs[n/2]) / 2, true
}

func mustMedian(m map[string][]benchfile.Sample, name, unit string) float64 {
	s, ok := m[name]
	if !ok {
		fatal(fmt.Errorf("benchmark %q not present in the committed results; "+
			"run `make bench-crossover` and `make bench-scaling`", name))
	}
	v, ok := median(s, unit)
	if !ok {
		fatal(fmt.Errorf("benchmark %q has no %q metric", name, unit))
	}
	return v
}

// ---------------------------------------------------------------------------
// Minimal SVG chart primitives.
//
// Hand-rolled rather than pulling in a plotting library: this is three charts,
// and R-whatever-number-we-are-on says a new dependency needs a reason. An
// explicit light card background rather than a transparent one, because these
// render in Markdown on both light and dark themes and a transparent chart with
// dark axes disappears on one of them.
// ---------------------------------------------------------------------------

type chart struct {
	w, h                   int
	padL, padR, padT, padB int
	b                      strings.Builder
}

const (
	colText  = "#1f2328"
	colMuted = "#57606a"
	colGrid  = "#d8dee4"
	// Transport colours, used consistently wherever a chart compares transports.
	colRaw  = "#cf222e" // blocking cgo
	colSem  = "#1a7f37" // semaphore-bounded cgo
	colGus  = "#0969da" // Gusset
	colPure = "#8250df" // pure Go
	colIPC  = "#9a6700" // out-of-process pipe IPC
	// Load-shape colours, for the crossover chart. Deliberately *not* the
	// transport colours: both of its lines are Gusset-over-cgo ratios, so
	// reusing red and blue there would have the same two colours meaning
	// "transport" on one chart and "load shape" on another.
	colSerial = "#bc4c00"
	colPar    = "#0969da"
	colMark   = "#8250df"
)

func newChart(w, h int, title, sub string) *chart {
	c := &chart{w: w, h: h, padL: 78, padR: 34, padT: 58, padB: 52}
	fmt.Fprintf(&c.b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" font-family="-apple-system,Segoe UI,Helvetica,Arial,sans-serif">`, w, h, w, h)
	fmt.Fprintf(&c.b, `<rect width="%d" height="%d" fill="#ffffff" rx="6"/>`, w, h)
	fmt.Fprintf(&c.b, `<text x="%d" y="24" font-size="15" font-weight="600" fill="%s">%s</text>`, c.padL-48, colText, esc(title))
	fmt.Fprintf(&c.b, `<text x="%d" y="42" font-size="11.5" fill="%s">%s</text>`, c.padL-48, colMuted, esc(sub))
	return c
}

func (c *chart) plotW() int { return c.w - c.padL - c.padR }
func (c *chart) plotH() int { return c.h - c.padT - c.padB }

// xy maps a unit-square point (0..1) into plot pixels, y inverted.
func (c *chart) xy(fx, fy float64) (float64, float64) {
	return float64(c.padL) + fx*float64(c.plotW()),
		float64(c.padT) + (1-fy)*float64(c.plotH())
}

func (c *chart) gridY(fy float64, label string, emphasis bool) {
	x0, y := c.xy(0, fy)
	x1, _ := c.xy(1, fy)
	stroke, dash := colGrid, `stroke-dasharray="3 3"`
	if emphasis {
		stroke, dash = colMark, `stroke-dasharray="6 4"`
	}
	fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1" %s/>`, x0, y, x1, y, stroke, dash)
	fill := colMuted
	if emphasis {
		fill = colMark
	}
	fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11" text-anchor="end" fill="%s">%s</text>`, x0-8, y+4, fill, esc(label))
}

func (c *chart) xTick(fx float64, label string) {
	x, y := c.xy(fx, 0)
	fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"/>`, x, y, x, y+5, colGrid)
	fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11" text-anchor="middle" fill="%s">%s</text>`, x, y+19, colMuted, esc(label))
}

func (c *chart) axes(xLabel, yLabel string) {
	x0, y0 := c.xy(0, 0)
	x1, _ := c.xy(1, 0)
	_, y1 := c.xy(0, 1)
	fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.3"/>`, x0, y0, x1, y0, colMuted)
	fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.3"/>`, x0, y0, x0, y1, colMuted)
	fmt.Fprintf(&c.b, `<text x="%.1f" y="%d" font-size="11.5" text-anchor="middle" fill="%s">%s</text>`,
		(x0+x1)/2, c.h-8, colMuted, esc(xLabel))
	fmt.Fprintf(&c.b, `<text transform="translate(16,%.1f) rotate(-90)" font-size="11.5" text-anchor="middle" fill="%s">%s</text>`,
		(y0+y1)/2, colMuted, esc(yLabel))
}

// whisker is a vertical dispersion bar in unit-square plot coordinates.
type whisker struct {
	fx float64
	lo float64
	hi float64
}

func (c *chart) whiskers(ws []whisker, col string) {
	if len(ws) == 0 {
		return
	}
	fmt.Fprintf(&c.b, `<g class="whisker" stroke="%s" stroke-width="1.3" stroke-opacity="0.7">`, col)
	const capHalf = 3.5
	for _, w := range ws {
		lo := max(0.0, min(1.0, w.lo))
		hi := max(0.0, min(1.0, w.hi))
		if hi <= lo {
			continue
		}
		x, yLo := c.xy(w.fx, lo)
		_, yHi := c.xy(w.fx, hi)
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, x, yLo, x, yHi)
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, x-capHalf, yLo, x+capHalf, yLo)
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f"/>`, x-capHalf, yHi, x+capHalf, yHi)
	}
	c.b.WriteString(`</g>`)
}

func summaryBounds(sum statSummary, st sampleStats) (lo, hi float64, ok bool) {
	if sum.hasCI() {
		return sum.lo, sum.hi, true
	}
	if st.count >= 2 {
		return st.min, st.max, true
	}
	return 0, 0, false
}

func ratioBounds(numSum, denSum statSummary, numSt, denSt sampleStats) (lo, hi float64, ok bool) {
	nLo, nHi, nOK := summaryBounds(numSum, numSt)
	dLo, dHi, dOK := summaryBounds(denSum, denSt)
	if !nOK || !dOK || dLo <= 0 || dHi <= 0 {
		return 0, 0, false
	}
	return nLo / dHi, nHi / dLo, true
}

func (c *chart) series(pts [][2]float64, col string) {
	var d strings.Builder
	for i, p := range pts {
		x, y := c.xy(p[0], p[1])
		if i == 0 {
			fmt.Fprintf(&d, "M%.1f %.1f", x, y)
		} else {
			fmt.Fprintf(&d, " L%.1f %.1f", x, y)
		}
	}
	fmt.Fprintf(&c.b, `<path d="%s" fill="none" stroke="%s" stroke-width="2.4" stroke-linejoin="round"/>`, d.String(), col)
	for _, p := range pts {
		x, y := c.xy(p[0], p[1])
		fmt.Fprintf(&c.b, `<circle cx="%.1f" cy="%.1f" r="3.6" fill="%s"/>`, x, y, col)
	}
}

// legend draws a key inside the top-right of the plot area.
//
// Replaces labelling the last point of each line: at the right-hand edge the
// two series converge, so end labels landed on top of each other exactly where
// the chart is most interesting.
func (c *chart) legend(entries [][2]string) {
	c.legendAt(entries, true)
}

func (c *chart) legendLeft(entries [][2]string) {
	c.legendAt(entries, false)
}

func (c *chart) legendAt(entries [][2]string, right bool) {
	boxW := 0.0
	for _, e := range entries {
		if w := 36 + float64(len(e[1]))*6.5; w > boxW {
			boxW = w
		}
	}
	boxH := float64(len(entries))*18 + 10
	var bx, by float64
	if right {
		x, y := c.xy(1, 1)
		bx, by = x-boxW-10, y+6
	} else {
		x, y := c.xy(0, 1)
		bx, by = x+10, y+6
	}
	fmt.Fprintf(&c.b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#ffffff" fill-opacity="0.92" stroke="%s" rx="4"/>`,
		bx, by, boxW, boxH, colGrid)
	for i, e := range entries {
		ly := by + 17 + float64(i)*18
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2.6"/>`,
			bx+7, ly-4, bx+21, ly-4, e[0])
		fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11.5" fill="%s">%s</text>`, bx+27, ly, colText, esc(e[1]))
	}
}

// note writes an annotation at unit-square coordinates.
func (c *chart) note(fx, fy float64, text, col string) {
	x, y := c.xy(fx, fy)
	fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11" fill="%s">%s</text>`, x, y, col, esc(text))
}

func (c *chart) pointLabel(fx, fy float64, text, col string, dy float64) {
	x, y := c.xy(fx, fy)
	fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="middle" fill="%s">%s</text>`, x, y+dy, col, esc(text))
}

func (c *chart) done() string { c.b.WriteString("</svg>"); return c.b.String() }

func esc(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// ---------------------------------------------------------------------------
// Charts
// ---------------------------------------------------------------------------

// workPoint is one work size in the crossover sweep.
//
// Identified by iteration count, not by the name fragment. Each sub-benchmark
// calibrates its own wall-clock label on the machine that runs it, so the
// serial and parallel arms of the same work size carry different durations in
// their names ("1000it-708ns" against "1000it-750ns"). The iteration count is
// the thing that is actually equal on both sides.
type workPoint struct {
	iters int
	label string
}

// findByIters resolves the benchmark under prefix that ran this iteration
// count, whether calibrated ("1000it-708ns") or uncalibrated ("1000it").
func findByIters(m map[string][]benchfile.Sample, prefix string, iters int) string {
	if iters == 0 {
		if _, ok := m[prefix+"noop"]; ok {
			return prefix + "noop"
		}
		return ""
	}
	exact := prefix + strconv.Itoa(iters) + "it"
	if _, ok := m[exact]; ok {
		return exact
	}
	want := strconv.Itoa(iters) + "it-"
	for name := range m {
		if strings.HasPrefix(name, prefix) && strings.HasPrefix(strings.TrimPrefix(name, prefix), want) {
			return name
		}
	}
	return ""
}

// hasTransport reports whether every work size in works has a sample under prefix.
func hasTransport(m map[string][]benchfile.Sample, prefix string, works []workPoint) bool {
	if len(works) == 0 {
		return false
	}
	for _, w := range works {
		if findByIters(m, prefix, w.iters) == "" {
			return false
		}
	}
	return true
}

// mergeSamples combines sample maps from multiple recording files (e.g.
// transport-*.txt and isolate-*.txt) without mutating the inputs.
func mergeSamples(sets ...map[string][]benchfile.Sample) map[string][]benchfile.Sample {
	out := map[string][]benchfile.Sample{}
	for _, m := range sets {
		maps.Copy(out, m)
	}
	return out
}

func medianByIters(m map[string][]benchfile.Sample, prefix string, iters int, unit string) float64 {
	name := findByIters(m, prefix, iters)
	if name == "" {
		fatal(fmt.Errorf("no benchmark under %q for %d iterations in the committed results; "+
			"run `make bench-crossover`", prefix, iters))
	}
	return mustMedian(m, name, unit)
}

// serialFloor is how far below 1.0 the serial Gusset ÷ blocking-cgo ratio may
// fall before the run is treated as contaminated rather than surprising.
//
// Serial Gusset runs the identical Rust loop *plus* a semaphore, a submit, a
// worker dispatch, a pipe write and a netpoller wake, so the ratio is bounded
// below by roughly 1. Some slack is real — the Rust worker and the parked caller
// can land on differently boosted cores — but a serial ratio of 0.26 is not a
// discovery about the transport.
const serialFloor = 0.8

// checkTransportOrdering refuses to chart a run in which serial blocking cgo
// came out slower than serial Gusset on the same work.
//
// The arms run as separate processes, which is what makes the thread numbers
// honest and also what lets an unrelated load spike land on one arm and not the
// other. That failure is invisible in the raw file: every sample in the affected
// arm is uniformly wrong, so the spread stays tight and the median looks
// authoritative. A spread check cannot catch it; comparing the arms against an
// ordering the transport guarantees can.
//
// Observed, which is why this exists: a regeneration run that overlapped an
// unrelated fuzzer reported blocking cgo at 2.98 ms against Gusset's 764 µs for
// the same loop — a chart showing Gusset 3.9x *faster* than the call it wraps.
func checkTransportOrdering(m map[string][]benchfile.Sample, works []workPoint) error {
	for _, w := range works {
		sr := medianByIters(m, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		sg := medianByIters(m, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		ratio := sg / sr
		if ratio < serialFloor {
			return fmt.Errorf(
				"serial Gusset measured %.2fx blocking cgo at %s (%.0f ns vs %.0f ns), which the "+
					"transport cannot do: Gusset runs the same Rust loop plus the boundary. The "+
					"blocking-cgo arm was measured under load the Gusset arm did not see; re-run "+
					"`make bench-crossover` on an idle machine rather than charting this",
				ratio, w.label, sg, sr)
		}
	}
	return nil
}

// calibrationTolerance is how far two arms' calibrations of the identical Rust
// loop may differ before the run is treated as contaminated.
//
// Each benchmark name carries a live measurement: bench/seed/go's calibrate()
// times rs_spin at that iteration count and puts the result in the name, so
// BenchmarkCrossoverSerial/RawCgo/1000000it-709us is an arm reporting that a
// million iterations took 709 µs on the machine it ran on. It takes the *minimum
// of five* attempts, which is what makes the signal strong: transient noise is
// discarded by construction, so a minimum that is 20% high means the machine was
// saturated through all five.
//
// 10% is wide enough for thermal drift between arms recorded minutes apart and
// narrow enough to catch what was observed: a clean machine calibrated 728 µs
// where a contaminated arm called the same loop 875 µs.
const calibrationTolerance = 0.10

// checkCalibrationAgreement refuses a dataset whose arms disagree about how long
// an identical, deterministic Rust loop takes.
//
// This is the check that was staring at the previous version of this file and
// got worked around instead of read. findByIters and medianByIters exist
// precisely because the arms' names disagreed — they resolve a benchmark by
// iteration count "whatever duration its name was calibrated to". That
// divergence was not an inconvenience to route around. It was the contamination
// announcing itself in the data's own filenames.
func checkCalibrationAgreement(m map[string][]benchfile.Sample) error {
	// iters -> arm -> the interval the name pins the calibration to.
	byIters := map[int]map[string]calibration{}
	for name := range m {
		iters, c, ok := calibratedFromName(name)
		if !ok || iters == 0 {
			continue
		}
		if byIters[iters] == nil {
			byIters[iters] = map[string]calibration{}
		}
		byIters[iters][benchfile.Arm(name)] = c
	}

	iterList := make([]int, 0, len(byIters))
	for it := range byIters {
		iterList = append(iterList, it)
	}
	slices.Sort(iterList)

	for _, it := range iterList {
		arms := byIters[it]
		if len(arms) < 2 {
			continue
		}
		names := make([]string, 0, len(arms))
		for a := range arms {
			names = append(names, a)
		}
		slices.Sort(names)

		// Each name pins its arm's calibration to an interval, not a point:
		// label() formats with Duration.Microseconds(), which truncates, so
		// "10000it-6us" means [6, 7) µs. The arms are consistent when their
		// intervals share any value — and at small sizes they often differ by a
		// whole unit for no reason but rounding. Comparing the printed numbers
		// instead of the intervals makes an identical 6.9 µs loop look like a
		// 17% disagreement, which is a check that fails honest data.
		loArm, hiArm := names[0], names[0]
		for _, a := range names {
			if arms[a].lo > arms[loArm].lo {
				loArm = a // highest lower bound
			}
			if arms[a].hi < arms[hiArm].hi {
				hiArm = a // lowest upper bound
			}
		}
		loMax, hiMin := arms[loArm].lo, arms[hiArm].hi
		if loMax <= hiMin || hiMin <= 0 {
			continue // the intervals overlap: no arm contradicts another
		}
		if spread := loMax/hiMin - 1; spread > calibrationTolerance {
			return fmt.Errorf(
				"arms disagree by %.0f%% about how long %d iterations of the same Rust loop "+
					"take: %s calibrated %s, %s calibrated %s. The loop is deterministic, so "+
					"the arms did not run on the same machine conditions and their timings "+
					"cannot be compared. Re-record with `make bench-crossover`",
				spread*100, it,
				hiArm, humanNanos(arms[hiArm].lo), loArm, humanNanos(arms[loArm].lo))
		}
	}
	return nil
}

// calibration is the interval a benchmark name pins its arm's measurement to.
// The name carries a truncated value, so "705us" means [705, 706) µs.
type calibration struct{ lo, hi float64 }

// calibratedFromName pulls the iteration count and the calibrated duration back
// out of a name like "BenchmarkCrossoverSerial/RawCgo/1000000it-709us".
func calibratedFromName(name string) (iters int, c calibration, ok bool) {
	frag := name[strings.LastIndex(name, "/")+1:]
	countStr, durStr, found := strings.Cut(frag, "it-")
	if !found {
		return 0, calibration{}, false
	}
	iters, err := strconv.Atoi(countStr)
	if err != nil {
		return 0, calibration{}, false
	}
	var unit float64
	switch {
	case strings.HasSuffix(durStr, "ns"):
		unit = 1
		durStr = strings.TrimSuffix(durStr, "ns")
	case strings.HasSuffix(durStr, "us"):
		unit = 1000
		durStr = strings.TrimSuffix(durStr, "us")
	default:
		return 0, calibration{}, false
	}
	v, err := strconv.ParseFloat(durStr, 64)
	if err != nil {
		return 0, calibration{}, false
	}
	// [v, v+1) in the printed unit, because label() truncates.
	return iters, calibration{lo: v * unit, hi: (v + 1) * unit}, true
}

func humanNanos(ns float64) string {
	if ns >= 1000 {
		return fmt.Sprintf("%.0fµs", ns/1000)
	}
	return fmt.Sprintf("%.0fns", ns)
}

// mustLoad parses a results file and refuses it unless it carries proof of the
// conditions it was recorded under.
func mustLoad(path string) map[string][]benchfile.Sample {
	return mustLoadFile(path).ByName
}

// mustLoadFile is mustLoad for a caller that needs more than the samples, such
// as the GOMAXPROCS the rows carry.
func mustLoadFile(path string) *benchfile.File {
	f, err := benchfile.Parse(path)
	if err != nil {
		fatal(err)
	}
	if err := f.RequireProvenance(); err != nil {
		fatal(err)
	}
	return f
}

// crossoverChart plots each transport's cost as a multiple of blocking cgo's,
// against how much work each call does.
//
// The ratio is the useful quantity, not either absolute time: an adopter is
// deciding what the transport costs them relative to raw cgo, and that is a
// percentage of their own workload. The 1× line is drawn because crossing it is
// the whole point — below it, the compared transport is faster than raw cgo.
func crossoverChart(m map[string][]benchfile.Sample, works []workPoint) string {
	return crossoverChartWithTitle(m, works,
		"What each transport costs relative to blocking cgo, by work per call")
}

// crossoverChartWithTitle is crossoverChart for a second platform, whose title
// has to say which one it is.
func crossoverChartWithTitle(m map[string][]benchfile.Sample, works []workPoint, title string) string {
	hasPure := hasTransport(m, "BenchmarkCrossoverSerial/PureGo/", works)
	hasSem := hasTransport(m, "BenchmarkCrossoverParallel/SemCgo/", works)
	hasIPC := hasTransport(m, "BenchmarkCrossoverSerial/IsolateIPC/", works)

	sub := "Transport ÷ one blocking cgo call, same rs_spin loop on every arm. Lower is better; 1× is break-even."
	if !hasPure && !hasSem && !hasIPC {
		sub = "Gusset ÷ one blocking cgo call, same Rust loop on both sides. Lower is better; 1× is break-even."
	}
	c := newChart(820, 450, title, sub)

	lo, hi := 0.5, 4000.0
	type ratioPoint struct {
		fx      float64
		sGus    float64
		sGusLo  float64
		sGusHi  float64
		sGusOK  bool
		pGus    float64
		pGusLo  float64
		pGusHi  float64
		pGusOK  bool
		sPure   float64
		sPureLo float64
		sPureHi float64
		sPureOK bool
		pSem    float64
		pSemLo  float64
		pSemHi  float64
		pSemOK  bool
		sIPC    float64
		sIPCLo  float64
		sIPCHi  float64
		sIPCOK  bool
	}
	pts := make([]ratioPoint, len(works))
	for i, w := range works {
		fx := float64(i) / float64(len(works)-1)
		srSum := summarizeByIters(m, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		sgSum := summarizeByIters(m, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		prSum := summarizeByIters(m, "BenchmarkCrossoverParallel/RawCgo/", w.iters, "ns/op")
		pgSum := summarizeByIters(m, "BenchmarkCrossoverParallel/Gusset/", w.iters, "ns/op")
		_, srSt := statsByIters(m, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		_, sgSt := statsByIters(m, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		_, prSt := statsByIters(m, "BenchmarkCrossoverParallel/RawCgo/", w.iters, "ns/op")
		_, pgSt := statsByIters(m, "BenchmarkCrossoverParallel/Gusset/", w.iters, "ns/op")
		rp := ratioPoint{
			fx:   fx,
			sGus: sgSum.median / srSum.median,
			pGus: pgSum.median / prSum.median,
		}
		rp.sGusLo, rp.sGusHi, rp.sGusOK = ratioBounds(sgSum, srSum, sgSt, srSt)
		rp.pGusLo, rp.pGusHi, rp.pGusOK = ratioBounds(pgSum, prSum, pgSt, prSt)
		if hasPure {
			spSum := summarizeByIters(m, "BenchmarkCrossoverSerial/PureGo/", w.iters, "ns/op")
			_, spSt := statsByIters(m, "BenchmarkCrossoverSerial/PureGo/", w.iters, "ns/op")
			rp.sPure = spSum.median / srSum.median
			rp.sPureLo, rp.sPureHi, rp.sPureOK = ratioBounds(spSum, srSum, spSt, srSt)
			for rp.sPure < lo {
				lo /= 10
			}
		}
		if hasSem {
			psSum := summarizeByIters(m, "BenchmarkCrossoverParallel/SemCgo/", w.iters, "ns/op")
			_, psSt := statsByIters(m, "BenchmarkCrossoverParallel/SemCgo/", w.iters, "ns/op")
			rp.pSem = psSum.median / prSum.median
			rp.pSemLo, rp.pSemHi, rp.pSemOK = ratioBounds(psSum, prSum, psSt, prSt)
		}
		if hasIPC {
			siSum := summarizeByIters(m, "BenchmarkCrossoverSerial/IsolateIPC/", w.iters, "ns/op")
			_, siSt := statsByIters(m, "BenchmarkCrossoverSerial/IsolateIPC/", w.iters, "ns/op")
			rp.sIPC = siSum.median / srSum.median
			rp.sIPCLo, rp.sIPCHi, rp.sIPCOK = ratioBounds(siSum, srSum, siSt, srSt)
			for rp.sIPC > hi {
				hi *= 10
			}
		}
		for rp.sGus > hi || rp.pGus > hi {
			hi *= 10
		}
		pts[i] = rp
	}

	logRatio := func(r float64) float64 {
		a, b := math.Log10(lo), math.Log10(hi)
		return (math.Log10(r) - a) / (b - a)
	}

	// Draw decade gridlines covering [lo, hi], always including 1×.
	for _, g := range []float64{0.001, 0.01, 0.1, 0.5, 1, 10, 100, 1000, 10000, 100000} {
		if g == 0.5 && lo < 0.2 {
			continue
		}
		if g >= lo*0.99 && g <= hi*1.01 {
			c.gridY(logRatio(g), fmt.Sprintf("%g×", g), g == 1)
		}
	}
	c.axes("work per call", "transport ÷ blocking cgo")

	var serialGus, parGus, serialPure, parSem, serialIPC [][2]float64
	var serialGusW, parGusW, serialPureW, parSemW, serialIPCW []whisker
	for i, w := range works {
		rp := pts[i]
		c.xTick(rp.fx, w.label)
		serialGus = append(serialGus, [2]float64{rp.fx, logRatio(rp.sGus)})
		parGus = append(parGus, [2]float64{rp.fx, logRatio(rp.pGus)})
		if rp.sGusOK {
			serialGusW = append(serialGusW, whisker{rp.fx, logRatio(rp.sGusLo), logRatio(rp.sGusHi)})
		}
		if rp.pGusOK {
			parGusW = append(parGusW, whisker{rp.fx, logRatio(rp.pGusLo), logRatio(rp.pGusHi)})
		}
		if hasPure {
			serialPure = append(serialPure, [2]float64{rp.fx, logRatio(rp.sPure)})
			if rp.sPureOK {
				serialPureW = append(serialPureW, whisker{rp.fx, logRatio(rp.sPureLo), logRatio(rp.sPureHi)})
			}
		}
		if hasSem {
			parSem = append(parSem, [2]float64{rp.fx, logRatio(rp.pSem)})
			if rp.pSemOK {
				parSemW = append(parSemW, whisker{rp.fx, logRatio(rp.pSemLo), logRatio(rp.pSemHi)})
			}
		}
		if hasIPC {
			serialIPC = append(serialIPC, [2]float64{rp.fx, logRatio(rp.sIPC)})
			if rp.sIPCOK {
				serialIPCW = append(serialIPCW, whisker{rp.fx, logRatio(rp.sIPCLo), logRatio(rp.sIPCHi)})
			}
		}
		// Label the last two work sizes: that is the crossover region, and it
		// is where a reader needs the number rather than the shape. Place the
		// higher ratio's label above its point and the lower ratio's below so
		// the two labels never collide with the opposite curve.
		if i >= len(works)-2 {
			sDy, pDy := -11.0, 19.0
			if rp.pGus > rp.sGus {
				sDy, pDy = 19.0, -11.0
			}
			c.pointLabel(rp.fx, logRatio(rp.sGus), ratioLabel(rp.sGus), colSerial, sDy)
			c.pointLabel(rp.fx, logRatio(rp.pGus), ratioLabel(rp.pGus), colPar, pDy)
		}
	}

	var legend [][2]string
	if hasIPC {
		c.whiskers(serialIPCW, colIPC)
		c.series(serialIPC, colIPC)
		legend = append(legend, [2]string{colIPC, "IsolateIPC (serial)"})
	}
	c.whiskers(serialGusW, colSerial)
	c.series(serialGus, colSerial)
	legend = append(legend, [2]string{colSerial, "Gusset (serial)"})
	c.whiskers(parGusW, colPar)
	c.series(parGus, colPar)
	legend = append(legend, [2]string{colPar, "Gusset (parallel)"})
	if hasSem {
		c.whiskers(parSemW, colSem)
		c.series(parSem, colSem)
		legend = append(legend, [2]string{colSem, "SemCgo (parallel)"})
	}
	if hasPure {
		c.whiskers(serialPureW, colPure)
		c.series(serialPure, colPure)
		legend = append(legend, [2]string{colPure, "PureGo (serial)"})
	}
	c.legend(legend)
	noteX, noteY := 0.015, 0.66
	if lo < 0.2 {
		noteX, noteY = 0.24, 0.40
	}
	c.note(noteX, logRatio(noteY), "faster than raw cgo below 1×", colMark)
	return c.done()
}

// ratioLabel renders a ratio the way a reader would say it out loud.
//
// Rounding goes through clearRound, so a label never reads as a tie with a bar
// its value is on one side of: 1.002 is "+0.2%", not "+0%", and 1.099 is
// "+9.9%", not "+10%".
func ratioLabel(r float64) string {
	switch {
	case r >= crossoverTight:
		return clearRound(r, 2, ratioBars...) + "×"
	case r >= 1:
		return "+" + clearRound((r-1)*100, 0, 0, (crossoverTight-1)*100) + "%"
	default:
		return "−" + clearRound((1-r)*100, 0, 0) + "%"
	}
}

// ratioBars are the values a printed ratio is read against: Gusset ahead of raw
// cgo below 1, and the two limits the crossover table reports.
var ratioBars = []float64{1, crossoverTight, crossoverLoose}

// clearRound formats v with at least minDigits decimals, adding decimals until
// the printed number is on the same side of every bar as v, and equal to a bar
// only when v is. A fixed two-decimal format printed 0.998 as "1.00" (a win
// shown as a tie), 1.104 as "1.10" (over the bar shown as on it) and 1.099 as
// "1.10" (under shown as on). The digits are capped: past the last, the
// shortest exact form is used, which is on the right side by construction.
func clearRound(v float64, minDigits int, bars ...float64) string {
	const maxDigits = 6
	for d := minDigits; d <= maxDigits; d++ {
		s := strconv.FormatFloat(v, 'f', d, 64)
		printed, err := strconv.ParseFloat(s, 64)
		if err == nil && sameSides(v, printed, bars) {
			return s
		}
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// sameSides reports whether a and b compare identically against every bar.
func sameSides(a, b float64, bars []float64) bool {
	for _, bar := range bars {
		if (a < bar) != (b < bar) || (a > bar) != (b > bar) {
			return false
		}
	}
	return true
}

// threadChart plots peak OS threads against in-flight call count.
//
// This is the failure the library exists to prevent, and it is a *shape*: raw
// blocking cgo tracks concurrency, while SemCgo and Gusset track the pool.
func threadChart(raw, sem, gus map[string][]benchfile.Sample, concs []int) string {
	c := newChart(760, 420,
		"OS threads under concurrent in-flight calls",
		"Each call does ~7 ms of Rust work. One transport per process — Go never destroys a thread.")

	maxY := 0.0
	for _, n := range concs {
		for _, p := range []struct {
			m   map[string][]benchfile.Sample
			pre string
		}{{raw, "RawCgo"}, {sem, "SemCgo"}, {gus, "Gusset"}} {
			if p.m == nil {
				continue
			}
			name := fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", p.pre, n)
			if s, ok := p.m[name]; ok {
				sum := summarize(s, "peakThreads")
				if sum.ok {
					if sum.median > maxY {
						maxY = sum.median
					}
					if sum.hasCI() && sum.hi > maxY {
						maxY = sum.hi
					} else if st, ok := computeStats(s, "peakThreads"); ok && st.max > maxY {
						maxY = st.max
					}
				}
			}
		}
	}
	step := niceStep(maxY * 1.15 / 4)
	if step < 10 {
		step = 10
	}
	maxY = step * math.Ceil(maxY*1.15/step)

	for v := 0.0; v <= maxY*1.0001; v += step {
		c.gridY(v/maxY, fmt.Sprintf("%.0f", v), false)
	}
	c.axes("concurrent in-flight calls", "peak OS threads")

	var rawPts, semPts, gusPts [][2]float64
	var rawW, semW, gusW []whisker
	for i, n := range concs {
		fx := float64(i) / float64(len(concs)-1)
		c.xTick(fx, strconv.Itoa(n))
		rName := fmt.Sprintf("BenchmarkThreadScaling/RawCgo/conc%d", n)
		gName := fmt.Sprintf("BenchmarkThreadScaling/Gusset/conc%d", n)
		rSum := mustSummarize(raw, rName, "peakThreads")
		gSum := mustSummarize(gus, gName, "peakThreads")
		rSt := mustStats(raw, rName, "peakThreads")
		gSt := mustStats(gus, gName, "peakThreads")
		rawPts = append(rawPts, [2]float64{fx, rSum.median / maxY})
		gusPts = append(gusPts, [2]float64{fx, gSum.median / maxY})
		rLabelY := rSum.median
		if lo, hi, ok := summaryBounds(rSum, rSt); ok {
			rawW = append(rawW, whisker{fx, lo / maxY, hi / maxY})
			rLabelY = hi
		}
		if lo, hi, ok := summaryBounds(gSum, gSt); ok {
			gusW = append(gusW, whisker{fx, lo / maxY, hi / maxY})
		}
		c.pointLabel(fx, rLabelY/maxY, fmt.Sprintf("%.0f", rSum.median), colRaw, -10)
		if sem != nil {
			sName := fmt.Sprintf("BenchmarkThreadScaling/SemCgo/conc%d", n)
			sSum := mustSummarize(sem, sName, "peakThreads")
			sSt := mustStats(sem, sName, "peakThreads")
			semPts = append(semPts, [2]float64{fx, sSum.median / maxY})
			sLabelY := sSum.median
			if lo, hi, ok := summaryBounds(sSum, sSt); ok {
				semW = append(semW, whisker{fx, lo / maxY, hi / maxY})
				sLabelY = hi
			}
			c.pointLabel(fx, sLabelY/maxY, fmt.Sprintf("%.0f", sSum.median), colSem, -10)
			c.pointLabel(fx, gSum.median/maxY, fmt.Sprintf("%.0f", gSum.median), colGus, 18)
		} else {
			c.pointLabel(fx, gSum.median/maxY, fmt.Sprintf("%.0f", gSum.median), colGus, 18)
		}
	}
	c.whiskers(rawW, colRaw)
	c.series(rawPts, colRaw)
	if sem != nil {
		c.whiskers(semW, colSem)
		c.series(semPts, colSem)
	}
	c.whiskers(gusW, colGus)
	c.series(gusPts, colGus)
	legend := [][2]string{{colRaw, "blocking cgo"}}
	if sem != nil {
		legend = append(legend, [2]string{colSem, "SemCgo (channel semaphore)"})
	}
	legend = append(legend, [2]string{colGus, "Gusset"})
	c.legendLeft(legend)
	return c.done()
}

// memChart plots peak resident memory against in-flight call count.
//
// Included precisely because it is the *unimpressive* chart. Thread explosion
// is usually sold as a memory problem, and measured here it is not much of one:
// the resident gap at 2048 in-flight calls is tens of megabytes, not gigabytes.
// The cost is the thread count itself — scheduler pressure, creation latency,
// and Go's 10,000-thread ceiling — so showing the modest memory curve next to
// the steep thread curve is what keeps the claim honest.
func memChart(raw, sem, gus map[string][]benchfile.Sample, concs []int, title, sub string) string {
	c := newChart(760, 400, title, sub)

	maxY := 0.0
	for _, n := range concs {
		for _, p := range []struct {
			m   map[string][]benchfile.Sample
			pre string
		}{{raw, "RawCgo"}, {sem, "SemCgo"}, {gus, "Gusset"}} {
			if p.m == nil {
				continue
			}
			name := fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", p.pre, n)
			if s, ok := p.m[name]; ok {
				sum := summarize(s, "peakRSSmib")
				if sum.ok {
					if sum.median > maxY {
						maxY = sum.median
					}
					if sum.hasCI() && sum.hi > maxY {
						maxY = sum.hi
					} else if st, ok := computeStats(s, "peakRSSmib"); ok && st.max > maxY {
						maxY = st.max
					}
				}
			}
		}
	}
	maxY = math.Ceil(maxY/10) * 10
	if maxY < 10 {
		maxY = 10
	}

	for v := 0.0; v <= maxY; v += maxY / 4 {
		c.gridY(v/maxY, fmt.Sprintf("%.0f MiB", v), false)
	}
	c.axes("concurrent in-flight calls", "peak RSS")

	var rawPts, semPts, gusPts [][2]float64
	var rawW, semW, gusW []whisker
	for i, n := range concs {
		fx := float64(i) / float64(len(concs)-1)
		c.xTick(fx, strconv.Itoa(n))
		rName := fmt.Sprintf("BenchmarkThreadScaling/RawCgo/conc%d", n)
		gName := fmt.Sprintf("BenchmarkThreadScaling/Gusset/conc%d", n)
		rSum := mustSummarize(raw, rName, "peakRSSmib")
		gSum := mustSummarize(gus, gName, "peakRSSmib")
		rSt := mustStats(raw, rName, "peakRSSmib")
		gSt := mustStats(gus, gName, "peakRSSmib")
		rawPts = append(rawPts, [2]float64{fx, rSum.median / maxY})
		gusPts = append(gusPts, [2]float64{fx, gSum.median / maxY})
		if lo, hi, ok := summaryBounds(rSum, rSt); ok {
			rawW = append(rawW, whisker{fx, lo / maxY, hi / maxY})
		}
		if lo, hi, ok := summaryBounds(gSum, gSt); ok {
			gusW = append(gusW, whisker{fx, lo / maxY, hi / maxY})
		}
		if sem != nil {
			sName := fmt.Sprintf("BenchmarkThreadScaling/SemCgo/conc%d", n)
			sSum := mustSummarize(sem, sName, "peakRSSmib")
			sSt := mustStats(sem, sName, "peakRSSmib")
			semPts = append(semPts, [2]float64{fx, sSum.median / maxY})
			if lo, hi, ok := summaryBounds(sSum, sSt); ok {
				semW = append(semW, whisker{fx, lo / maxY, hi / maxY})
			}
		}
	}
	c.whiskers(rawW, colRaw)
	c.series(rawPts, colRaw)
	if sem != nil {
		c.whiskers(semW, colSem)
		c.series(semPts, colSem)
	}
	c.whiskers(gusW, colGus)
	c.series(gusPts, colGus)
	legend := [][2]string{{colRaw, "blocking cgo"}}
	if sem != nil {
		legend = append(legend, [2]string{colSem, "SemCgo (channel semaphore)"})
	}
	legend = append(legend, [2]string{colGus, "Gusset"})
	c.legendLeft(legend)
	return c.done()
}

// ---------------------------------------------------------------------------

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := cliexit.NewFlagSet("benchplot")
	check := fs.Bool("check", false, "fail if the committed charts are stale")
	usage := func(w io.Writer) {
		fs.SetOutput(w)
		fmt.Fprintln(w, "usage: benchplot [-check]")
		fs.PrintDefaults()
	}
	help, err := cliexit.ParseFlags(fs, args, stdout, usage)
	if help {
		return cliexit.Clean
	}
	if err != nil {
		fmt.Fprintf(stderr, "benchplot: %v\n", err)
		usage(stderr)
		return cliexit.Code(err)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "benchplot: unexpected positional argument(s): %s\n", strings.Join(fs.Args(), " "))
		usage(stderr)
		return cliexit.Usage
	}

	// Two platforms, two directories: mustOne refuses to choose between two
	// recordings in one. Each is held to the same gates by loadPlatform.
	darwin := loadPlatform(resultsDir, "darwin/arm64")
	linux := loadPlatform(linuxCrossoverDir, "linux/amd64")

	simdMulti, simdNative, simdSSE2 := loadSIMDFiles()
	simdCopyIn := loadSIMDCopyInFile()

	files := map[string]string{
		"crossover.svg": crossoverChart(darwin.tm, darwin.works),
		"crossover-linux-amd64.svg": crossoverChartWithTitle(linux.tm, linux.works,
			"What each transport costs on Linux x86-64 relative to blocking cgo, by work per call"),
		"threads.svg":             threadChart(darwin.raw, darwin.sem, darwin.gus, darwin.concs),
		"threads-linux-amd64.svg": threadChart(linux.raw, linux.sem, linux.gus, linux.concs),
		"memory-linux-amd64.svg": memChart(linux.raw, linux.sem, linux.gus, linux.concs,
			"Peak resident memory under the same load (4 vCPU Linux x86-64)",
			"Measured with ps(1), not derived from a stack size. The thread cost is mostly not a memory cost."),
		"memory.svg": memChart(darwin.raw, darwin.sem, darwin.gus, darwin.concs,
			"Peak resident memory under the same load",
			"Measured with ps(1), not derived from a stack size. The thread cost is mostly not a memory cost."),
	}
	// The rest of the certified results: the main suite, the linux VM rounds,
	// ThreadPressure. See gallery.go.
	maps.Copy(files, galleryCharts())

	// The adoption guide's tables, from the same medians as the charts beside
	// them. They used to be typed in by hand: three recordings apart from the
	// data they described, quoting thread counts of 31/72/173/322 against a
	// measured 33/90/224/368 and a wall-clock ordering that had since reversed.
	// A reader cannot tell a stale hand-typed number from a fresh one, and
	// neither could `make docs-check`.
	stale := writeDocTables(*check, darwin, linux)

	simdBody := renderSIMDBlock(simdMulti, simdNative, simdSSE2)
	choosingSIMDBody := simdBody + renderSIMDTable(
		simdCopyIn,
		"**Per-call buffer allocation + copy-in (`GussetCopyIn`, AVX2).** Unlike `Gusset (copy)` above (which reuses one `Buffer`), `GussetCopyIn` allocates a fresh `Buffer`, copies input bytes, submits, waits, and frees on every call. Cells show `median (min–max)`.",
		"Gusset → Rust (zero-copy)",
	)
	if writeDocBlock(docPath, simdDocBlockName, choosingSIMDBody, *check) {
		stale = true
	}

	vmTransportFile, vmWorks, vmParallel := loadVMTransportCrossover()
	vmCrossoverBody := renderVMCrossoverBlock(vmTransportFile.ByName, vmWorks, vmParallel)
	if writeDocBlock(vmReadmePath, vmCrossoverBlock, vmCrossoverBody, *check) {
		stale = true
	}

	vmCompletion := mustLoad(filepath.Join(vmResultsDir, "completion-transport.txt"))
	vmTransportBody := renderVMTransportBlock(vmCompletion)
	if writeDocBlock(vmReadmePath, vmTransportBlock, vmTransportBody, *check) {
		stale = true
	}
	if writeDocBlock(vmReadmePath, vmSIMDDocBlockName, simdBody, *check) {
		stale = true
	}

	vmScalingRaw := mustLoad(filepath.Join(vmResultsDir, "scaling-rawcgo.txt"))
	vmScalingGus := mustLoad(filepath.Join(vmResultsDir, "scaling-gusset-after.txt"))
	vmScalingConcs := discoverConcurrencies(vmScalingRaw)
	vmScalingBody := renderVMScalingBlock(vmScalingRaw, vmScalingGus, vmScalingConcs)
	if writeDocBlock(vmReadmePath, vmBlockScaling, vmScalingBody, *check) {
		stale = true
	}

	files["vm-crossover.svg"] = vmCrossoverChart(vmTransportFile.ByName, vmWorks)
	for name, body := range files {
		path := filepath.Join(outDir, name)
		old, err := os.ReadFile(path)
		same := err == nil && string(old) == body
		if *check {
			if !same {
				fmt.Fprintf(stderr, "benchplot: %s is stale; run `go run ./tools/benchplot`\n", path)
				stale = true
			}
			continue
		}
		if same {
			fmt.Fprintf(stdout, "benchplot: %s already current\n", path)
			continue
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			fatal(err)
		}
		fmt.Fprintf(stdout, "benchplot: wrote %s\n", path)
	}
	if stale {
		return cliexit.Findings
	}
	if *check {
		fmt.Fprintf(stdout, "benchplot: docs/img matches %s and %s\n", resultsDir, vmResultsDir)
	}
	return cliexit.Clean
}

// discoverWorks pulls the serial sweep's work sizes out of the benchmark names,
// in the order the sweep ran them (noop first, then ascending iteration count).
func discoverWorks(m map[string][]benchfile.Sample) []workPoint {
	const pre = "BenchmarkCrossoverSerial/RawCgo/"
	var out []workPoint
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		frag := strings.TrimPrefix(name, pre)
		if frag == "noop" {
			out = append(out, workPoint{iters: 0, label: "noop"})
			continue
		}
		// frag is "<iters>it-<duration><unit>". The label comes from the serial
		// arm: it is the uncontended measurement, so it is the honest answer to
		// "how long does this work take".
		parts := strings.SplitN(frag, "it-", 2)
		if len(parts) != 2 {
			continue
		}
		n, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		out = append(out, workPoint{iters: n, label: humanDuration(parts[1])})
	}
	slices.SortFunc(out, func(a, b workPoint) int { return cmp.Compare(a.iters, b.iters) })
	if len(out) < 2 {
		fatal(fmt.Errorf("found %d work sizes in the committed results; need at least 2", len(out)))
	}
	return out
}

// humanDuration turns the benchmark name's "708ns" / "70us" into a label.
func humanDuration(s string) string {
	switch {
	case strings.HasSuffix(s, "ns"):
		return strings.TrimSuffix(s, "ns") + " ns"
	case strings.HasSuffix(s, "us"):
		n, err := strconv.Atoi(strings.TrimSuffix(s, "us"))
		if err == nil && n >= 1000 {
			return fmt.Sprintf("%.1f ms", float64(n)/1000)
		}
		return strings.TrimSuffix(s, "us") + " µs"
	}
	return s
}

func discoverConcurrencies(m map[string][]benchfile.Sample) []int {
	const pre = "BenchmarkThreadScaling/RawCgo/conc"
	var out []int
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(name, pre)); err == nil {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	if len(out) < 2 {
		fatal(fmt.Errorf("found %d concurrency levels in the committed results; need at least 2; "+
			"run `make bench-scaling`", len(out)))
	}
	return out
}

// mustOne resolves exactly one results file, refusing to guess between several.
// tools/benchdoc takes the same line, for the same reason: picking one silently
// means the docs describe a platform nobody chose.
func mustOne(dir, glob string) string {
	hit, err := resolveOne(dir, glob)
	if err != nil {
		fatal(err)
	}
	return hit
}

// resolveOne is mustOne's decision, returned rather than fatal so a test can
// read the message.
func resolveOne(dir, glob string) (string, error) {
	hits, err := filepath.Glob(filepath.Join(dir, glob))
	if err != nil {
		return "", err
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return "", fmt.Errorf("no %s in %s; run `make bench-crossover` and `make bench-scaling`", glob, dir)
	}
	slices.Sort(hits)
	names := make([]string, len(hits))
	for i, h := range hits {
		names[i] = filepath.Base(h)
	}
	return "", fmt.Errorf("found %d files matching %s in %s (%s); benchplot takes no file argument; "+
		"its only flag is -check, and it will not choose which platform the docs describe. "+
		"Keep exactly one: move the recording you do not want charted out of bench/results/ entirely "+
		"(benchdoc also refuses a second recording there) or `git rm` it, then run again",
		len(hits), glob, dir, strings.Join(names, ", "))
}

// writeDocTables regenerates the measured tables in docs/choosing.md, or in
// -check mode reports whether they are stale. It returns true when stale.
func writeDocTables(check bool, platforms ...platformData) bool {
	doc, err := os.ReadFile(docPath)
	if err != nil {
		fatal(err)
	}
	for _, p := range platforms {
		if err := checkMixedToolchainHeader(string(doc), p.transportFile, p.scalingFile); err != nil {
			fatal(err)
		}
	}
	body := renderDocTables(platforms...)
	return writeDocBlock(docPath, docBlockName, body, check)
}

func writeDocBlock(path, blockName, body string, check bool) bool {
	doc, err := os.ReadFile(path)
	if err != nil {
		fatal(err)
	}
	updated, err := docblock.Replace(string(doc), path, blockName, body)
	if err != nil {
		fatal(err)
	}
	if updated == string(doc) {
		fmt.Printf("benchplot: %s (%s) already current\n", path, blockName)
		return false
	}
	if check {
		fmt.Fprintf(os.Stderr, "benchplot: %s (%s) is stale; run `go run ./tools/benchplot`\n", path, blockName)
		return true
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("benchplot: rewrote %s (%s)\n", path, blockName)
	return false
}

// renderDocTables is the generated block of docs/choosing.md: for each platform
// in turn, cost per call, where the crossover is, and the cost of concurrency.
func renderDocTables(platforms ...platformData) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->\n")
	for _, p := range platforms {
		renderPlatform(&b, p)
	}
	return b.String()
}

func renderPlatform(b *strings.Builder, p platformData) {
	same := "Both transports run a byte-identical Rust loop"
	if p.baselines() {
		same = "Every transport runs the identical `rs_spin` integer loop"
	}
	fmt.Fprintf(b, "\n**Cost per call, by how much work the call does (%s).** "+
		"Medians with 95%% confidence intervals (`± %%`) and `(min–max)` spread. %s, so the difference is transport alone.\n\n", p.name, same)
	b.WriteString(renderCostTable(p.tm, p.works, p.parallel))
	b.WriteString("\n" + p.costCaption)

	repLo, repHi := repetitions(p.tm, p.works)
	b.WriteString(renderCrossover(crossoverArms(p.tm, p.works), repLo, repHi, p.parallel))

	fmt.Fprintf(b, "\n**Cost of concurrency (%s).** Medians with 95%% confidence intervals (`± %%`) and `(min–max)` spread over the committed sweep, each transport in its own process.\n\n", p.name)
	type arm struct {
		label, name string
		m           map[string][]benchfile.Sample
	}
	arms := []arm{{"cgo", "RawCgo", p.raw}}
	if p.sem != nil {
		arms = append(arms, arm{"SemCgo", "SemCgo", p.sem})
	}
	arms = append(arms, arm{"Gusset", "Gusset", p.gus})
	metrics := []struct {
		label, unit string
		format      func(sampleStats, statSummary) string
	}{
		{"peak threads", "peakThreads", fmtIntCISpread},
		{"peak RSS", "peakRSSmib", fmtMiBCISpread},
		{"wall clock", "ns/op", fmtDurCISpread},
	}
	bench := func(a arm, conc int) string {
		return fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", a.name, conc)
	}

	b.WriteString("| in-flight calls |")
	for _, m := range metrics {
		for _, a := range arms {
			fmt.Fprintf(b, " %s, %s |", m.label, a.label)
		}
	}
	b.WriteString("\n| ---: |" + strings.Repeat(" ---: |", len(metrics)*len(arms)) + "\n")
	for _, c := range p.concs {
		fmt.Fprintf(b, "| %d |", c)
		for _, m := range metrics {
			for _, a := range arms {
				name := bench(a, c)
				b.WriteString(" " + m.format(mustStats(a.m, name, m.unit), mustSummarize(a.m, name, m.unit)) + " |")
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\n" + p.scalingCaption)

	// The address-space figures, derived rather than quoted, because this is the
	// number the write-ups get wrong. "threads × 8 MiB" is the usual arithmetic
	// and it does not survive being measured. Generating the division means the
	// doc cannot claim a per-thread cost the data disagrees with.
	lo, hi := p.concs[0], p.concs[len(p.concs)-1]
	var grew, extra, each []string
	for _, a := range arms {
		label := a.label
		if a.name == "RawCgo" {
			label = "blocking cgo"
		}
		from, to := bench(a, lo), bench(a, hi)
		grew = append(grew, fmt.Sprintf("**%s** for %s",
			fmtMiB(mustMedian(a.m, to, "peakVSZmib")-mustMedian(a.m, from, "peakVSZmib")), label))
		extra = append(extra, fmt.Sprintf("%.0f",
			mustMedian(a.m, to, "peakThreads")-mustMedian(a.m, from, "peakThreads")))
		each = append(each, fmt.Sprintf("%.0f MiB", perThread(a.m, from, to)))
	}
	fmt.Fprintf(b, "\nAcross that sweep (%d → %d in-flight calls) reserved *virtual* address space grew by "+
		"%s, over %s extra OS threads — **%s per thread** respectively.\n",
		lo, hi, andList(grew), andList(extra), andList(each))
}

// andList joins items as prose: "a and b", or "a, b, and c".
func andList(items []string) string {
	if len(items) < 3 {
		return strings.Join(items, " and ")
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// perThread is the virtual address space one extra OS thread costs, in MiB.
func perThread(m map[string][]benchfile.Sample, lo, hi string) float64 {
	dThreads := mustMedian(m, hi, "peakThreads") - mustMedian(m, lo, "peakThreads")
	if dThreads <= 0 {
		return 0
	}
	return (mustMedian(m, hi, "peakVSZmib") - mustMedian(m, lo, "peakVSZmib")) / dThreads
}

func fmtMiB(mib float64) string {
	if mib >= 1024 {
		return fmt.Sprintf("%.1f GiB", mib/1024)
	}
	return fmt.Sprintf("%.0f MiB", mib)
}

// tableRatio renders a ratio for a table column, where every cell has to be
// read against the ones above it.
//
// Not ratioLabel, which switches to "+2%" near break-even: that reads well as a
// single annotation on a chart and badly as a column, where it puts "978.74×"
// three rows above "+2%" and leaves the reader converting between two scales to
// see that one number is the continuation of the other.
//
// The digits are the least that keep the printed number on the same side of
// every bar as the value (see clearRound), because the cells beside it say
// "ahead of" and "within 1.1×" and a rounded figure must not contradict them.
func tableRatio(r float64) string {
	switch {
	case r >= 100:
		return clearRound(r, 0, ratioBars...) + "×"
	case r >= 10:
		return clearRound(r, 1, ratioBars...) + "×"
	default:
		return clearRound(r, 2, ratioBars...) + "×"
	}
}

// fmtDur renders nanoseconds at a readable scale.
func fmtDur(ns float64) string {
	switch {
	case ns >= 1e9:
		return fmt.Sprintf("%.2f s", ns/1e9)
	case ns >= 1e6:
		return fmt.Sprintf("%.1f ms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.2f µs", ns/1e3)
	default:
		return fmt.Sprintf("%.2f ns", ns)
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "benchplot: %v\n", err)
	os.Exit(cliexit.Failed)
}
