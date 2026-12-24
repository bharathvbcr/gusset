package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func ratioArms(serial, parallel []float64) []crossoverArm {
	labels := []string{"noop", "718 ns", "7 µs", "72 µs", "720 µs"}
	arms := make([]crossoverArm, len(serial))
	for i := range serial {
		arms[i] = crossoverArm{label: labels[i], serial: serial[i], parallel: parallel[i]}
	}
	return arms
}

// A limit holds from an arm upward. A single size under the limit with a larger
// one over it is noise, and calling it the crossover would send an adopter below
// the line the data actually supports.
func TestHoldsFromIgnoresADipBelowALargerFailure(t *testing.T) {
	arms := ratioArms(
		[]float64{80, 1.5, 3.0, 1.5, 1.2},
		[]float64{80, 1.5, 3.0, 1.5, 1.2},
	)
	got := holdsFrom(arms, 2, func(a crossoverArm) float64 { return a.serial })
	if got != 3 {
		t.Fatalf("holdsFrom = %d, want 3 (72 µs): the dip at 718 ns is below a failure at 7 µs", got)
	}
}

func TestHoldsFromWhenNoArmQualifies(t *testing.T) {
	arms := ratioArms([]float64{80, 9, 5, 4, 3}, []float64{80, 9, 5, 4, 3})
	ratio := func(a crossoverArm) float64 { return a.serial }
	if got := holdsFrom(arms, 2, ratio); got != len(arms) {
		t.Fatalf("holdsFrom = %d, want %d (none)", got, len(arms))
	}
	cell := withinCell(arms, 2, ratio)
	for _, want := range []string{"no arm", "720 µs", "3.00×"} {
		if !strings.Contains(cell, want) {
			t.Errorf("cell %q does not mention %q", cell, want)
		}
	}
}

func TestWithinCellWhenEveryArmQualifies(t *testing.T) {
	arms := ratioArms([]float64{1.05, 1.04, 1.03, 1.02, 1.01}, []float64{1, 1, 1, 1, 1})
	cell := withinCell(arms, 1.10, func(a crossoverArm) float64 { return a.serial })
	if !strings.Contains(cell, "every arm") || !strings.Contains(cell, "noop") {
		t.Fatalf("cell %q should say every arm, down to noop", cell)
	}
}

func TestAheadCellNamesTheArmsGussetWon(t *testing.T) {
	arms := ratioArms([]float64{80, 3, 1.2, 1.1, 0.97}, []float64{80, 3, 1.2, 1.1, 1.0})
	serial := func(a crossoverArm) float64 { return a.serial }
	parallel := func(a crossoverArm) float64 { return a.parallel }
	if got := aheadCell(arms, serial); got != "720 µs (0.97×)" {
		t.Errorf("serial ahead cell = %q", got)
	}
	if got := aheadCell(arms, parallel); got != "none of the 5 arms" {
		t.Errorf("parallel ahead cell = %q (a tie at 1.00× is not a win)", got)
	}
}

// The generated block is built from the transport recording's names and
// medians, ratios read per iteration count rather than per name.
func TestCrossoverArmsAndBlockFromARecording(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/RawCgo/noop", 10, 10, 10) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/Gusset/noop", 100, 100, 100) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/RawCgo/noop", 1, 1, 1) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/Gusset/noop", 50, 50, 50) },
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/10000it-7us", 7000, 7000, 7000, 7000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/10000it-7us", 8400, 8400, 8400, 8400)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/10000it-6us", 500, 500, 500, 500)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/10000it-6us", 3000, 3000, 3000, 3000)
		},
	)
	works := []workPoint{{iters: 0, label: "noop"}, {iters: 10000, label: "7 µs"}}
	arms := crossoverArms(m, works)
	if len(arms) != 2 || arms[0].serial != 10 || arms[1].serial != 1.2 || arms[1].parallel != 6 {
		t.Fatalf("arms = %+v", arms)
	}
	lo, hi := repetitions(m, works)
	if lo != 3 || hi != 4 {
		t.Fatalf("repetitions = %d..%d, want 3..4", lo, hi)
	}
	out := renderCrossover(arms, lo, hi, "18 goroutines")
	for _, want := range []string{
		"| serial | from 7 µs (1.20×); not at noop (10.0×) |",
		"| 18 goroutines | no arm; the largest, 7 µs, is 6.00× |",
		"none of the 2 arms",
		"The arms recorded are noop and 7 µs, 3 to 4 repetitions each.",
		"within 2× of raw cgo", "within 1.1× of raw cgo",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("block does not contain %q:\n%s", want, out)
		}
	}
}

func nsCPU(name string, wall, cpu float64) (string, []benchfile.Sample) {
	return name, []benchfile.Sample{
		{"ns/op": wall, "cpu-ns/op": cpu},
		{"ns/op": wall, "cpu-ns/op": cpu},
	}
}

func TestCPUCostAndConcurrencyTablesAndChart(t *testing.T) {
	cm := dataset(
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/RawCgo/conc1/noop", 60, 62)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/Gusset/conc1/noop", 3000, 9000)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/RawCgo/conc2/noop", 30, 62)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/Gusset/conc2/noop", 2900, 6400)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/RawCgo/conc1/1000it-1us", 1300, 1400)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/Gusset/conc1/1000it-1us", 4200, 12600)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/RawCgo/conc2/1000it-1us", 700, 1400)
		},
		func() (string, []benchfile.Sample) {
			return nsCPU("BenchmarkCrossoverConcurrency/Gusset/conc2/1000it-1us", 3200, 8400)
		},
	)

	works := discoverConcurrencyWorks(cm)
	callers := discoverConcurrencyCallers(cm)
	if len(works) != 2 || len(callers) != 2 || callers[0] != 1 || callers[1] != 2 {
		t.Fatalf("discovered works=%+v callers=%+v", works, callers)
	}

	cpuTable := renderCPUCostTable(cm, works)
	for _, want := range []string{"3.00 cores", "9.00 µs", "145×"} {
		if !strings.Contains(cpuTable, want) {
			t.Errorf("CPU cost table missing %q:\n%s", want, cpuTable)
		}
	}

	concTable := renderConcurrencyTable(cm, works, callers)
	for _, want := range []string{"| noop | 1 |", "| noop | 2 |", "| 1 µs | 1 |", "| 1 µs | 2 |"} {
		if !strings.Contains(concTable, want) {
			t.Errorf("concurrency table missing %q:\n%s", want, concTable)
		}
	}

	svg := concurrencyChart(cm, callers)
	wellFormed(t, svg)
	if !strings.Contains(svg, "cpu-ns/op") {
		t.Errorf("concurrencyChart missing cpu-ns/op subtitle")
	}
}

func TestWakeupTableGroupsByProcs(t *testing.T) {
	wf := &benchfile.File{
		Rows: []benchfile.Row{
			{Name: "BenchmarkCoLocatedWakeup/callers1", Procs: 2, Sample: benchfile.Sample{"p50-late-ns/op": 4000, "p95-late-ns/op": 180000}},
			{Name: "BenchmarkCoLocatedWakeup/callers1", Procs: 3, Sample: benchfile.Sample{"p50-late-ns/op": 320000, "p95-late-ns/op": 1200000}},
			{Name: "BenchmarkCoLocatedWakeup/callers2", Procs: 2, Sample: benchfile.Sample{"p50-late-ns/op": 1700, "p95-late-ns/op": 240000}},
			{Name: "BenchmarkCoLocatedWakeup/callers2", Procs: 3, Sample: benchfile.Sample{"p50-late-ns/op": 19000, "p95-late-ns/op": 840000}},
		},
	}
	out := renderWakeupTable(wf)
	for _, want := range []string{"| 2 | 4.00 µs | 180.00 µs | 1.70 µs | 240.00 µs |", "| 3 | 320.00 µs | 1.2 ms | 19.00 µs | 840.00 µs |"} {
		if !strings.Contains(out, want) {
			t.Errorf("wakeup table missing %q:\n%s", want, out)
		}
	}
}

func TestWithinCellWithCIQualifiesThresholdOverlap(t *testing.T) {
	arms := []crossoverArm{
		{label: "noop", serial: 80, serialHi: 90},
		{label: "718 ns", serial: 3.09, serialHi: 3.95},
		{label: "7 µs", serial: 1.24, serialHi: 1.36},  // firmly under 2x
		{label: "72 µs", serial: 1.06, serialHi: 1.15}, // median under 1.1x, upper bound crosses 1.1x
		{label: "720 µs", serial: 1.02, serialHi: 1.05},
	}
	ratio := func(a crossoverArm) float64 { return a.serial }
	ratioHi := func(a crossoverArm) float64 { return a.serialHi }

	// 2x limit: upper bound 1.36x stays under 2x -> no overlap note.
	loose := withinCellWithCI(arms, crossoverLoose, ratio, ratioHi)
	if loose != "from 7 µs (1.24×); not at 718 ns (3.09×)" {
		t.Errorf("loose cell = %q, want no overlap note", loose)
	}

	// 1.1x limit: 72 µs median is 1.06x but upper bound 1.15x crosses 1.1x.
	tight := withinCellWithCI(arms, crossoverTight, ratio, ratioHi)
	wantTight := "from 72 µs (1.06×; 95% CI up to 1.15× crosses 1.1×); not at 7 µs (1.24×)"
	if tight != wantTight {
		t.Errorf("tight cell = %q, want %q", tight, wantTight)
	}

	// Every arm qualifies by median, but upper bound crosses 2x.
	allArms := []crossoverArm{
		{label: "noop", serial: 1.80, serialHi: 2.15},
		{label: "7 µs", serial: 1.20, serialHi: 1.30},
	}
	allCell := withinCellWithCI(allArms, crossoverLoose, ratio, ratioHi)
	wantAll := "every arm, down to noop (1.80×; 95% CI up to 2.15× crosses 2×)"
	if allCell != wantAll {
		t.Errorf("every-arm cell = %q, want %q", allCell, wantAll)
	}
}

func TestRenderCostTableIncludesConfidenceIntervals(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000it-700ns", 700, 700, 700, 700, 700, 700)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000it-700ns", 1800, 2000, 2000, 2000, 2000, 2500)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/1000it-700ns", 45, 45, 45, 45, 45, 45)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/1000it-700ns", 2700, 2700, 2700, 2700, 2700, 2700)
		},
	)
	works := []workPoint{{iters: 1000, label: "700 ns"}}
	table := renderCostTable(m, works, "8 goroutines")
	for _, want := range []string{"700.00 ns ± 0%", "2.00 µs ± 25%", "45.00 ns ± 0%", "2.70 µs ± 0%"} {
		if !strings.Contains(table, want) {
			t.Errorf("cost table missing %q:\n%s", want, table)
		}
	}
}
