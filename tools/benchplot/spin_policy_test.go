package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func spinSample(name string, wall, cpu float64) (string, []benchfile.Sample) {
	return name, []benchfile.Sample{
		{"ns/op": wall, "cpu-ns/op": cpu},
		{"ns/op": wall, "cpu-ns/op": cpu},
	}
}

func TestRenderSpinPolicyTables(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/noop", 3500, 10000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/noop", 80000, 95000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/Gusset/10000it-12us", 20000, 56000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverSerial/LowCPU/10000it-12us", 90000, 105000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/Gusset/conc1/10000it-12us", 20000, 56000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/LowCPU/conc1/10000it-12us", 90000, 105000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/Gusset/conc2/10000it-12us", 22000, 48000)
		},
		func() (string, []benchfile.Sample) {
			return spinSample("BenchmarkCrossoverConcurrency/LowCPU/conc2/10000it-12us", 45000, 55000)
		},
		func() (string, []benchfile.Sample) {
			return "BenchmarkCoLocatedWakeup/SpinBalanced", []benchfile.Sample{
				{"ns/op": 750000, "cpu-ns/op": 2100000, "wakeup-ns/op": 550000},
			}
		},
		func() (string, []benchfile.Sample) {
			return "BenchmarkCoLocatedWakeup/SpinLowCPU", []benchfile.Sample{
				{"ns/op": 255000, "cpu-ns/op": 365000, "wakeup-ns/op": 55000},
			}
		},
	)

	out := renderSpinPolicyTables(m)
	for _, want := range []string{
		"Spin policy comparison",
		"| noop | 3.50 µs | 10.00 µs (2.86×) | 80.00 µs | 95.00 µs (1.19×) |",
		"| 12 µs | 20.00 µs | 56.00 µs (2.80×) | 90.00 µs | 105.00 µs (1.17×) |",
		"Concurrency sweep (`12 µs` work per call)",
		"| 1 | 20.00 µs | 56.00 µs | 90.00 µs | 105.00 µs |",
		"| 2 | 22.00 µs | 48.00 µs | 45.00 µs | 55.00 µs |",
		"Co-located goroutine wakeup latency",
		"| `SpinBalanced` | 550.00 µs | 2.1 ms |",
		"| `SpinLowCPU` | 55.00 µs | 365.00 µs |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
