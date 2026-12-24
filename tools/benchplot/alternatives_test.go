package main

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func TestAlternativesAndIsolateChartsValidSVG(t *testing.T) {
	tm := map[string][]benchfile.Sample{
		"BenchmarkCrossoverSerial/RawCgo/noop":           {{"ns/op": 60}},
		"BenchmarkCrossoverSerial/RawCgo/1000it-1us":     {{"ns/op": 1300}},
		"BenchmarkCrossoverSerial/BoundedCgo/noop":       {{"ns/op": 120}},
		"BenchmarkCrossoverSerial/BoundedCgo/1000it-1us": {{"ns/op": 1380}},
		"BenchmarkCrossoverSerial/Gusset/noop":           {{"ns/op": 3600}},
		"BenchmarkCrossoverSerial/Gusset/1000it-1us":     {{"ns/op": 4900}},
		"BenchmarkCrossoverParallel/RawCgo/noop":         {{"ns/op": 16}},
		"BenchmarkCrossoverParallel/RawCgo/1000it-1us":   {{"ns/op": 420}},
		"BenchmarkCrossoverParallel/BoundedCgo/noop":     {{"ns/op": 190}},
		"BenchmarkCrossoverParallel/BoundedCgo/1000it-1us": {
			{"ns/op": 540},
		},
		"BenchmarkCrossoverParallel/Gusset/noop":       {{"ns/op": 2800}},
		"BenchmarkCrossoverParallel/Gusset/1000it-1us": {{"ns/op": 2700}},
	}
	am := map[string][]benchfile.Sample{
		"BenchmarkAlternativesSerial/PureGo/noop":         {{"ns/op": 1.2}},
		"BenchmarkAlternativesSerial/PureGo/1000it-1us":   {{"ns/op": 1300}},
		"BenchmarkAlternativesSerial/Wazero/noop":         {{"ns/op": 75}},
		"BenchmarkAlternativesSerial/Wazero/1000it-1us":   {{"ns/op": 1400}},
		"BenchmarkAlternativesSerial/Purego/noop":         {{"ns/op": 480}},
		"BenchmarkAlternativesSerial/Purego/1000it-1us":   {{"ns/op": 1770}},
		"BenchmarkAlternativesParallel/PureGo/noop":       {{"ns/op": 0.5}},
		"BenchmarkAlternativesParallel/PureGo/1000it-1us": {{"ns/op": 310}},
		"BenchmarkAlternativesParallel/Wazero/noop":       {{"ns/op": 37}},
		"BenchmarkAlternativesParallel/Wazero/1000it-1us": {{"ns/op": 365}},
		"BenchmarkAlternativesParallel/Purego/noop":       {{"ns/op": 145}},
		"BenchmarkAlternativesParallel/Purego/1000it-1us": {{"ns/op": 550}},
	}
	im := map[string][]benchfile.Sample{
		"BenchmarkProcCallEcho":       {{"ns/op": 268000, "B/op": 1122, "allocs/op": 14}},
		"BenchmarkSupervisorCallEcho": {{"ns/op": 264000, "B/op": 1120, "allocs/op": 14}},
		"BenchmarkSupervisorRestart":  {{"ns/op": 7000000, "B/op": 60166, "allocs/op": 146}},
	}
	works := []workPoint{{0, "noop"}, {1000, "1 µs"}}

	altSVG := alternativesChart(tm, am, works)
	if err := xml.Unmarshal([]byte(altSVG), new(any)); err != nil {
		t.Fatalf("alternativesChart produced invalid XML: %v", err)
	}
	if strings.Contains(altSVG, "NaN") {
		t.Fatalf("alternativesChart contains NaN")
	}
	for _, want := range []string{"PureGo", "RawCgo", "BoundedCgo", dylibBaselineLabel, "wazero", "Gusset"} {
		if !strings.Contains(altSVG, want) {
			t.Errorf("alternativesChart missing label %q", want)
		}
	}

	isoSVG := isolateChart(im)
	if err := xml.Unmarshal([]byte(isoSVG), new(any)); err != nil {
		t.Fatalf("isolateChart produced invalid XML: %v", err)
	}
	if strings.Contains(isoSVG, "NaN") {
		t.Fatalf("isolateChart contains NaN")
	}
	for _, want := range []string{"Proc.Call", "Supervisor.Call", "SupervisorRestart"} {
		if !strings.Contains(isoSVG, want) {
			t.Errorf("isolateChart missing label %q", want)
		}
	}

	altDoc := renderAlternativesTables(tm, am, im, works, "4 goroutines")
	for _, want := range []string{"PureGo", "RawCgo", "BoundedCgo", dylibBaselineLabel, "wazero", "Gusset", "SupervisorRestart"} {
		if !strings.Contains(altDoc, want) {
			t.Errorf("renderAlternativesTables missing %q", want)
		}
	}

	intDoc := renderIntegrationsBlock(tm, am, im)
	for _, want := range []string{"CGO_ENABLED=0", "wazero", dylibBaselineLabel, "Proc.Call", "SupervisorRestart"} {
		if !strings.Contains(intDoc, want) {
			t.Errorf("renderIntegrationsBlock missing %q", want)
		}
	}
}
