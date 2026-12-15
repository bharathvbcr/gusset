package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestExtendedCommittedRecordingsGenerateWellFormedChartsAndDocs(t *testing.T) {
	// Run from repo root so relative bench/results paths resolve.
	origDir := filepath.Join("..", "..")

	simdFile := mustLoadFile(filepath.Join(origDir, vmResultsDir, "simd-ring-multiversion.txt"))
	wellFormed(t, simdChart(simdFile.ByName))
	simdDoc := renderSIMDTable(simdFile, true)
	if !strings.Contains(simdDoc, "Go SIMD") || !strings.Contains(simdDoc, "Gusset → Rust") {
		t.Fatalf("unexpected SIMD table:\n%s", simdDoc)
	}
	intDoc := renderIntegrationsSIMD(simdFile)
	if !strings.Contains(intDoc, "simd-ring-multiversion.txt") {
		t.Fatalf("unexpected integrations SIMD citation:\n%s", intDoc)
	}

	vmTransport := mustLoadFile(filepath.Join(origDir, vmResultsDir, "transport-after.txt"))
	if err := checkCalibrationAgreement(vmTransport.ByName); err != nil {
		t.Fatalf("Linux VM transport-after.txt failed calibration check: %v", err)
	}
	vmWorks := discoverWorks(vmTransport.ByName)
	if err := checkTransportOrdering(vmTransport.ByName, vmWorks); err != nil {
		t.Fatalf("Linux VM transport-after.txt failed ordering check: %v", err)
	}
	wellFormed(t, crossoverChart(vmTransport.ByName, vmWorks))

	trPath, err := resolveOne(filepath.Join(origDir, transportsResultsDir), "transports-*.txt")
	if err != nil {
		t.Fatalf("resolve transports-*.txt: %v", err)
	}
	thPath, err := resolveOne(filepath.Join(origDir, transportsResultsDir), "threads-*.txt")
	if err != nil {
		t.Fatalf("resolve threads-*.txt: %v", err)
	}
	tf := mustLoadFile(trPath)
	thf := mustLoadFile(thPath)
	if err := checkCalibrationAgreement(tf.ByName); err != nil {
		t.Fatalf("multi-transport recording failed calibration check: %v", err)
	}
	trWorks := discoverTransportWorks(tf.ByName)
	wellFormed(t, transportsLatencyChart(tf.ByName, trWorks))
	wellFormed(t, transportsThreadsChart(thf.ByName))
	trDoc := renderTransportsDoc(tf, thf, trWorks, "4 goroutines")
	for _, want := range []string{"raw cgo", "purego", "Gusset", "wazero", "Unix-socket IPC", "Decision bands"} {
		if !strings.Contains(trDoc, want) {
			t.Errorf("multi-transport doc missing %q", want)
		}
	}
}
