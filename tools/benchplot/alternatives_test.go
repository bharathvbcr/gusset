package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestMedianAndSpread(t *testing.T) {
	samples := []benchfile.Sample{
		{"ns/op": 100},
		{"ns/op": 102},
		{"ns/op": 98},
		{"ns/op": 100},
		{"ns/op": 104},
		{"ns/op": 96},
	}
	med, spread, ok := medianAndSpread(samples, "ns/op")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if med != 100 {
		t.Errorf("median = %v, want 100", med)
	}
	if spread != 4 {
		t.Errorf("spread = %v, want 4", spread)
	}
	got := fmtDurSpread(samples, "ns/op")
	if got != "100.00 ns (±4%)" {
		t.Errorf("fmtDurSpread = %q, want %q", got, "100.00 ns (±4%)")
	}
}

func TestRenderAlternativesDocBlockAndChart(t *testing.T) {
	tm := map[string][]benchfile.Sample{}
	scaling := map[string]map[string][]benchfile.Sample{}
	works := []workPoint{{iters: 0, label: "noop"}, {iters: 1000, label: "1 µs"}}
	concs := []int{32, 2048}

	for idx, tr := range altTransports {
		base := float64((idx + 1) * 100)
		for _, w := range works {
			frag := "noop"
			if w.iters > 0 {
				frag = "1000it-1us"
			}
			tm["BenchmarkCrossoverSerial/"+tr.key+"/"+frag] = []benchfile.Sample{
				{"ns/op": base + float64(w.iters), "allocs/op": float64(idx)},
				{"ns/op": base + float64(w.iters) + 10, "allocs/op": float64(idx)},
			}
			tm["BenchmarkCrossoverParallel/"+tr.key+"/"+frag] = []benchfile.Sample{
				{"ns/op": (base + float64(w.iters)) / 2, "allocs/op": float64(idx)},
				{"ns/op": (base + float64(w.iters)) / 2, "allocs/op": float64(idx)},
			}
		}
		scaling[tr.key] = map[string][]benchfile.Sample{
			"BenchmarkThreadScaling/" + tr.key + "/conc32": {
				{"ns/op": 1e8, "peakThreads": 10, "peakRSSmib": 20},
			},
			"BenchmarkThreadScaling/" + tr.key + "/conc2048": {
				{"ns/op": 5e9, "peakThreads": float64(10 + idx*5), "peakRSSmib": 30},
			},
		}
	}

	ds := &altDataset{
		transportFile: &benchfile.File{Path: "bench/results/alternatives/transport-test.txt"},
		tm:            tm,
		scaling:       scaling,
		works:         works,
		concs:         concs,
		parallel:      "4 goroutines",
	}

	svg := alternativesChart(ds)
	if !strings.HasPrefix(svg, "<svg ") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("invalid SVG envelope")
	}
	for _, tr := range altTransports {
		if !strings.Contains(svg, tr.label) {
			t.Errorf("SVG missing legend label %q", tr.label)
		}
	}

	md := renderAlternativesDocBlock(ds)
	for _, want := range []string{"Pure Go", "Raw cgo", "purego (dlopen)", "Wasm (wazero)", "Gusset", "gRPC (UDS)", "Isolate (JSON pipe)", "allocs/op (noop)", "2048 peak RSS"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown block missing %q", want)
		}
	}
}
