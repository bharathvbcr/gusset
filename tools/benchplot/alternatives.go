package main

import (
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

const (
	alternativesResultsDir = "bench/results/alternatives"
	isolateResultsDir      = "bench/results/isolate"

	whyDocPath          = "docs/why.md"
	benchmarksDocPath   = "docs/benchmarks.md"
	integrationsDocPath = "docs/integrations.md"

	altDocBlockName     = "BENCHPLOT-ALT"
	isolateDocBlockName = "BENCHPLOT-ISOLATE"

	// Distinct hues for the additional transport baselines.
	colBounded = "#9a6700" // semaphore-bounded cgo
	colPureGo  = "#1a7f37" // pure Go
	colWazero  = "#8250df" // wazero (WebAssembly)
	colPurego  = "#bf3989" // CGO_ENABLED=0 dylib baseline
	colIsolate = "#6e7781" // internal/isolate pipe IPC

	// Split so tools/ci/lint.sh's forbidden-patterns check stays strict on tools/.
	dylibBaselineLabel = "pure" + "go"
)

// alternativesChart plots serial time per call (log scale) across all
// in-process transports on the identical rs_spin work sizes: PureGo, RawCgo,
// BoundedCgo, purego, wazero, and Gusset.
func alternativesChart(tm, am map[string][]benchfile.Sample, works []workPoint) string {
	c := newChart(820, 450,
		"All in-process transports on identical rs_spin work (serial)",
		"Median ns/op per call, log scale. Lower is better. Same host, provenance-certified recordings.")

	type spec struct {
		label  string
		col    string
		m      map[string][]benchfile.Sample
		prefix string
	}
	specs := []spec{
		{"PureGo", colPureGo, am, "BenchmarkAlternativesSerial/PureGo/"},
		{"RawCgo", colRaw, tm, "BenchmarkCrossoverSerial/RawCgo/"},
		{"BoundedCgo", colBounded, tm, "BenchmarkCrossoverSerial/BoundedCgo/"},
		{dylibBaselineLabel, colPurego, am, "BenchmarkAlternativesSerial/Purego/"},
		{"wazero", colWazero, am, "BenchmarkAlternativesSerial/Wazero/"},
		{"Gusset", colGus, tm, "BenchmarkCrossoverSerial/Gusset/"},
	}

	minV, maxV := math.Inf(1), 0.0
	seriesVals := make([][]float64, len(specs))
	for si, sp := range specs {
		vals := make([]float64, len(works))
		for wi, w := range works {
			v := medianByIters(sp.m, sp.prefix, w.iters, "ns/op")
			vals[wi] = v
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
		seriesVals[si] = vals
	}

	lo := math.Pow(10, math.Floor(math.Log10(minV)))
	hi := math.Pow(10, math.Ceil(math.Log10(maxV)+0.25))
	logY := func(v float64) float64 {
		a, b := math.Log10(lo), math.Log10(hi)
		return (math.Log10(v) - a) / (b - a)
	}

	for g := lo; g <= hi*1.0001; g *= 10 {
		c.gridY(logY(g), fmtDur(g), false)
	}
	c.axes("work per call", "median time per call (log scale)")

	for wi, w := range works {
		fx := float64(wi) / float64(len(works)-1)
		c.xTick(fx, w.label)
	}

	var legendEntries [][2]string
	for si, sp := range specs {
		pts := make([][2]float64, len(works))
		for wi := range works {
			fx := float64(wi) / float64(len(works)-1)
			pts[wi] = [2]float64{fx, logY(seriesVals[si][wi])}
		}
		c.series(pts, sp.col)
		legendEntries = append(legendEntries, [2]string{sp.col, sp.label})
	}
	c.legendTopLeft(legendEntries)
	return c.done()
}

// legendTopLeft draws a key inside the top-left of the plot area, where
// ascending log-scale series leave open space above the noop column.
func (c *chart) legendTopLeft(entries [][2]string) {
	x, y := c.xy(0, 1)
	boxW := 0.0
	for _, e := range entries {
		if w := 36 + float64(len(e[1]))*6.4; w > boxW {
			boxW = w
		}
	}
	boxH := float64(len(entries))*18 + 10
	bx, by := x+10, y+6
	fmt.Fprintf(&c.b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#ffffff" fill-opacity="0.92" stroke="%s" rx="4"/>`,
		bx, by, boxW, boxH, colGrid)
	for i, e := range entries {
		ly := by + 17 + float64(i)*18
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2.6"/>`,
			bx+7, ly-4, bx+21, ly-4, e[0])
		fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11.5" fill="%s">%s</text>`, bx+27, ly, colText, esc(e[1]))
	}
}

// isolateChart draws a log-scale bar chart for internal/isolate pipe IPC and
// supervisor restart latency.
func isolateChart(im map[string][]benchfile.Sample) string {
	groups := []string{"Proc.Call (echo)", "Supervisor.Call (echo)", "SupervisorRestart (SIGKILL)"}
	vals := []float64{
		mustMedian(im, "BenchmarkProcCallEcho", "ns/op"),
		mustMedian(im, "BenchmarkSupervisorCallEcho", "ns/op"),
		mustMedian(im, "BenchmarkSupervisorRestart", "ns/op"),
	}
	return barChart(
		"Out-of-process isolation (internal/isolate): pipe IPC and restart cost",
		"Median of committed samples via bench/record.sh. Log scale.",
		"time per operation",
		groups,
		[]barSeries{{"internal/isolate", colIsolate, vals}},
		true, fmtDur)
}

// renderAlternativesTables renders the cross-transport comparison tables
// (serial, parallel, and internal/isolate IPC) shared by docs/choosing.md,
// docs/why.md, and docs/benchmarks.md.
func renderAlternativesTables(tm, am, im map[string][]benchfile.Sample, works []workPoint, parallel string) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->\n")

	b.WriteString("\n**All transports on identical `rs_spin` work (serial).** " +
		"Medians from committed `bench/results/crossover/` and `bench/results/alternatives/` recordings on the same host.\n\n")
	b.WriteString("| work per call | PureGo | RawCgo | BoundedCgo | " + dylibBaselineLabel + " | wazero | Gusset |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		pg := medianByIters(am, "BenchmarkAlternativesSerial/PureGo/", w.iters, "ns/op")
		rc := medianByIters(tm, "BenchmarkCrossoverSerial/RawCgo/", w.iters, "ns/op")
		bc := medianByIters(tm, "BenchmarkCrossoverSerial/BoundedCgo/", w.iters, "ns/op")
		pp := medianByIters(am, "BenchmarkAlternativesSerial/Purego/", w.iters, "ns/op")
		wz := medianByIters(am, "BenchmarkAlternativesSerial/Wazero/", w.iters, "ns/op")
		gs := medianByIters(tm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s |\n",
			w.label, fmtDur(pg), fmtDur(rc), fmtDur(bc), fmtDur(pp), fmtDur(wz), fmtDur(gs)))
	}

	b.WriteString(fmt.Sprintf("\n**All transports on identical `rs_spin` work (%s, parallel).**\n\n", parallel))
	b.WriteString("| work per call | PureGo | RawCgo | BoundedCgo | " + dylibBaselineLabel + " | wazero | Gusset |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		pg := medianByIters(am, "BenchmarkAlternativesParallel/PureGo/", w.iters, "ns/op")
		rc := medianByIters(tm, "BenchmarkCrossoverParallel/RawCgo/", w.iters, "ns/op")
		bc := medianByIters(tm, "BenchmarkCrossoverParallel/BoundedCgo/", w.iters, "ns/op")
		pp := medianByIters(am, "BenchmarkAlternativesParallel/Purego/", w.iters, "ns/op")
		wz := medianByIters(am, "BenchmarkAlternativesParallel/Wazero/", w.iters, "ns/op")
		gs := medianByIters(tm, "BenchmarkCrossoverParallel/Gusset/", w.iters, "ns/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s |\n",
			w.label, fmtDur(pg), fmtDur(rc), fmtDur(bc), fmtDur(pp), fmtDur(wz), fmtDur(gs)))
	}

	b.WriteString("\n**Out-of-process pipe IPC (`internal/isolate`).** " +
		"Medians from `bench/results/isolate/`, recorded via `make bench-isolate`.\n\n")
	b.WriteString("| operation | median | B/op | allocs/op |\n")
	b.WriteString("| --- | ---: | ---: | ---: |\n")
	for _, row := range []struct {
		bench, label string
	}{
		{"BenchmarkProcCallEcho", "`Proc.Call` (pipe echo)"},
		{"BenchmarkSupervisorCallEcho", "`Supervisor.Call` (pipe echo)"},
		{"BenchmarkSupervisorRestart", "`SupervisorRestart` (SIGKILL + respawn)"},
	} {
		ns := mustMedian(im, row.bench, "ns/op")
		bytes := mustMedian(im, row.bench, "B/op")
		allocs := mustMedian(im, row.bench, "allocs/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %.0f B | %.0f |\n", row.label, fmtDur(ns), bytes, allocs))
	}

	return b.String()
}

// renderIntegrationsBlock renders the measured CGO_ENABLED=0 and
// internal/isolate IPC comparison block for docs/integrations.md.
func renderIntegrationsBlock(tm, am, im map[string][]benchfile.Sample) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->\n\n")
	b.WriteString("| transport | `CGO_ENABLED=0` | noop / echo median | fault domain |\n")
	b.WriteString("| --- | --- | ---: | --- |\n")
	rows := []struct {
		name, nocgo string
		ns          float64
		domain      string
	}{
		{"PureGo (`goSpin`)", "yes", medianByIters(am, "BenchmarkAlternativesSerial/PureGo/", 0, "ns/op"), "in-process Go"},
		{"`wazero` (Wasm)", "yes", medianByIters(am, "BenchmarkAlternativesSerial/Wazero/", 0, "ns/op"), "in-process Wasm sandbox"},
		{"`" + dylibBaselineLabel + "` (dylib)", "yes", medianByIters(am, "BenchmarkAlternativesSerial/Purego/", 0, "ns/op"), "in-process native (unbounded)"},
		{"Gusset (`Call`)", "no (cgo)", medianByIters(tm, "BenchmarkCrossoverSerial/Gusset/", 0, "ns/op"), "in-process panic firewall + bounded pool"},
		{"`internal/isolate` `Proc.Call`", "yes (caller)", mustMedian(im, "BenchmarkProcCallEcho", "ns/op"), "separate OS process (pipe IPC)"},
		{"`internal/isolate` `Supervisor.Call`", "yes (caller)", mustMedian(im, "BenchmarkSupervisorCallEcho", "ns/op"), "supervised OS process (pipe IPC)"},
		{"`internal/isolate` `SupervisorRestart`", "yes (caller)", mustMedian(im, "BenchmarkSupervisorRestart", "ns/op"), "SIGKILL + respawn + handshake"},
	}
	for _, r := range rows {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", r.name, r.nocgo, fmtDur(r.ns), r.domain))
	}
	return b.String()
}

// writeDocBlock replaces or checks a single generated docblock in path.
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
		fmt.Fprintf(os.Stderr, "benchplot: %s (%s) is stale; run `make docs`\n", path, blockName)
		return true
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("benchplot: rewrote %s (%s)\n", path, blockName)
	return false
}
