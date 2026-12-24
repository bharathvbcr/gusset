package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

const pollingResultsDir = "bench/results/polling-cliff"

// discoverConcLevels extracts the sorted concurrency levels present under
// BenchmarkCrossoverConcurrency/Gusset/conc<N>/...
func discoverConcLevels(m map[string][]benchfile.Sample) []int {
	const pre = "BenchmarkCrossoverConcurrency/Gusset/conc"
	seen := map[int]bool{}
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		rest := strings.TrimPrefix(name, pre)
		numStr, _, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(numStr); err == nil {
			seen[n] = true
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	if len(out) < 2 {
		fatal(fmt.Errorf("found %d concurrency levels in %s; need at least 2", len(out), pollingResultsDir))
	}
	return out
}

// discoverConcWorks extracts the sorted work sizes from the conc1 RawCgo arm.
func discoverConcWorks(m map[string][]benchfile.Sample) []workPoint {
	const pre = "BenchmarkCrossoverConcurrency/RawCgo/conc1/"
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
		fatal(fmt.Errorf("found %d work sizes in %s; need at least 2", len(out), pollingResultsDir))
	}
	return out
}

// renderConcurrencyTable renders the 1/2/4/8/GOMAXPROCS wall-clock and
// getrusage cpu-ns/op table for docs/choosing.md.
func renderConcurrencyTable(f *benchfile.File, concs []int, works []workPoint) string {
	m := f.ByName
	var b strings.Builder
	uname := ""
	if f.Env != nil && f.Env.Raw["uname"] != "" {
		uname = fmt.Sprintf(" Recorded on `%s`.", f.Env.Raw["uname"])
	}
	b.WriteString("\n**Concurrency sweep and CPU-time cost (`cpu-ns/op`).** " +
		"Wall-clock latency (`ns/op`) and process CPU time (`cpu-ns/op`, via `getrusage(RUSAGE_SELF)`) " +
		"across low-to-saturated caller counts." + uname + "\n\n")
	b.WriteString("| callers | work per call | cgo wall | Gusset wall | cgo CPU | Gusset CPU | CPU ratio |\n")
	b.WriteString("| ---: | --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, c := range concs {
		rawPre := fmt.Sprintf("BenchmarkCrossoverConcurrency/RawCgo/conc%d/", c)
		gusPre := fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", c)
		for _, w := range works {
			rw := medianByIters(m, rawPre, w.iters, "ns/op")
			gw := medianByIters(m, gusPre, w.iters, "ns/op")
			rc := medianByIters(m, rawPre, w.iters, "cpu-ns/op")
			gc := medianByIters(m, gusPre, w.iters, "cpu-ns/op")
			ratioStr := "—"
			if rc > 0 {
				ratioStr = tableRatio(gc / rc)
			}
			b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s | %s | %s |\n",
				c, w.label, fmtDur(rw), fmtDur(gw), fmtDur(rc), fmtDur(gc), ratioStr))
		}
	}
	return b.String()
}

// concurrencyCPUChart plots wall-clock vs CPU time per op across caller counts
// for Gusset and raw blocking cgo at the largest recorded work size.
func concurrencyCPUChart(m map[string][]benchfile.Sample, concs []int, works []workPoint) string {
	w := works[len(works)-1]
	c := newChart(760, 400,
		fmt.Sprintf("CPU time per call across concurrency (%s Rust work)", w.label),
		"Process cpu-ns/op via getrusage(RUSAGE_SELF) vs wall-clock ns/op. Lower is better.")

	maxY := 0.0
	for _, n := range concs {
		for _, pre := range []string{
			fmt.Sprintf("BenchmarkCrossoverConcurrency/RawCgo/conc%d/", n),
			fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", n),
		} {
			if v := medianByIters(m, pre, w.iters, "cpu-ns/op"); v > maxY {
				maxY = v
			}
		}
	}
	step := niceStep(maxY * 1.15 / 4)
	if step <= 0 {
		step = 1
	}
	maxY = step * math.Ceil(maxY*1.15/step)

	for v := 0.0; v <= maxY*1.0001; v += step {
		c.gridY(v/maxY, fmtDur(v), false)
	}
	c.axes("concurrent callers", "process CPU time / op")

	var rawCPU, gusCPU [][2]float64
	for i, n := range concs {
		fx := float64(i) / float64(len(concs)-1)
		c.xTick(fx, strconv.Itoa(n))
		rc := medianByIters(m, fmt.Sprintf("BenchmarkCrossoverConcurrency/RawCgo/conc%d/", n), w.iters, "cpu-ns/op")
		gc := medianByIters(m, fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", n), w.iters, "cpu-ns/op")
		rawCPU = append(rawCPU, [2]float64{fx, rc / maxY})
		gusCPU = append(gusCPU, [2]float64{fx, gc / maxY})
		c.pointLabel(fx, rc/maxY, fmtDur(rc), colRaw, 16)
		c.pointLabel(fx, gc/maxY, fmtDur(gc), colGus, -10)
	}
	c.series(rawCPU, colRaw)
	c.series(gusCPU, colGus)
	c.legend([][2]string{
		{colRaw, "blocking cgo (cpu-ns/op)"},
		{colGus, "Gusset (cpu-ns/op)"},
	})
	return c.done()
}
