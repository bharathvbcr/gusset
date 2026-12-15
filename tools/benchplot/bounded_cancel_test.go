package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func scalingSample(threads, rss, vsz, nsOp float64) []benchfile.Sample {
	return []benchfile.Sample{{
		"peakThreads": threads,
		"peakRSSmib":  rss,
		"peakVSZmib":  vsz,
		"ns/op":       nsOp,
	}}
}

func makeScalingDataset(transport string, threads, rss, vsz, nsOp []float64) map[string][]benchfile.Sample {
	concs := []int{32, 128}
	m := map[string][]benchfile.Sample{}
	for i, c := range concs {
		name := fmt.Sprintf("BenchmarkThreadScaling/%s/conc%d", transport, c)
		m[name] = scalingSample(threads[i], rss[i], vsz[i], nsOp[i])
	}
	return m
}

func TestThreadAndMemChartsWithAndWithoutBoundedCgo(t *testing.T) {
	concs := []int{32, 128}
	raw := makeScalingDataset("RawCgo", []float64{28, 90}, []float64{11.4, 16.9}, []float64{480000, 484000}, []float64{15e6, 58e6})
	bounded := makeScalingDataset("RawCgoBounded", []float64{12, 12}, []float64{10.2, 12.1}, []float64{479000, 479100}, []float64{15.2e6, 58.5e6})
	gus := makeScalingDataset("Gusset", []float64{11, 15}, []float64{10.7, 13.7}, []float64{479500, 479900}, []float64{15.4e6, 59.2e6})

	// 3-transport mode renders bounded cgo series.
	tSVG := threadChart(raw, bounded, gus, concs)
	wellFormed(t, tSVG)
	for _, want := range []string{"blocking cgo", "bounded cgo", "Gusset", colBounded} {
		if !strings.Contains(tSVG, want) {
			t.Errorf("3-transport threadChart missing %q", want)
		}
	}

	mSVG := memChart(raw, bounded, gus, concs, "RSS", "sub")
	wellFormed(t, mSVG)
	for _, want := range []string{"blocking cgo", "bounded cgo", "Gusset", colBounded} {
		if !strings.Contains(mSVG, want) {
			t.Errorf("3-transport memChart missing %q", want)
		}
	}

	// 2-transport fallback omits bounded cgo cleanly.
	tSVG2 := threadChart(raw, nil, gus, concs)
	wellFormed(t, tSVG2)
	if strings.Contains(tSVG2, "bounded cgo") {
		t.Errorf("2-transport threadChart unexpectedly contains bounded cgo")
	}
}

func TestGalleryChartsSupportOptionalBoundedCgo(t *testing.T) {
	concs := []int{32, 128}
	raw := makeScalingDataset("RawCgo", []float64{28, 90}, []float64{11.4, 16.9}, []float64{480000, 484000}, []float64{15e6, 58e6})
	bounded := makeScalingDataset("RawCgoBounded", []float64{12, 12}, []float64{10.2, 12.1}, []float64{479000, 479100}, []float64{15.2e6, 58.5e6})
	before := makeScalingDataset("Gusset", []float64{11, 14}, []float64{10.5, 13.5}, []float64{479500, 479900}, []float64{15.5e6, 59.5e6})
	after := makeScalingDataset("Gusset", []float64{11, 15}, []float64{10.7, 13.7}, []float64{479500, 479900}, []float64{15.4e6, 59.2e6})

	timeSVG := scalingTimeChart(raw, bounded, before, after, concs)
	wellFormed(t, timeSVG)
	if !strings.Contains(timeSVG, "bounded cgo") {
		t.Errorf("scalingTimeChart with bounded data missing 'bounded cgo'")
	}

	threadsSVG := scalingThreadsChart(raw, bounded, before, after, concs)
	wellFormed(t, threadsSVG)
	if !strings.Contains(threadsSVG, "bounded cgo") {
		t.Errorf("scalingThreadsChart with bounded data missing 'bounded cgo'")
	}

	pRaw := map[string][]benchfile.Sample{"BenchmarkThreadPressure/10000000it-7000us/RawCgo/conc512": {{"peakThreads": 200}}}
	pBounded := map[string][]benchfile.Sample{"BenchmarkThreadPressure/10000000it-7000us/RawCgoBounded/conc512": {{"peakThreads": 12}}}
	pGus := map[string][]benchfile.Sample{"BenchmarkThreadPressure/10000000it-7000us/Gusset/conc512": {{"peakThreads": 21}}}

	pSVG := pressureChart(pRaw, pBounded, pGus, pRaw, nil, pGus, pGus)
	wellFormed(t, pSVG)
	if !strings.Contains(pSVG, "bounded cgo") {
		t.Errorf("pressureChart with darwin bounded data missing 'bounded cgo'")
	}
	if strings.Contains(pSVG, "NaN") {
		t.Errorf("pressureChart leaked NaN into SVG")
	}
}

func TestCancelChartAndDocTables(t *testing.T) {
	cm := map[string][]benchfile.Sample{
		"BenchmarkCancelUnderLoad/RawCgoBounded": {{"caller-ns/op": 14.0e6, "timeout-ns": 1.0e6}},
		"BenchmarkCancelUnderLoad/Gusset":        {{"caller-ns/op": 1.2e6, "timeout-ns": 1.0e6}},
	}
	svg := cancelChart(cm)
	wellFormed(t, svg)
	for _, want := range []string{"bounded cgo", "Gusset", "1.0 ms deadline", "14.0 ms", "1.2 ms"} {
		if !strings.Contains(svg, want) {
			t.Errorf("cancelChart missing %q", want)
		}
	}

	tm := dataset(
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/RawCgo/noop", 16) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/Gusset/noop", 1340) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/RawCgo/noop", 2) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/Gusset/noop", 2660) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/RawCgo/10000it-7us", 7000) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverSerial/Gusset/10000it-7us", 9000) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/RawCgo/10000it-7us", 500) },
		func() (string, []benchfile.Sample) { return ns("BenchmarkCrossoverParallel/Gusset/10000it-7us", 3000) },
	)
	works := []workPoint{{iters: 0, label: "noop"}, {iters: 10000, label: "7 µs"}}
	concs := []int{32, 128}
	raw := makeScalingDataset("RawCgo", []float64{28, 90}, []float64{11.4, 16.9}, []float64{480000, 484000}, []float64{15e6, 58e6})
	bounded := makeScalingDataset("RawCgoBounded", []float64{12, 12}, []float64{10.2, 12.1}, []float64{479000, 479100}, []float64{15.2e6, 58.5e6})
	gus := makeScalingDataset("Gusset", []float64{11, 15}, []float64{10.7, 13.7}, []float64{479500, 479900}, []float64{15.4e6, 59.2e6})

	tables := renderDocTables(tm, raw, bounded, gus, cm, works, concs, "18 goroutines")
	for _, want := range []string{
		"peak threads, bounded cgo",
		"peak RSS, bounded cgo",
		"wall clock, bounded cgo",
		"Cancellation under load",
		"14.0 ms",
		"1.2 ms",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("renderDocTables missing %q:\n%s", want, tables)
		}
	}
}
