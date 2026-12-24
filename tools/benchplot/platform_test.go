package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// A recording filed in the other platform's directory would be printed under a
// heading naming the wrong machine.
func TestCheckPlatformRefusesAMisfiledRecording(t *testing.T) {
	linux := fileProvenance{File: "transport-x.txt", Goos: "linux", Goarch: "amd64"}
	if err := checkPlatform(linux, "linux/amd64"); err != nil {
		t.Fatalf("matching platform refused: %v", err)
	}
	if err := checkPlatform(linux, "darwin/arm64"); err == nil || !strings.Contains(err.Error(), "charted as darwin/arm64") {
		t.Fatalf("misfiled recording: err = %v, want a refusal naming darwin/arm64", err)
	}
	if err := checkPlatform(fileProvenance{File: "bare.txt"}, "darwin/arm64"); err == nil {
		t.Fatal("a recording with no goos/goarch was accepted")
	}
}

// One block carries both platforms, each under its own name, and only the one
// with the extra arms gets their columns.
func TestRenderDocTablesKeepsPlatformsApart(t *testing.T) {
	tm, rm, sm, gm := multiArmSamples()
	full := platformData{name: "linux/amd64", tm: tm, works: discoverWorks(tm), parallel: "4 goroutines",
		raw: rm, sem: sm, gus: gm, concs: []int{32, 2048}}

	pair := full
	pair.name, pair.parallel, pair.sem = "darwin/arm64", "18 goroutines", nil
	pair.tm = nil
	for name, samples := range tm {
		if strings.Contains(name, "/RawCgo/") || strings.Contains(name, "/Gusset/") {
			pair.tm = mergeSamples(pair.tm, map[string][]benchfile.Sample{name: samples})
		}
	}

	block := renderDocTables(pair, full)
	darwin, linux, ok := strings.Cut(block, "does (linux/amd64).**")
	if !ok || !strings.Contains(darwin, "does (darwin/arm64).**") {
		t.Fatalf("block does not head both platforms:\n%s", block)
	}
	for _, want := range []string{"| cgo, 18 goroutines |", "| peak threads, cgo | peak threads, Gusset |",
		"for blocking cgo and **40 MiB** for Gusset, over 30 and 1 extra OS threads"} {
		if !strings.Contains(darwin, want) {
			t.Errorf("two-transport tables missing %q:\n%s", want, darwin)
		}
	}
	if strings.Contains(darwin, "SemCgo") || strings.Contains(darwin, "PureGo") {
		t.Errorf("two-transport tables name a transport that was not recorded:\n%s", darwin)
	}
	for _, want := range []string{"PureGo, serial", "peak threads, SemCgo", ", and **40 MiB** for Gusset, over 30, 1, and 1 extra"} {
		if !strings.Contains(linux, want) {
			t.Errorf("five-transport tables missing %q:\n%s", want, linux)
		}
	}
}
