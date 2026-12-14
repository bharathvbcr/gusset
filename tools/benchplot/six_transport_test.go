package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func sixTransportDataset() (map[string][]benchfile.Sample, []workPoint) {
	works := []workPoint{
		{iters: 0, label: "noop"},
		{iters: 1000, label: "1 µs"},
		{iters: 100000, label: "130 µs"},
		{iters: 1000000, label: "1.3 ms"},
	}
	suffixes := map[int]string{
		0:       "noop",
		1000:    "1000it-1us",
		100000:  "100000it-130us",
		1000000: "1000000it-1300us",
	}
	baseOverhead := map[string]float64{
		"PureGo": 2.5,
		"RawCgo": 45,
		"Purego": 450,
		"Gusset": 3500,
		"Wasm":   60,
		"GRPC":   300000,
	}
	m := map[string][]benchfile.Sample{}
	for _, w := range works {
		suf := suffixes[w.iters]
		workNs := float64(w.iters) * 1.3
		for _, tr := range allTransports {
			serialNs := baseOverhead[tr.arm] + workNs
			parNs := serialNs / 4
			if tr.arm == "Gusset" && w.iters == 0 {
				parNs = serialNs * 1.5
			}
			kS, vS := ns("BenchmarkCrossoverSerial/"+tr.arm+"/"+suf, serialNs, serialNs, serialNs)
			kP, vP := ns("BenchmarkCrossoverParallel/"+tr.arm+"/"+suf, parNs, parNs, parNs)
			m[kS] = vS
			m[kP] = vP
		}
	}
	return m, works
}

func sixTransportScaling() ([]scalingSeries, []int) {
	concs := []int{32, 128, 512, 2048}
	var out []scalingSeries
	for i, tr := range allTransports {
		m := map[string][]benchfile.Sample{}
		for _, c := range concs {
			threads := 8.0 + float64(i)
			if tr.arm == "RawCgo" || tr.arm == "Purego" {
				threads = float64(c)/2 + 10
			}
			name := "BenchmarkThreadScaling/" + tr.arm + "/conc" + itoa(c)
			m[name] = []benchfile.Sample{
				{
					"ns/op":       float64(c) * 3e6,
					"peakThreads": threads,
					"peakRSSmib":  20.0 + threads*0.1,
					"peakVSZmib":  1500.0 + threads*64.0,
				},
			}
		}
		out = append(out, scalingSeries{spec: tr, samples: m})
	}
	return out, concs
}

func itoa(n int) string {
	switch n {
	case 32:
		return "32"
	case 128:
		return "128"
	case 512:
		return "512"
	case 2048:
		return "2048"
	default:
		return ""
	}
}

func TestSixTransportTablesAndCharts(t *testing.T) {
	tm, works := sixTransportDataset()
	scaling, concs := sixTransportScaling()

	if err := checkCalibrationAgreement(tm); err != nil {
		t.Fatalf("six-transport calibration agreement failed: %v", err)
	}
	if err := checkTransportOrdering(tm, works); err != nil {
		t.Fatalf("six-transport ordering failed: %v", err)
	}

	gotTransports := detectTransports(tm, works)
	if len(gotTransports) != 6 {
		t.Fatalf("detectTransports = %d, want 6", len(gotTransports))
	}

	lo, hi := repetitions(tm, works)
	if lo != 3 || hi != 3 {
		t.Fatalf("repetitions = %d..%d, want 3..3", lo, hi)
	}

	doc := renderDocTables(tm, scaling, works, concs, "4 goroutines")
	for _, want := range []string{
		"| work per call | Pure Go | cgo | purego | Gusset | Wasm | gRPC | Gusset ÷ cgo |",
		"*Serial (one call at a time):*",
		"*Parallel (4 goroutines):*",
		"*Peak OS threads:*",
		"*Peak resident memory (RSS):*",
		"*Wall clock per batch:*",
		"| in-flight calls | Pure Go | cgo | purego | Gusset | Wasm | gRPC |",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("renderDocTables missing %q:\n%s", want, doc)
		}
	}

	crossSVG := crossoverChart(tm, works)
	wellFormed(t, crossSVG)
	for _, label := range []string{"Pure Go", "purego", "Gusset", "Wasm", "gRPC", "blocking cgo (1×)"} {
		if !strings.Contains(crossSVG, label) {
			t.Errorf("crossoverChart missing legend entry %q", label)
		}
	}

	threadsSVG := threadChart(scaling, concs)
	wellFormed(t, threadsSVG)
	for _, label := range []string{"Pure Go", "blocking cgo", "purego", "Gusset", "Wasm", "gRPC"} {
		if !strings.Contains(threadsSVG, label) {
			t.Errorf("threadChart missing legend entry %q", label)
		}
	}

	memSVG := memChart(scaling, concs, "Peak RSS", "sub")
	wellFormed(t, memSVG)
	for _, label := range []string{"Pure Go", "blocking cgo", "purego", "Gusset", "Wasm", "gRPC"} {
		if !strings.Contains(memSVG, label) {
			t.Errorf("memChart missing legend entry %q", label)
		}
	}
}

func TestSixTransportCalibrationAgreementRejectsOneOutlier(t *testing.T) {
	tm, _ := sixTransportDataset()
	// Contaminate just the GRPC arm by >10% on 1000000it.
	delete(tm, "BenchmarkCrossoverSerial/GRPC/1000000it-1300us")
	k, v := ns("BenchmarkCrossoverSerial/GRPC/1000000it-1600us", 1900000)
	tm[k] = v

	err := checkCalibrationAgreement(tm)
	if err == nil {
		t.Fatal("six-transport dataset with >10% GRPC calibration drift was accepted")
	}
	if !strings.Contains(err.Error(), "disagree by") {
		t.Errorf("unexpected error: %v", err)
	}
}

// Historical two-transport Linux VM files under bench/results/linux-amd64-vm/
// must continue to parse and chart without requiring the four new transports.
func TestHistoricalTwoTransportVMFilesStillChart(t *testing.T) {
	vmDir := filepath.Join("..", "..", vmResultsDir)
	rawFile, err := benchfile.Parse(filepath.Join(vmDir, "scaling-rawcgo.txt"))
	if err != nil {
		t.Fatalf("parse vm scaling-rawcgo.txt: %v", err)
	}
	gusFile, err := benchfile.Parse(filepath.Join(vmDir, "scaling-gusset-after.txt"))
	if err != nil {
		t.Fatalf("parse vm scaling-gusset-after.txt: %v", err)
	}
	concs := discoverConcurrencies(rawFile.ByName)
	series := []scalingSeries{
		{spec: transportByArm("RawCgo"), samples: rawFile.ByName},
		{spec: transportByArm("Gusset"), samples: gusFile.ByName},
	}

	wellFormed(t, threadChart(series, concs))
	wellFormed(t, memChart(series, concs, "VM RSS", "sub"))
}
