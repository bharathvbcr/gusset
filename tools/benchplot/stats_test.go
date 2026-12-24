package main

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestMedianCIOrders(t *testing.T) {
	// Fewer than 6 samples cannot produce a finite 95% confidence interval for
	// the median (matches benchstat's "need >= 6 samples" threshold).
	for n := 1; n <= 5; n++ {
		lo, hi := medianCIOrders(n, 0.95)
		if lo >= 1 && hi <= n {
			t.Errorf("medianCIOrders(%d, 0.95) = (%d, %d), expected unbounded bound for n < 6", n, lo, hi)
		}
	}
	// n=6: [1, 6] (min to max); n=10: [2, 9].
	for _, tc := range []struct {
		n      int
		wantLo int
		wantHi int
	}{
		{6, 1, 6},
		{10, 2, 9},
	} {
		lo, hi := medianCIOrders(tc.n, 0.95)
		if lo != tc.wantLo || hi != tc.wantHi {
			t.Errorf("medianCIOrders(%d, 0.95) = (%d, %d), want (%d, %d)", tc.n, lo, hi, tc.wantLo, tc.wantHi)
		}
	}
}

func TestSummarizeAndPctRange(t *testing.T) {
	// n < 6 yields ± ∞.
	_, short := ns("short", 100, 102, 104, 106, 108)
	s := summarize(short, "ns/op")
	if s.hasCI() {
		t.Fatalf("expected no finite CI for n=5, got [%v, %v]", s.lo, s.hi)
	}
	if got := fmtWithCI(fmtDur(s.median), s); got != "104.00 ns ± ∞" {
		t.Errorf("fmtWithCI(n=5) = %q, want %q", got, "104.00 ns ± ∞")
	}

	// n = 6 identical values yields ± 0%.
	_, flat := ns("flat", 21, 21, 21, 21, 21, 21)
	s = summarize(flat, "ns/op")
	if !s.hasCI() || s.pctRange() != "0%" {
		t.Errorf("flat n=6: hasCI=%v pctRange=%q, want true, 0%%", s.hasCI(), s.pctRange())
	}

	// Zero median with zero bounds yields 0%; sign mismatch yields ?.
	zero := statSummary{median: 0, lo: 0, hi: 0, n: 6, ok: true}
	if got := zero.pctRange(); got != "0%" {
		t.Errorf("zero.pctRange() = %q, want 0%%", got)
	}
	mixed := statSummary{median: 5, lo: -1, hi: 10, n: 6, ok: true}
	if got := mixed.pctRange(); got != "?" {
		t.Errorf("mixed.pctRange() = %q, want ?", got)
	}
	inf := statSummary{median: 5, lo: math.Inf(-1), hi: math.Inf(1), n: 3, ok: true}
	if got := inf.pctRange(); got != "∞" {
		t.Errorf("inf.pctRange() = %q, want ∞", got)
	}
}

// Pin our 95% CI formatting directly against benchstat's output on the
// committed crossover recording (transport-linux-amd64-go1.27.0-rust1.100.1.txt).
func TestCommittedCrossoverIntervalsMatchBenchstat(t *testing.T) {
	hits, err := filepath.Glob(filepath.Join("..", "..", resultsDir, "transport-*.txt"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("want exactly one committed transport recording, got %v (err %v)", hits, err)
	}
	f, err := benchfile.Parse(hits[0])
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		prefix string
		iters  int
		want   string
	}{
		{"BenchmarkCrossoverSerial/PureGo/", 1000, "1.31 µs ± 2%"},
		{"BenchmarkCrossoverSerial/RawCgo/", 1000, "1.34 µs ± 2%"},
		{"BenchmarkCrossoverSerial/Gusset/", 1000, "5.91 µs ± 27%"},
		{"BenchmarkCrossoverParallel/PureGo/", 1000, "326.00 ns ± 2%"},
		{"BenchmarkCrossoverParallel/RawCgo/", 1000, "432.05 ns ± 3%"},
		{"BenchmarkCrossoverParallel/Gusset/", 1000, "3.00 µs ± 10%"},
		{"BenchmarkCrossoverSerial/PureGo/", 10000, "12.94 µs ± 1%"},
		{"BenchmarkCrossoverSerial/RawCgo/", 10000, "12.97 µs ± 3%"},
		{"BenchmarkCrossoverSerial/Gusset/", 10000, "20.84 µs ± 21%"},
		{"BenchmarkCrossoverParallel/PureGo/", 10000, "3.29 µs ± 8%"},
		{"BenchmarkCrossoverParallel/RawCgo/", 10000, "4.18 µs ± 3%"},
		{"BenchmarkCrossoverParallel/Gusset/", 10000, "5.79 µs ± 5%"},
	}
	for _, tc := range cases {
		s := summarizeByIters(f.ByName, tc.prefix, tc.iters, "ns/op")
		got := fmtWithCI(fmtDur(s.median), s)
		if got != tc.want {
			t.Errorf("%s (%dit) = %q, want %q", tc.prefix, tc.iters, got, tc.want)
		}
	}
}
