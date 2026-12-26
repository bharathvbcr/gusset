package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// discoverSpinWorks pulls the serial work sizes from a spin-policy recording
// (BenchmarkCrossoverSerial/Gusset/...), ascending by iteration count.
func discoverSpinWorks(m map[string][]benchfile.Sample) []workPoint {
	const pre = "BenchmarkCrossoverSerial/Gusset/"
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
		fatal(fmt.Errorf("found %d work sizes in spin-policy results; need at least 2", len(out)))
	}
	return out
}

// discoverSpinConcurrencies pulls the concurrency levels from
// BenchmarkCrossoverConcurrency/Gusset/conc<N>/... in ascending order.
func discoverSpinConcurrencies(m map[string][]benchfile.Sample) []int {
	const pre = "BenchmarkCrossoverConcurrency/Gusset/conc"
	seen := map[int]bool{}
	for name := range m {
		if !strings.HasPrefix(name, pre) {
			continue
		}
		rest := strings.TrimPrefix(name, pre)
		concStr, _, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(concStr); err == nil {
			seen[n] = true
		}
	}
	out := make([]int, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Ints(out)
	return out
}

// fmtCPUWithCores renders CPU time per op alongside the implied active core
// count (cpu-ns/op divided by wall ns/op).
func fmtCPUWithCores(cpuNS, wallNS float64) string {
	if wallNS <= 0 {
		return fmtDur(cpuNS)
	}
	return fmt.Sprintf("%s (%.2f×)", fmtDur(cpuNS), cpuNS/wallNS)
}

// renderSpinPolicyTables renders the R15 spin-policy comparison tables
// (SpinBalanced vs SpinLowCPU) from the committed spin-policy recording.
func renderSpinPolicyTables(sm map[string][]benchfile.Sample) string {
	works := discoverSpinWorks(sm)
	concs := discoverSpinConcurrencies(sm)

	var b strings.Builder
	b.WriteString("\n**Spin policy comparison (`SpinBalanced` vs `SpinLowCPU`).** " +
		"Medians from the committed spin-policy recording (`make bench-spin-policy`), showing wall-clock `ns/op` and process CPU time `cpu-ns/op` (`CPU / wall` in parentheses is the average active core count per call).\n\n")
	b.WriteString("| work per call | SpinBalanced wall | SpinBalanced CPU (cores) | SpinLowCPU wall | SpinLowCPU CPU (cores) |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	for _, w := range works {
		bw := medianByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "ns/op")
		bc := medianByIters(sm, "BenchmarkCrossoverSerial/Gusset/", w.iters, "cpu-ns/op")
		lw := medianByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "ns/op")
		lc := medianByIters(sm, "BenchmarkCrossoverSerial/LowCPU/", w.iters, "cpu-ns/op")
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s |\n",
			w.label, fmtDur(bw), fmtCPUWithCores(bc, bw), fmtDur(lw), fmtCPUWithCores(lc, lw)))
	}

	if len(concs) > 0 {
		// Find the 10_000-iteration (~10 µs) work size label for the concurrency table.
		const concIters = 10_000
		concLabel := "10k iters"
		for _, w := range works {
			if w.iters == concIters {
				concLabel = w.label
				break
			}
		}
		b.WriteString(fmt.Sprintf("\n**Concurrency sweep (`%s` work per call).** Wall-clock and CPU time per call across `1/2/4/8` concurrent callers.\n\n", concLabel))
		b.WriteString("| callers | SpinBalanced wall | SpinBalanced CPU | SpinLowCPU wall | SpinLowCPU CPU |\n")
		b.WriteString("| ---: | ---: | ---: | ---: | ---: |\n")
		for _, c := range concs {
			gp := fmt.Sprintf("BenchmarkCrossoverConcurrency/Gusset/conc%d/", c)
			lp := fmt.Sprintf("BenchmarkCrossoverConcurrency/LowCPU/conc%d/", c)
			bw := medianByIters(sm, gp, concIters, "ns/op")
			bc := medianByIters(sm, gp, concIters, "cpu-ns/op")
			lw := medianByIters(sm, lp, concIters, "ns/op")
			lc := medianByIters(sm, lp, concIters, "cpu-ns/op")
			b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s |\n",
				c, fmtDur(bw), fmtDur(bc), fmtDur(lw), fmtDur(lc)))
		}
	}

	if _, ok := sm["BenchmarkCoLocatedWakeup/SpinBalanced"]; ok {
		b.WriteString("\n**Co-located goroutine wakeup latency.** Wakeup overshoot for a goroutine sleeping 200 µs alongside continuous serial Gusset calls.\n\n")
		b.WriteString("| policy | wakeup overshoot | CPU time / cycle |\n")
		b.WriteString("| --- | ---: | ---: |\n")
		for _, policy := range []string{"SpinBalanced", "SpinLowCPU"} {
			key := "BenchmarkCoLocatedWakeup/" + policy
			wake := mustMedian(sm, key, "wakeup-ns/op")
			cpu := mustMedian(sm, key, "cpu-ns/op")
			b.WriteString(fmt.Sprintf("| `%s` | %s | %s |\n", policy, fmtDur(wake), fmtDur(cpu)))
		}
	}

	return b.String()
}
