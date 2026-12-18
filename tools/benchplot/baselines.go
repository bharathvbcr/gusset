package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

const (
	baselinesDir          = "bench/results/baselines"
	baselinesDocBlockName = "BENCHPLOT_BASELINES"
)

type baselineTransport struct {
	key   string
	label string
	slug  string
	col   string
}

var baselineTransports = []baselineTransport{
	{key: "PureGo", label: "Pure Go", slug: "purego", col: "#1a7f37"},
	{key: "RawCgo", label: "Raw cgo", slug: "rawcgo", col: "#cf222e"},
	{key: "SemCgo", label: "Sem cgo", slug: "semcgo", col: "#e16f24"},
	{key: "PuregoFFI", label: "purego FFI", slug: "puregoffi", col: "#9a6700"},
	{key: "Gusset", label: "Gusset", slug: "gusset", col: "#0969da"},
	{key: "WasmWazero", label: "Wasm (wazero)", slug: "wasmwazero", col: "#8250df"},
	{key: "IsolateIPC", label: "Isolate IPC", slug: "isolateipc", col: "#bf3989"},
	{key: "GrpcSidecar", label: "gRPC sidecar", slug: "grpcsidecar", col: "#57606a"},
}

type baselinesData struct {
	transportFile *benchfile.File
	tm            map[string][]benchfile.Sample
	threads       map[string]map[string][]benchfile.Sample
	works         []workPoint
	parallel      string
	repsLo        int
	repsHi        int
	hostLabel     string
}

// loadBaselines reads bench/results/baselines/ when present. Returns (nil, false)
// when no baseline transport recording exists so benchplot remains optional
// without committed baseline data.
func loadBaselines() (*baselinesData, bool) {
	return loadBaselinesFrom(baselinesDir)
}

func loadBaselinesFrom(dir string) (*baselinesData, bool) {
	hits, err := filepath.Glob(filepath.Join(dir, "transport-*.txt"))
	if err != nil {
		fatal(err)
	}
	if len(hits) == 0 {
		return nil, false
	}
	transportPath := mustOne(dir, "transport-*.txt")
	tf := mustLoadFile(transportPath)
	tm := tf.ByName

	works := discoverWorksByPrefix(tm, "BenchmarkBaselinesSerial/RawCgo/")
	// 16 independent processes across eight runtimes on virtualized hosts can
	// see slightly wider turbo/steal drift than a 4-arm bare-metal run.
	if err := checkCalibrationAgreementTol(tm, 0.20); err != nil {
		fatal(err)
	}

	procs, err := tf.ProcsOf("BenchmarkBaselinesParallel/")
	if err != nil {
		fatal(err)
	}
	parallel := fmt.Sprintf("%d goroutines", procs)
	if procs == 1 {
		parallel = "1 goroutine"
	}

	threads := make(map[string]map[string][]benchfile.Sample, len(baselineTransports))
	for _, tr := range baselineTransports {
		p := mustOne(dir, fmt.Sprintf("threads-%s-*.txt", tr.slug))
		threads[tr.key] = mustLoad(p)
	}

	lo, hi := baselineRepetitions(tm, works)
	host := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(transportPath), "transport-"), ".txt")

	return &baselinesData{
		transportFile: tf,
		tm:            tm,
		threads:       threads,
		works:         works,
		parallel:      parallel,
		repsLo:        lo,
		repsHi:        hi,
		hostLabel:     host,
	}, true
}

func discoverWorksByPrefix(m map[string][]benchfile.Sample, pre string) []workPoint {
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
	sort.Slice(out, func(i, j int) bool { return out[i].iters < out[j].iters })
	if len(out) < 2 {
		fatal(fmt.Errorf("found %d work sizes under %q; need at least 2", len(out), pre))
	}
	return out
}

func baselineRepetitions(tm map[string][]benchfile.Sample, works []workPoint) (lo, hi int) {
	for _, w := range works {
		for _, tr := range baselineTransports {
			for _, shape := range []string{"BenchmarkBaselinesSerial/", "BenchmarkBaselinesParallel/"} {
				n := len(tm[findByIters(tm, shape+tr.key+"/", w.iters)])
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

// baselinesChart plots serial median latency (log scale) across all eight
// transports against work per call, with a right-hand legend outside the plot
// area so none of the eight lines are obscured.
func baselinesChart(b *baselinesData) string {
	c := newChart(860, 460,
		"Ecosystem transport latency per call, on identical rs_spin work",
		"Serial median latency (ns/op, log scale). Lower is faster; all transports converge as work dominates.")
	c.padL = 82
	c.padR = 162

	minV, maxV := math.Inf(1), 0.0
	for _, tr := range baselineTransports {
		for _, w := range b.works {
			v := medianByIters(b.tm, "BenchmarkBaselinesSerial/"+tr.key+"/", w.iters, "ns/op")
			if v > 0 && v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
	}
	lo := math.Pow(10, math.Floor(math.Log10(minV)))
	hi := math.Pow(10, math.Ceil(math.Log10(maxV)))
	logY := func(v float64) float64 {
		a, z := math.Log10(lo), math.Log10(hi)
		return (math.Log10(v) - a) / (z - a)
	}

	for tick := lo; tick <= hi*1.0001; tick *= 10 {
		c.gridY(logY(tick), fmtAxisDur(tick), false)
	}
	c.axes("work per call (identical rs_spin loop)", "median latency per call")

	for i, w := range b.works {
		fx := float64(i) / float64(len(b.works)-1)
		c.xTick(fx, w.label)
	}

	for _, tr := range baselineTransports {
		pts := make([][2]float64, 0, len(b.works))
		for i, w := range b.works {
			fx := float64(i) / float64(len(b.works)-1)
			v := medianByIters(b.tm, "BenchmarkBaselinesSerial/"+tr.key+"/", w.iters, "ns/op")
			pts = append(pts, [2]float64{fx, logY(v)})
		}
		c.series(pts, tr.col)
	}

	// Right-hand legend outside the plot area.
	lx := float64(c.w - c.padR + 16)
	ly0 := float64(c.padT + 14)
	for i, tr := range baselineTransports {
		ly := ly0 + float64(i)*24
		fmt.Fprintf(&c.b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2.8"/>`,
			lx, ly-4, lx+16, ly-4, tr.col)
		fmt.Fprintf(&c.b, `<circle cx="%.1f" cy="%.1f" r="3.2" fill="%s"/>`, lx+8, ly-4, tr.col)
		fmt.Fprintf(&c.b, `<text x="%.1f" y="%.1f" font-size="11.5" fill="%s">%s</text>`,
			lx+22, ly, colText, esc(tr.label))
	}

	return c.done()
}

func fmtAxisDur(ns float64) string {
	switch {
	case ns >= 1e9:
		return fmt.Sprintf("%.0f s", ns/1e9)
	case ns >= 1e6:
		return fmt.Sprintf("%.0f ms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.0f µs", ns/1e3)
	default:
		return fmt.Sprintf("%.0f ns", ns)
	}
}

func renderBaselinesTables(b *baselinesData) string {
	var out strings.Builder
	out.WriteString("<!-- Generated by `make docs` (tools/benchplot) from bench/results/baselines/. Do not edit by hand. -->\n")

	reps := fmt.Sprintf("%d", b.repsLo)
	if b.repsLo != b.repsHi {
		reps = fmt.Sprintf("%d to %d", b.repsLo, b.repsHi)
	}
	out.WriteString(fmt.Sprintf("\n**Serial latency per call across all eight transports** (`%s`, %s repetitions per arm, identical `rs_spin` loop).\n\n",
		b.hostLabel, reps))

	// Serial table header
	out.WriteString("| transport |")
	for _, w := range b.works {
		out.WriteString(" " + w.label + " |")
	}
	out.WriteString(" noop allocs/op |\n")
	out.WriteString("| --- |")
	for range b.works {
		out.WriteString(" ---: |")
	}
	out.WriteString(" ---: |\n")

	for _, tr := range baselineTransports {
		out.WriteString("| " + tr.label + " |")
		for _, w := range b.works {
			v := medianByIters(b.tm, "BenchmarkBaselinesSerial/"+tr.key+"/", w.iters, "ns/op")
			out.WriteString(" " + fmtDur(v) + " |")
		}
		allocs := medianByIters(b.tm, "BenchmarkBaselinesSerial/"+tr.key+"/", 0, "allocs/op")
		out.WriteString(fmt.Sprintf(" %.0f |\n", allocs))
	}

	// Parallel & 512-concurrency thread-pressure table
	largest := b.works[len(b.works)-1]
	out.WriteString(fmt.Sprintf("\n**Parallel throughput (%s) and 512-concurrency thread pressure** (10,000,000 iterations per call, one transport per process).\n\n",
		b.parallel))
	out.WriteString(fmt.Sprintf("| transport | parallel noop | parallel %s | 512-conc wall clock | peak OS threads | peak RSS | 512-conc allocs/op |\n",
		largest.label))
	out.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")

	for _, tr := range baselineTransports {
		pNoop := medianByIters(b.tm, "BenchmarkBaselinesParallel/"+tr.key+"/", 0, "ns/op")
		pMax := medianByIters(b.tm, "BenchmarkBaselinesParallel/"+tr.key+"/", largest.iters, "ns/op")

		thm := b.threads[tr.key]
		thName := fmt.Sprintf("BenchmarkBaselinesThreadPressure/%s/conc512", tr.key)
		wall := mustMedian(thm, thName, "ns/op")
		peakTh := mustMedian(thm, thName, "peakThreads")
		peakRSS := mustMedian(thm, thName, "peakRSSmib")
		allocs := mustMedian(thm, thName, "allocs/op")

		out.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %.0f | %.1f MiB | %.0f |\n",
			tr.label, fmtDur(pNoop), fmtDur(pMax), fmtDur(wall), peakTh, peakRSS, allocs))
	}

	return out.String()
}

func writeBaselinesDocTables(b *baselinesData, check bool) bool {
	body := renderBaselinesTables(b)

	doc, err := os.ReadFile(docPath)
	if err != nil {
		fatal(err)
	}
	updated, err := docblock.Replace(string(doc), docPath, baselinesDocBlockName, body)
	if err != nil {
		fatal(err)
	}
	if updated == string(doc) {
		fmt.Printf("benchplot: %s baseline tables already current\n", docPath)
		return false
	}
	if check {
		fmt.Fprintf(os.Stderr, "benchplot: %s baseline tables are stale; run `go run ./tools/benchplot`\n", docPath)
		return true
	}
	if err := os.WriteFile(docPath, []byte(updated), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("benchplot: rewrote %s baseline tables\n", docPath)
	return false
}
