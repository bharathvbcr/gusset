package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestRenderConcurrencyTableAndChart(t *testing.T) {
	f := &benchfile.File{
		Env: &benchfile.Env{Raw: map[string]string{"uname": "Linux 6.18 x86_64"}},
		ByName: map[string][]benchfile.Sample{
			"BenchmarkCrossoverConcurrency/RawCgo/conc1/noop":           {{"ns/op": 50, "cpu-ns/op": 50}},
			"BenchmarkCrossoverConcurrency/Gusset/conc1/noop":           {{"ns/op": 4000, "cpu-ns/op": 11000}},
			"BenchmarkCrossoverConcurrency/RawCgo/conc2/noop":           {{"ns/op": 30, "cpu-ns/op": 60}},
			"BenchmarkCrossoverConcurrency/Gusset/conc2/noop":           {{"ns/op": 3500, "cpu-ns/op": 8000}},
			"BenchmarkCrossoverConcurrency/RawCgo/conc1/100000it-120us": {{"ns/op": 120000, "cpu-ns/op": 120000}},
			"BenchmarkCrossoverConcurrency/Gusset/conc1/100000it-120us": {{"ns/op": 148000, "cpu-ns/op": 320000}},
			"BenchmarkCrossoverConcurrency/RawCgo/conc2/100000it-120us": {{"ns/op": 62000, "cpu-ns/op": 124000}},
			"BenchmarkCrossoverConcurrency/Gusset/conc2/100000it-120us": {{"ns/op": 78000, "cpu-ns/op": 225000}},
		},
	}

	concs := discoverConcLevels(f.ByName)
	if len(concs) != 2 || concs[0] != 1 || concs[1] != 2 {
		t.Fatalf("discoverConcLevels = %v, want [1 2]", concs)
	}
	works := discoverConcWorks(f.ByName)
	if len(works) != 2 || works[0].iters != 0 || works[1].iters != 100000 {
		t.Fatalf("discoverConcWorks = %+v, want [noop, 100000it]", works)
	}

	table := renderConcurrencyTable(f, concs, works)
	for _, want := range []string{
		"Concurrency sweep and CPU-time cost (`cpu-ns/op`)",
		"| 1 | noop |",
		"| 2 | 120 µs |",
		"Linux 6.18 x86_64",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}

	svg := concurrencyCPUChart(f.ByName, concs, works)
	for _, want := range []string{
		"<svg ",
		"CPU time per call across concurrency (120 µs Rust work)",
		"blocking cgo (cpu-ns/op)",
		"Gusset (cpu-ns/op)",
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("svg missing %q", want)
		}
	}
}
