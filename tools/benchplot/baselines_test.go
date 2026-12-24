package main

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func multiArmSamples() (map[string][]benchfile.Sample, map[string][]benchfile.Sample, map[string][]benchfile.Sample, map[string][]benchfile.Sample) {
	s := func(ns float64) []benchfile.Sample {
		return []benchfile.Sample{
			{"ns/op": ns},
			{"ns/op": ns},
		}
	}
	transport := map[string][]benchfile.Sample{
		"BenchmarkCrossoverSerial/PureGo/noop":               s(1.2),
		"BenchmarkCrossoverSerial/RawCgo/noop":               s(58.0),
		"BenchmarkCrossoverSerial/SemCgo/noop":               s(120.0),
		"BenchmarkCrossoverSerial/Gusset/noop":               s(3800.0),
		"BenchmarkCrossoverParallel/PureGo/noop":             s(0.5),
		"BenchmarkCrossoverParallel/RawCgo/noop":             s(17.0),
		"BenchmarkCrossoverParallel/SemCgo/noop":             s(160.0),
		"BenchmarkCrossoverParallel/Gusset/noop":             s(2600.0),
		"BenchmarkCrossoverSerial/PureGo/1000it-1250ns":      s(1250.0),
		"BenchmarkCrossoverSerial/RawCgo/1000it-1250ns":      s(1350.0),
		"BenchmarkCrossoverSerial/SemCgo/1000it-1250ns":      s(1410.0),
		"BenchmarkCrossoverSerial/Gusset/1000it-1250ns":      s(5250.0),
		"BenchmarkCrossoverParallel/PureGo/1000it-1250ns":    s(330.0),
		"BenchmarkCrossoverParallel/RawCgo/1000it-1250ns":    s(420.0),
		"BenchmarkCrossoverParallel/SemCgo/1000it-1250ns":    s(590.0),
		"BenchmarkCrossoverParallel/Gusset/1000it-1250ns":    s(2610.0),
		"BenchmarkCrossoverSerial/PureGo/1000000it-1300us":   s(1300000.0),
		"BenchmarkCrossoverSerial/RawCgo/1000000it-1300us":   s(1300000.0),
		"BenchmarkCrossoverSerial/SemCgo/1000000it-1300us":   s(1305000.0),
		"BenchmarkCrossoverSerial/Gusset/1000000it-1300us":   s(1580000.0),
		"BenchmarkCrossoverParallel/PureGo/1000000it-1300us": s(326000.0),
		"BenchmarkCrossoverParallel/RawCgo/1000000it-1300us": s(334000.0),
		"BenchmarkCrossoverParallel/SemCgo/1000000it-1300us": s(337000.0),
		"BenchmarkCrossoverParallel/Gusset/1000000it-1300us": s(374000.0),
	}
	isolate := map[string][]benchfile.Sample{
		"BenchmarkCrossoverSerial/IsolateIPC/noop":        s(308000.0),
		"BenchmarkCrossoverParallel/IsolateIPC/noop":      s(107000.0),
		"BenchmarkCrossoverSerial/IsolateIPC/1000it":      s(323000.0),
		"BenchmarkCrossoverParallel/IsolateIPC/1000it":    s(105000.0),
		"BenchmarkCrossoverSerial/IsolateIPC/1000000it":   s(1900000.0),
		"BenchmarkCrossoverParallel/IsolateIPC/1000000it": s(545000.0),
	}
	tm := mergeSamples(transport, isolate)

	scale := func(threads, rss, vsz, ns float64) []benchfile.Sample {
		return []benchfile.Sample{
			{
				"peakThreads": threads,
				"peakRSSmib":  rss,
				"peakVSZmib":  vsz,
				"ns/op":       ns,
			},
		}
	}
	raw := map[string][]benchfile.Sample{
		"BenchmarkThreadScaling/RawCgo/conc32":   scale(33, 8.9, 1200, 116e6),
		"BenchmarkThreadScaling/RawCgo/conc2048": scale(63, 15.2, 1504, 6.64e9),
	}
	sem := map[string][]benchfile.Sample{
		"BenchmarkThreadScaling/SemCgo/conc32":   scale(11, 8.6, 1100, 128e6),
		"BenchmarkThreadScaling/SemCgo/conc2048": scale(12, 16.2, 1208, 7.77e9),
	}
	gus := map[string][]benchfile.Sample{
		"BenchmarkThreadScaling/Gusset/conc32":   scale(8, 9.3, 1080, 122e6),
		"BenchmarkThreadScaling/Gusset/conc2048": scale(9, 19.7, 1120, 7.46e9),
	}
	return tm, raw, sem, gus
}

func assertValidSVG(t *testing.T, name, svg string) {
	t.Helper()
	if !strings.HasPrefix(svg, "<svg") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("%s: does not look like an SVG document", name)
	}
	var root any
	if err := xml.Unmarshal([]byte(svg), &root); err != nil {
		t.Fatalf("%s: invalid XML: %v", name, err)
	}
}

func TestFindByItersMatchesCalibratedAndUncalibrated(t *testing.T) {
	tm, _, _, _ := multiArmSamples()

	if got := findByIters(tm, "BenchmarkCrossoverSerial/RawCgo/", 0); got != "BenchmarkCrossoverSerial/RawCgo/noop" {
		t.Errorf("noop lookup = %q", got)
	}
	if got := findByIters(tm, "BenchmarkCrossoverSerial/PureGo/", 1000); got != "BenchmarkCrossoverSerial/PureGo/1000it-1250ns" {
		t.Errorf("calibrated PureGo lookup = %q", got)
	}
	if got := findByIters(tm, "BenchmarkCrossoverSerial/IsolateIPC/", 1000); got != "BenchmarkCrossoverSerial/IsolateIPC/1000it" {
		t.Errorf("uncalibrated IsolateIPC lookup = %q", got)
	}
	if got := findByIters(tm, "BenchmarkCrossoverSerial/IsolateIPC/", 9999); got != "" {
		t.Errorf("missing iters lookup = %q, want empty", got)
	}
}

func TestMultiArmCostAndDocTablesRenderAllBaselines(t *testing.T) {
	tm, rm, sm, gm := multiArmSamples()
	works := discoverWorks(tm)
	if len(works) != 3 {
		t.Fatalf("discoverWorks = %d, want 3", len(works))
	}
	if !hasTransport(tm, "BenchmarkCrossoverSerial/PureGo/", works) {
		t.Fatalf("expected PureGo transport to be detected")
	}
	if !hasTransport(tm, "BenchmarkCrossoverSerial/SemCgo/", works) {
		t.Fatalf("expected SemCgo transport to be detected")
	}
	if !hasTransport(tm, "BenchmarkCrossoverSerial/IsolateIPC/", works) {
		t.Fatalf("expected IsolateIPC transport to be detected")
	}

	block := renderDocTables(platformData{
		name: "linux/amd64", tm: tm, works: works, parallel: "4 goroutines",
		raw: rm, sem: sm, gus: gm, concs: []int{32, 2048},
	})
	for _, want := range []string{
		"PureGo, serial",
		"RawCgo, serial",
		"SemCgo, serial",
		"Gusset, serial",
		"IsolateIPC, serial",
		"PureGo, 4 goroutines",
		"SemCgo, 4 goroutines",
		"IsolateIPC, 4 goroutines",
		"peak threads, SemCgo",
		"peak RSS, SemCgo",
		"wall clock, SemCgo",
		"for SemCgo",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("rendered doc tables missing %q:\n%s", want, block)
		}
	}
}

func TestMultiArmChartsRenderWellFormedSVG(t *testing.T) {
	tm, rm, sm, gm := multiArmSamples()
	works := discoverWorks(tm)
	concs := []int{32, 2048}

	crossSVG := crossoverChart(tm, works)
	assertValidSVG(t, "crossover.svg", crossSVG)
	for _, want := range []string{
		"IsolateIPC (serial)",
		"Gusset (serial)",
		"Gusset (parallel)",
		"SemCgo (parallel)",
		"PureGo (serial)",
	} {
		if !strings.Contains(crossSVG, want) {
			t.Errorf("crossover.svg missing legend entry %q", want)
		}
	}

	threadsSVG := threadChart(rm, sm, gm, concs)
	assertValidSVG(t, "threads.svg", threadsSVG)
	if !strings.Contains(threadsSVG, "SemCgo (channel semaphore)") {
		t.Errorf("threads.svg missing SemCgo legend entry")
	}

	memSVG := memChart(rm, sm, gm, concs, "Peak RSS", "subtitle")
	assertValidSVG(t, "memory.svg", memSVG)
	if !strings.Contains(memSVG, "SemCgo (channel semaphore)") {
		t.Errorf("memory.svg missing SemCgo legend entry")
	}
}
