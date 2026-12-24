package main

import (
	"math"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestComputeStatsAndSpreadPct(t *testing.T) {
	// Exact samples from BenchmarkCrossoverSerial/Gusset/1000it-697ns-18 in the
	// committed darwin/arm64 transport recording.
	_, samples := ns("BenchmarkCrossoverSerial/Gusset/1000it-697ns",
		20023, 2773, 2189, 2358, 2141, 2124, 2338, 2150, 2063, 2050)
	st, ok := computeStats(samples, "ns/op")
	if !ok {
		t.Fatal("computeStats returned ok=false")
	}
	if st.min != 2050 || st.max != 20023 || st.med != 2169.5 || st.count != 10 {
		t.Fatalf("stats = %+v, want min=2050 med=2169.5 max=20023 count=10", st)
	}
	if math.Abs(st.spreadPct()-828.4397) > 0.1 {
		t.Fatalf("spreadPct = %.4f, want ~828.44", st.spreadPct())
	}
	if !st.isHighSpread() {
		t.Fatal("828.4% spread should be flagged as high variance")
	}

	got := fmtDurSpread(st)
	for _, want := range []string{"2.17 µs", "2.05 µs–20.02 µs", "⚠ 828.4%"} {
		if !strings.Contains(got, want) {
			t.Errorf("fmtDurSpread = %q, missing %q", got, want)
		}
	}
}

func TestFmtSpreadNormalAndSingleSample(t *testing.T) {
	single := sampleStats{min: 100, med: 100, max: 100, count: 1}
	if got := fmtDurSpread(single); got != "100.00 ns" {
		t.Errorf("single fmtDurSpread = %q, want 100.00 ns", got)
	}
	if got := fmtIntSpread(single); got != "100" {
		t.Errorf("single fmtIntSpread = %q, want 100", got)
	}
	if got := fmtMiBSpread(sampleStats{min: 10.5, med: 10.5, max: 10.5, count: 1}); got != "10.5 MiB" {
		t.Errorf("single fmtMiBSpread = %q, want 10.5 MiB", got)
	}

	tight := sampleStats{min: 100, med: 105, max: 110, count: 6}
	if tight.isHighSpread() {
		t.Errorf("9.5%% spread should not be flagged as high variance")
	}
	if got := fmtDurSpread(tight); got != "105.00 ns (100.00 ns–110.00 ns)" {
		t.Errorf("tight fmtDurSpread = %q", got)
	}
	if got := fmtIntSpread(sampleStats{min: 21, med: 21, max: 21, count: 6}); got != "21 (21–21)" {
		t.Errorf("flat fmtIntSpread = %q, want 21 (21–21)", got)
	}
	if got := fmtMiBSpread(sampleStats{min: 10.0, med: 11.4, max: 12.6, count: 6}); got != "11.4 MiB (10.0–12.6)" {
		t.Errorf("fmtMiBSpread = %q, want 11.4 MiB (10.0–12.6)", got)
	}
}

func TestRenderCostTableFlagsHighVarianceOutlier(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/noop", 16, 16.2, 16.5)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/noop", 1300, 1340, 1380)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/noop", 1.5, 1.5, 1.6)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/noop", 2600, 2660, 2700)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000it-718ns", 700, 702, 710)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000it-697ns",
				20023, 2773, 2189, 2358, 2141, 2124, 2338, 2150, 2063, 2050)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/1000it-718ns", 44, 45, 46)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/1000it-697ns", 2600, 2730, 2860)
		},
	)
	works := []workPoint{{iters: 0, label: "noop"}, {iters: 1000, label: "718 ns"}}
	table := renderCostTable(m, works, "18 goroutines")

	for _, want := range []string{
		"16.20 ns ± ∞ (16.00 ns–16.50 ns)",
		"2.17 µs ± 28% (2.05 µs–20.02 µs) ⚠ 828.4%",
		"**High-variance rows**",
		"`BenchmarkCrossoverSerial/Gusset/1000it-697ns`",
		"**828.4%** spread across 10 samples",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("cost table missing %q:\n%s", want, table)
		}
	}
}
