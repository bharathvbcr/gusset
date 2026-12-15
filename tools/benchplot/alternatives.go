package main

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

const (
	altResultsDir   = "bench/results/alternatives"
	altDocBlockName = "BENCHPLOT-ALTERNATIVES"
)

type altTransport struct {
	key      string // benchmark sub-name ("PureGo", "RawCgo", ...)
	label    string // human-readable label
	fileSlug string // scaling-<fileSlug>-*.txt
	col      string // SVG stroke/fill colour
}

var altTransports = []altTransport{
	{key: "PureGo", label: "Pure Go", fileSlug: "pure-go", col: "#1a7f37"},
	{key: "RawCgo", label: "Raw cgo", fileSlug: "rawcgo", col: "#cf222e"},
	{key: "Purego", label: "purego (dlopen)", fileSlug: "purego", col: "#bf3989"},
	{key: "Wasm", label: "Wasm (wazero)", fileSlug: "wasm", col: "#8250df"},
	{key: "Gusset", label: "Gusset", fileSlug: "gusset", col: "#0969da"},
	{key: "GRPC", label: "gRPC (UDS)", fileSlug: "grpc", col: "#bc4c00"},
	{key: "IsolateJSON", label: "Isolate (JSON pipe)", fileSlug: "isolate-json", col: "#6e7781"},
}

type altDataset struct {
	transportFile *benchfile.File
	tm            map[string][]benchfile.Sample
	scaling       map[string]map[string][]benchfile.Sample
	works         []workPoint
	concs         []int
	parallel      string
}

func loadAlternatives() *altDataset {
	tPath := mustOne(altResultsDir, "transport-*.txt")
	tf := mustLoadFile(tPath)
	tm := tf.ByName

	if err := checkCalibrationAgreement(tm); err != nil {
		fatal(fmt.Errorf("alternatives: %w", err))
	}
	works := discoverWorks(tm)
	parallel, err := parallelGoroutines(tf)
	if err != nil {
		fatal(fmt.Errorf("alternatives: %w", err))
	}

	scaling := make(map[string]map[string][]benchfile.Sample, len(altTransports))
	for _, t := range altTransports {
		sPath := mustOne(altResultsDir, "scaling-"+t.fileSlug+"-*.txt")
		scaling[t.key] = mustLoad(sPath)
	}
	concs := discoverConcurrencies(scaling["RawCgo"])

	return &altDataset{
		transportFile: tf,
		tm:            tm,
		scaling:       scaling,
		works:         works,
		concs:         concs,
		parallel:      parallel,
	}
}

// medianAndSpread returns the median and max relative deviation (in percent)
// from the median across all samples carrying unit.
func medianAndSpread(samples []benchfile.Sample, unit string) (med, spreadPct float64, ok bool) {
	var vs []float64
	for _, s := range samples {
		if v, exists := s[unit]; exists {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return 0, 0, false
	}
	sort.Float64s(vs)
	n := len(vs)
	if n%2 == 1 {
		med = vs[n/2]
	} else {
		med = (vs[n/2-1] + vs[n/2]) / 2
	}
	if med > 0 {
		hi := vs[n-1] - med
		lo := med - vs[0]
		maxDev := math.Max(hi, lo)
		spreadPct = (maxDev / med) * 100
	}
	return med, spreadPct, true
}

func fmtDurSpread(samples []benchfile.Sample, unit string) string {
	med, spread, ok := medianAndSpread(samples, unit)
	if !ok {
		return "—"
	}
	return fmt.Sprintf("%s (±%.0f%%)", fmtDur(med), math.Round(spread))
}

func altWorkLabels(works []workPoint) []string {
	counts := make(map[string]int, len(works))
	for _, w := range works {
		counts[w.label]++
	}
	out := make([]string, len(works))
	for i, w := range works {
		if counts[w.label] <= 1 || w.iters == 0 {
			out[i] = w.label
			continue
		}
		if w.iters%1000 == 0 {
			out[i] = fmt.Sprintf("%dk (%s)", w.iters/1000, w.label)
		} else {
			out[i] = fmt.Sprintf("%.2fk (%s)", float64(w.iters)/1000, w.label)
		}
	}
	return out
}

func altReps(tm map[string][]benchfile.Sample, works []workPoint) (lo, hi int) {
	for _, w := range works {
		for _, t := range altTransports {
			for _, shape := range []string{"BenchmarkCrossoverSerial/", "BenchmarkCrossoverParallel/"} {
				name := findByIters(tm, shape+t.key+"/", w.iters)
				n := len(tm[name])
				if lo == 0 || n < lo {
					lo = n
				}
				if n > hi {
					hi = n
				}
			}
		}
	}
	return lo, hi
}

// alternativesChart draws serial per-call latency (log scale) across workSizes
// for all alternative transports on the same host.
func alternativesChart(ds *altDataset) string {
	c := newChart(860, 480,
		"Serial latency per call across all six boundary options",
		"Same rs_spin integer loop on one host (log scale, lower is better). Medians over committed certified recordings.")

	const lo, hi = 1.0, 2e6 // 1 ns .. 2 ms
	logY := func(ns float64) float64 {
		v := math.Max(lo, math.Min(hi, ns))
		a, b := math.Log10(lo), math.Log10(hi)
		return (math.Log10(v) - a) / (b - a)
	}

	gridTicks := []struct {
		ns    float64
		label string
	}{
		{1, "1 ns"},
		{10, "10 ns"},
		{100, "100 ns"},
		{1e3, "1 µs"},
		{1e4, "10 µs"},
		{1e5, "100 µs"},
		{1e6, "1 ms"},
	}
	for _, g := range gridTicks {
		c.gridY(logY(g.ns), g.label, false)
	}
	c.axes("work per call (rs_spin iterations)", "serial latency per call")

	workLabels := altWorkLabels(ds.works)
	for i := range ds.works {
		fx := float64(i) / float64(len(ds.works)-1)
		c.xTick(fx, workLabels[i])
	}

	var legend [][2]string
	for _, t := range altTransports {
		var pts [][2]float64
		for i, w := range ds.works {
			fx := float64(i) / float64(len(ds.works)-1)
			ns := medianByIters(ds.tm, "BenchmarkCrossoverSerial/"+t.key+"/", w.iters, "ns/op")
			pts = append(pts, [2]float64{fx, logY(ns)})
		}
		c.series(pts, t.col)
		legend = append(legend, [2]string{t.col, t.label})
	}

	// Place legend in bottom-right where all series sit high (near 1 ms),
	// leaving the lower-right quadrant unobstructed.
	c.legendBottomRight(legend)
	return c.done()
}

func (c *chart) legendBottomRight(entries [][2]string) {
	x, y := c.xy(1, 0)
	boxW := 0.0
	for _, e := range entries {
		if w := 36 + float64(len(e[1]))*6.4; w > boxW {
			boxW = w
		}
	}
	boxH := float64(len(entries))*18 + 10
	bx, by := x-boxW-10, y-boxH-10
	fmt.Fprintf(&c.b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#ffffff" fill-opacity="0.94" stroke="%s" rx="4"/>`,
		bx, by, boxW, boxH, colGrid)
	for i, e := range entries {
		ly := by + 17 + float64(i)*18
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2.6"/>`,
			bx+7, ly-4, bx+21, ly-4, e[0])
		fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11.5" fill="%s">%s</text>`, bx+27, ly, colText, esc(e[1]))
	}
}

func renderAlternativesDocBlock(ds *altDataset) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->\n")

	repLo, repHi := altReps(ds.tm, ds.works)
	reps := strconv.Itoa(repLo)
	if repLo != repHi {
		reps = fmt.Sprintf("%d–%d", repLo, repHi)
	}
	b.WriteString(fmt.Sprintf(
		"\nRecorded from `%s` (%s repetitions per arm, `%s` parallel, each transport in its own OS process via `make bench-alternatives`). "+
			"Every cell is median ± max relative spread across repetitions.\n",
		filepath.Base(ds.transportFile.Path), reps, ds.parallel))

	// Table 1: Serial latency + noop allocs/op.
	b.WriteString("\n**Serial latency per call (one goroutine, identical `rs_spin` loop).**\n\n")
	b.WriteString("| work per call |")
	for _, t := range altTransports {
		b.WriteString(" " + t.label + " |")
	}
	b.WriteString("\n| --- |")
	for range altTransports {
		b.WriteString(" ---: |")
	}
	b.WriteString("\n")
	workLabels := altWorkLabels(ds.works)
	for i, w := range ds.works {
		b.WriteString("| " + workLabels[i] + " |")
		for _, t := range altTransports {
			name := findByIters(ds.tm, "BenchmarkCrossoverSerial/"+t.key+"/", w.iters)
			b.WriteString(" " + fmtDurSpread(ds.tm[name], "ns/op") + " |")
		}
		b.WriteString("\n")
	}
	// Allocs/op row at noop.
	b.WriteString("| allocs/op (noop) |")
	for _, t := range altTransports {
		name := findByIters(ds.tm, "BenchmarkCrossoverSerial/"+t.key+"/", 0)
		allocs := mustMedian(ds.tm, name, "allocs/op")
		b.WriteString(fmt.Sprintf(" %.0f |", allocs))
	}
	b.WriteString("\n")

	// Table 2: Parallel throughput (ns/op across GOMAXPROCS goroutines).
	b.WriteString(fmt.Sprintf("\n**Parallel cost per call (%s, identical `rs_spin` loop).**\n\n", ds.parallel))
	b.WriteString("| work per call |")
	for _, t := range altTransports {
		b.WriteString(" " + t.label + " |")
	}
	b.WriteString("\n| --- |")
	for range altTransports {
		b.WriteString(" ---: |")
	}
	b.WriteString("\n")
	for i, w := range ds.works {
		b.WriteString("| " + workLabels[i] + " |")
		for _, t := range altTransports {
			name := findByIters(ds.tm, "BenchmarkCrossoverParallel/"+t.key+"/", w.iters)
			b.WriteString(" " + fmtDurSpread(ds.tm[name], "ns/op") + " |")
		}
		b.WriteString("\n")
	}

	// Table 3: Thread scaling across concurrency levels.
	b.WriteString("\n**Thread scaling and memory under high concurrency (~7 ms work, 10M `rs_spin` iterations, separate OS process per transport).**\n\n")
	b.WriteString("| transport |")
	for _, c := range ds.concs {
		b.WriteString(fmt.Sprintf(" %d threads |", c))
	}
	hiConc := ds.concs[len(ds.concs)-1]
	b.WriteString(fmt.Sprintf(" %d peak RSS | %d wall clock |\n", hiConc, hiConc))
	b.WriteString("| --- |")
	for range ds.concs {
		b.WriteString(" ---: |")
	}
	b.WriteString(" ---: | ---: |\n")

	for _, t := range altTransports {
		sm := ds.scaling[t.key]
		b.WriteString("| " + t.label + " |")
		for _, c := range ds.concs {
			rowName := fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", t.key, c)
			b.WriteString(fmt.Sprintf(" %.0f |", mustMedian(sm, rowName, "peakThreads")))
		}
		hiName := fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", t.key, hiConc)
		b.WriteString(fmt.Sprintf(" %.1f MiB | %s |\n",
			mustMedian(sm, hiName, "peakRSSmib"),
			fmtDurSpread(sm[hiName], "ns/op")))
	}

	return b.String()
}
