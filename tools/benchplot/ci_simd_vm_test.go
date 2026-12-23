package main

import (
	"math"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestBinomial95RankMatchesBenchstat(t *testing.T) {
	// Exact two-sided 95% nonparametric median CI order-statistic ranks:
	// n < 6: no 95% CI (0)
	// n = 6..8: [x[0], x[n-1]] (rank 1)
	// n = 9..11: [x[1], x[n-2]] (rank 2)
	// n = 12..14: [x[2], x[n-3]] (rank 3)
	for _, tc := range []struct {
		n    int
		want int
	}{
		{0, 0}, {1, 0}, {5, 0},
		{6, 1}, {7, 1}, {8, 1},
		{9, 2}, {10, 2}, {11, 2},
		{12, 3}, {14, 3},
	} {
		if got := binomial95Rank(tc.n); got != tc.want {
			t.Errorf("binomial95Rank(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

func TestMedianCIAndFmtDurCI(t *testing.T) {
	// Fewer than 6 samples => ± ∞
	_, small := ns("Bench", 100, 102, 104, 106, 108)
	med, lo, hi, ok := medianCI(small, "ns/op")
	if !ok || med != 104 || !math.IsNaN(lo) || !math.IsNaN(hi) {
		t.Fatalf("n=5: got (%v, %v, %v, %v)", med, lo, hi, ok)
	}
	if s, ok := fmtDurCI(small, "ns/op"); !ok || s != "104.00 ns ± ∞" {
		t.Fatalf("fmtDurCI(n=5) = (%q, %v), want %q", s, ok, "104.00 ns ± ∞")
	}

	// 6 samples: median = 1000 ns, interval = [950, 1050] => ± 5%
	_, six := ns("Bench", 1050, 950, 1000, 1000, 980, 1020)
	med, lo, hi, ok = medianCI(six, "ns/op")
	if !ok || med != 1000 || lo != 950 || hi != 1050 {
		t.Fatalf("n=6: got (%v, %v, %v, %v)", med, lo, hi, ok)
	}
	if s, ok := fmtDurCI(six, "ns/op"); !ok || s != "1.00 µs ± 5%" {
		t.Fatalf("fmtDurCI(n=6) = (%q, %v), want %q", s, ok, "1.00 µs ± 5%")
	}
}

func TestRenderSIMDBlockIncludesCopyZeroCopyAndBaselines(t *testing.T) {
	makeSIMDFile := func(mult float64) *benchfile.File {
		m := dataset(
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/256B/GoScalar", 150, 150, 150, 150, 150, 150)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/256B/GoSIMD", 90, 90, 90, 90, 90, 90)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/256B/Gusset", 3700*mult, 3700*mult, 3700*mult, 3700*mult, 3700*mult, 3700*mult)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/4000B/GoScalar", 2200, 2200, 2200, 2200, 2200, 2200)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/4000B/GoSIMD", 1200, 1200, 1200, 1200, 1200, 1200)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/4000B/Gusset", 5000*mult, 5000*mult, 5000*mult, 5000*mult, 5000*mult, 5000*mult)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/65536B/GoScalar", 36000, 36000, 36000, 36000, 36000, 36000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/65536B/GoSIMD", 20000, 20000, 20000, 20000, 20000, 20000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/65536B/GussetCopy", 18000*mult, 18000*mult, 18000*mult, 18000*mult, 18000*mult, 18000*mult)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/65536B/GussetZeroCopy", 8000*mult, 8000*mult, 8000*mult, 8000*mult, 8000*mult, 8000*mult)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/1048576B/GoScalar", 600000, 600000, 600000, 600000, 600000, 600000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/1048576B/GoSIMD", 330000, 330000, 330000, 330000, 330000, 330000)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/1048576B/GussetCopy", 400000*mult, 400000*mult, 400000*mult, 400000*mult, 400000*mult, 400000*mult)
			},
			func() (string, []benchfile.Sample) {
				return ns("BenchmarkSumSquares/1048576B/GussetZeroCopy", 100000*mult, 100000*mult, 100000*mult, 100000*mult, 100000*mult, 100000*mult)
			},
		)
		return &benchfile.File{ByName: m}
	}

	out := renderSIMDBlock(makeSIMDFile(1.0), makeSIMDFile(1.0), makeSIMDFile(3.0))
	for _, want := range []string{
		"| Input | Go scalar | Go SIMD | Gusset (copy) | Gusset (zero-copy) |",
		"— (inline)",
		"± 0%",
		"Baseline x86-64 (SSE2)",
		"`-C target-cpu=native`",
		"Multiversioned (default)",
		"GB/s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SIMD block missing %q:\n%s", want, out)
		}
	}
}

func TestRenderVMCrossoverAndTransportBlocks(t *testing.T) {
	tm := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/noop", 50, 50, 50, 50, 50, 50)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/noop", 3500, 3500, 3500, 3500, 3500, 3500)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/noop", 15, 15, 15, 15, 15, 15)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/noop", 2800, 2800, 2800, 2800, 2800, 2800)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/10000it-12us", 12000, 12000, 12000, 12000, 12000, 12000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/10000it-12us", 18000, 18000, 18000, 18000, 18000, 18000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/10000it-12us", 4000, 4000, 4000, 4000, 4000, 4000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/10000it-12us", 5400, 5400, 5400, 5400, 5400, 5400)
		},
	)
	works := []workPoint{{iters: 0, label: "noop"}, {iters: 10000, label: "12 µs"}}
	block := renderVMCrossoverBlock(tm, works, "4 goroutines")
	for _, want := range []string{
		"cgo, 4 goroutines",
		"± 0%",
		"**Where the crossover is.**",
		"from 12 µs",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("VM crossover block missing %q:\n%s", want, block)
		}
	}
	svg := vmCrossoverChart(tm, works)
	wellFormed(t, svg)

	ct := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/buf64k/serial/pipe", 90000, 90000, 90000, 90000, 90000, 90000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/buf64k/serial/ring", 70000, 70000, 70000, 70000, 70000, 70000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/noop/serial/pipe", 5000, 5000, 5000, 5000, 5000, 5000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/noop/serial/ring", 3500, 3500, 3500, 3500, 3500, 3500)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/noop/parallel/pipe", 4500, 4500, 4500, 4500, 4500, 4500)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/noop/parallel/ring", 2600, 2600, 2600, 2600, 2600, 2600)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin10us/serial/pipe", 20000, 20000, 20000, 20000, 20000, 20000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin10us/serial/ring", 17000, 17000, 17000, 17000, 17000, 17000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin10us/parallel/pipe", 7200, 7200, 7200, 7200, 7200, 7200)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin10us/parallel/ring", 5600, 5600, 5600, 5600, 5600, 5600)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin100us/serial/pipe", 155000, 155000, 155000, 155000, 155000, 155000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin100us/serial/ring", 150000, 150000, 150000, 150000, 150000, 150000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin100us/parallel/pipe", 63000, 63000, 63000, 63000, 63000, 63000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCompletionTransport/spin100us/parallel/ring", 56000, 56000, 56000, 56000, 56000, 56000)
		},
	)
	ctBlock := renderVMTransportBlock(ct)
	for _, want := range []string{"64 KiB buffer", "ring (adaptive)", "± 0%", "-30.0%"} {
		if !strings.Contains(ctBlock, want) {
			t.Errorf("VM transport block missing %q:\n%s", want, ctBlock)
		}
	}
}
