package main

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func fmtCount(v float64) string {
	return strings.TrimSuffix(strings.TrimSuffix(fmtDur(v), " ns"), ".00")
}

// A chart that is not well-formed XML renders as a broken image in the README
// and nothing else notices, because the file is only ever compared to itself.
func wellFormed(t *testing.T, svg string) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(svg))
	for {
		if _, err := d.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatalf("not well-formed XML: %v", err)
		}
	}
}

func countBars(svg string) int {
	// Bars are the only rects with rounded corners of 2; the card is rx=6 and
	// the legend swatches are rx=2 too, so subtract those separately.
	return strings.Count(svg, `rx="2"/>`)
}

func TestBarChartDrawsOneBarPerPresentValue(t *testing.T) {
	groups := []string{"a", "b", "c"}
	ss := []barSeries{
		{"before", colBefore, []float64{100, 200, nan()}},
		{"after", colGus, []float64{10, 20, 30}},
	}
	svg := barChart("t", "s", "y", groups, ss, true, fmtDur)
	wellFormed(t, svg)
	// 5 bars + 2 legend swatches. The NaN slot must be empty, not a zero-height
	// bar and not a bar at the axis: a missing "before" is not a measurement.
	if got, want := countBars(svg), 5+2; got != want {
		t.Errorf("rx=2 rects = %d, want %d (5 bars + 2 legend swatches)", got, want)
	}
	if strings.Contains(svg, "NaN") {
		t.Error("a NaN leaked into the SVG")
	}
}

func TestBarChartLinearAxisStartsAtZero(t *testing.T) {
	svg := barChart("t", "s", "y", []string{"a", "b"},
		[]barSeries{{"x", colRaw, []float64{157, 41}}}, false, func(v float64) string { return fmtCount(v) })
	wellFormed(t, svg)
	// A count axis that does not start at zero exaggerates the gap it is there
	// to show; the bottom tick must be the zero label.
	if !strings.Contains(svg, ">0</text>") && !strings.Contains(svg, ">0.00</text>") {
		t.Error("linear axis has no zero tick")
	}
}

func TestNiceStep(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{1, 1}, {1.1, 2}, {3.5, 5}, {5.1, 10}, {42, 50}, {0.07, 0.1},
	} {
		if got := niceStep(tc.in); got != tc.want {
			t.Errorf("niceStep(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestThreadAndMemChartsIncludeBoundedCgo(t *testing.T) {
	mk := func(transport string, threads, rss []float64) map[string][]benchfile.Sample {
		m := map[string][]benchfile.Sample{}
		for i, c := range []int{32, 128} {
			name := "BenchmarkThreadScaling/" + transport + "/conc" + fmtCount(float64(c))
			m[name] = []benchfile.Sample{{"peakThreads": threads[i], "peakRSSmib": rss[i], "ns/op": 1e6}}
		}
		return m
	}
	raw := mk("RawCgo", []float64{35, 65}, []float64{10, 16})
	bnd := mk("BoundedCgo", []float64{11, 12}, []float64{9, 15})
	gus := mk("Gusset", []float64{8, 9}, []float64{9, 18})

	tSVG := threadChart(raw, bnd, gus, []int{32, 128})
	wellFormed(t, tSVG)
	for _, want := range []string{"blocking cgo", "bounded cgo (semaphore)", "Gusset"} {
		if !strings.Contains(tSVG, want) {
			t.Errorf("threadChart missing %q", want)
		}
	}

	mSVG := memChart(raw, bnd, gus, []int{32, 128}, "t", "s")
	wellFormed(t, mSVG)
	if !strings.Contains(mSVG, "bounded cgo (semaphore)") {
		t.Error("memChart missing bounded cgo legend entry")
	}
}

func TestIsolateChartIsWellFormed(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) { return ns("BenchmarkProcCallEcho", 280000) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkSupervisorCallEcho", 285000) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkSupervisorRestart", 7600000) },
	)
	svg := isolateChart(m)
	wellFormed(t, svg)
	for _, want := range []string{"Proc.Call echo", "Supervisor.Call echo", "Supervisor restart"} {
		if !strings.Contains(svg, want) {
			t.Errorf("isolateChart missing %q", want)
		}
	}
}

func TestPressureSamplesAggregatesAcrossCalibratedNames(t *testing.T) {
	m := map[string][]benchfile.Sample{
		"BenchmarkThreadPressure/10000000it-7105us/RawCgo/conc512": {{"peakThreads": 120}, {"peakThreads": 122}},
		"BenchmarkThreadPressure/10000000it-7112us/RawCgo/conc512": {{"peakThreads": 124}, {"peakThreads": 126}},
		"BenchmarkThreadPressure/10000000it-7098us/RawCgo/conc512": {{"peakThreads": 128}, {"peakThreads": 130}},
	}
	got := pressureSamples(m, "RawCgo")
	if len(got) != 6 {
		t.Fatalf("pressureSamples returned %d samples, want 6", len(got))
	}
	s := summarize(got, "peakThreads")
	if !s.hasCI() || s.median != 125 {
		t.Fatalf("summarize = %+v, want median 125 with finite CI", s)
	}
}

func TestPressureChartLabelsMultiRunAndSingleRun(t *testing.T) {
	makeSamples := func(transport string, vals ...float64) map[string][]benchfile.Sample {
		m := map[string][]benchfile.Sample{}
		for i, v := range vals {
			name := "BenchmarkThreadPressure/10000000it-" + string(rune('7')) + "10" + string(rune('0'+i)) + "us/" + transport + "/conc512"
			m[name] = []benchfile.Sample{{"peakThreads": v}}
		}
		return m
	}

	// Mixed: host has 6 isolated reps (95% CI), VM has 1 single-run rep (n=1).
	svg := pressureChart(
		"darwin arm64, 18 cores",
		makeSamples("RawCgo", 120, 122, 124, 126, 128, 130),
		makeSamples("BoundedCgo", 11, 11, 12, 12, 12, 12),
		makeSamples("Gusset", 20, 20, 20, 20, 20, 20),
		makeSamples("RawCgo", 41),
		makeSamples("Gusset", 7),
		makeSamples("Gusset", 10),
	)
	wellFormed(t, svg)
	for _, want := range []string{"125 ± 4%", "12 ± 8%", "20 ± 0%", "41 (n=1)", "7 (n=1)", "10 (n=1)", "n=1 marks single-run recordings"} {
		if !strings.Contains(svg, want) {
			t.Errorf("pressureChart SVG missing %q", want)
		}
	}

	// All multi-run (n=6): subtitle reflects multi-run isolated processes with no n=1 caveat.
	svgMulti := pressureChart(
		"darwin arm64, 18 cores",
		makeSamples("RawCgo", 120, 122, 124, 126, 128, 130),
		makeSamples("BoundedCgo", 12, 12, 12, 12, 12, 12),
		makeSamples("Gusset", 20, 20, 20, 20, 20, 20),
		makeSamples("RawCgo", 40, 40, 41, 41, 42, 42),
		makeSamples("Gusset", 7, 7, 7, 7, 7, 7),
		makeSamples("Gusset", 10, 10, 10, 10, 10, 10),
	)
	wellFormed(t, svgMulti)
	if strings.Contains(svgMulti, "(n=1)") {
		t.Error("all-multi-run pressureChart SVG unexpectedly contains (n=1)")
	}
	if !strings.Contains(svgMulti, "Medians ± 95% CI across isolated processes.") {
		t.Error("all-multi-run pressureChart SVG missing multi-run subtitle")
	}
}
