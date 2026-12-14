package main

import (
	"math"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func approxEq(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestSummarizeEmptyAndSingleSample(t *testing.T) {
	if _, ok := summarizeValues(nil); ok {
		t.Fatal("empty slice returned ok=true")
	}

	st, ok := summarizeValues([]float64{42.5})
	if !ok {
		t.Fatal("single sample returned ok=false")
	}
	if st.N != 1 || st.Median != 42.5 || st.Min != 42.5 || st.Max != 42.5 || st.IQR != 0 {
		t.Fatalf("unexpected n=1 stats: %+v", st)
	}
	if st.HasCI {
		t.Fatalf("n=1 should not have a 95%% CI: %+v", st)
	}
	if _, _, wok := st.whiskerBounds(); wok {
		t.Fatal("n=1 should not fabricate whisker bounds")
	}
}

func TestSummarizeBelowCIThresholdN5(t *testing.T) {
	// n=5: even [min, max] has coverage 1 - 2/32 = 93.75% < 95%, so HasCI must be false.
	in := []float64{50, 10, 40, 20, 30}
	st, ok := summarizeValues(in)
	if !ok {
		t.Fatal("summarizeValues(n=5) returned ok=false")
	}
	// Verify caller slice was not mutated.
	if in[0] != 50 || in[1] != 10 {
		t.Fatalf("caller slice was mutated: %v", in)
	}
	if st.N != 5 || st.Min != 10 || st.Max != 50 || st.Median != 30 {
		t.Fatalf("unexpected n=5 stats: %+v", st)
	}
	// Lower half [10, 20] -> Q1=15; upper half [40, 50] -> Q3=45; IQR=30.
	if st.Q1 != 15 || st.Q3 != 45 || st.IQR != 30 {
		t.Fatalf("unexpected n=5 quartiles: Q1=%v Q3=%v IQR=%v", st.Q1, st.Q3, st.IQR)
	}
	if st.HasCI {
		t.Fatalf("n=5 should not have a 95%% CI: %+v", st)
	}
	lo, hi, wok := st.whiskerBounds()
	if !wok || lo != 10 || hi != 50 {
		t.Fatalf("n=5 whiskerBounds = (%v, %v, %v), want (10, 50, true)", lo, hi, wok)
	}
}

func TestSummarizeFixtureN6AndDarwin2048Audit(t *testing.T) {
	// Exact darwin conc2048 samples from bench/results/crossover/scaling-*.txt (in ns/op).
	gusSamples := []benchfile.Sample{
		{"ns/op": 910702986},
		{"ns/op": 945711847},
		{"ns/op": 948981389},
		{"ns/op": 982340583},
		{"ns/op": 975434806},
		{"ns/op": 980282458},
	}
	rawSamples := []benchfile.Sample{
		{"ns/op": 869090000},
		{"ns/op": 868972125},
		{"ns/op": 879660222},
		{"ns/op": 874031292},
		{"ns/op": 891166819},
		{"ns/op": 874963556},
	}

	gus, ok := summarize(gusSamples, "ns/op")
	if !ok || !gus.HasCI {
		t.Fatalf("gus n=6 stats missing CI: %+v", gus)
	}
	raw, ok := summarize(rawSamples, "ns/op")
	if !ok || !raw.HasCI {
		t.Fatalf("raw n=6 stats missing CI: %+v", raw)
	}

	// For n=6, exact nonparametric 95% CI is [min, max] (coverage 96.875%).
	if gus.CILo != 910702986 || gus.CIHi != 982340583 {
		t.Errorf("gus n=6 95%% CI = [%v, %v], want [910702986, 982340583]", gus.CILo, gus.CIHi)
	}
	if raw.CILo != 868972125 || raw.CIHi != 891166819 {
		t.Errorf("raw n=6 95%% CI = [%v, %v], want [868972125, 891166819]", raw.CILo, raw.CIHi)
	}

	// Verify audited darwin conc2048 values:
	// Gusset 962.21 ms (IQR 34.57 ms) vs RawCgo 874.50 ms (IQR 10.57 ms), 3.27x IQR.
	if !approxEq(gus.Median/1e6, 962.21, 0.01) {
		t.Errorf("gus median = %.4f ms, want ~962.21 ms", gus.Median/1e6)
	}
	if !approxEq(gus.IQR/1e6, 34.57, 0.01) {
		t.Errorf("gus IQR = %.4f ms, want ~34.57 ms", gus.IQR/1e6)
	}
	if !approxEq(raw.Median/1e6, 874.50, 0.01) {
		t.Errorf("raw median = %.4f ms, want ~874.50 ms", raw.Median/1e6)
	}
	if !approxEq(raw.IQR/1e6, 10.57, 0.01) {
		t.Errorf("raw IQR = %.4f ms, want ~10.57 ms", raw.IQR/1e6)
	}
	if ratio := gus.IQR / raw.IQR; !approxEq(ratio, 3.27, 0.01) {
		t.Errorf("IQR ratio = %.4f, want ~3.27", ratio)
	}
}

func TestSummarizeFixtureN10(t *testing.T) {
	// Sorted: 10, 12, 13, 14, 15, 17, 18, 19, 20, 25
	// Median = (15+17)/2 = 16
	// Lower half [10, 12, 13, 14, 15] -> Q1 = 13
	// Upper half [17, 18, 19, 20, 25] -> Q3 = 19, IQR = 6
	// For n=10, 2*(C(10,0)+C(10,1))/1024 = 22/1024 = 0.02148 <= 0.05,
	// while k=2 gives 112/1024 = 0.109 > 0.05. So 95% CI = [vs[1], vs[8]] = [12, 20].
	in := []float64{25, 10, 19, 14, 17, 12, 20, 15, 13, 18}
	st, ok := summarizeValues(in)
	if !ok {
		t.Fatal("summarizeValues(n=10) returned ok=false")
	}
	if st.N != 10 || st.Min != 10 || st.Max != 25 || st.Median != 16 {
		t.Fatalf("unexpected n=10 stats: %+v", st)
	}
	if st.Q1 != 13 || st.Q3 != 19 || st.IQR != 6 {
		t.Fatalf("unexpected n=10 quartiles: Q1=%v Q3=%v IQR=%v", st.Q1, st.Q3, st.IQR)
	}
	if !st.HasCI || st.CILo != 12 || st.CIHi != 20 {
		t.Fatalf("n=10 95%% CI = (%v, %v, hasCI=%v), want (12, 20, true)", st.CILo, st.CIHi, st.HasCI)
	}
	// Symmetric half-width: max(16-12, 20-16)/16 * 100 = 25%.
	if pct, ok := st.ciHalfPct(); !ok || !approxEq(pct, 25.0, 1e-9) {
		t.Errorf("ciHalfPct = (%v, %v), want (25, true)", pct, ok)
	}
}
