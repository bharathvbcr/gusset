package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdversarialRenderingAndCheck(t *testing.T) {
	// Verify committed adversarial results parse, validate provenance, and render
	// non-empty Markdown and SVG charts.
	root := filepath.Join("..", "..")
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	storm, err := parseAdvFile(advResultsDir, "storm-*.txt")
	if err != nil {
		t.Fatalf("parseAdvFile(storm): %v", err)
	}
	stream, err := parseAdvFile(advResultsDir, "stream-*.txt")
	if err != nil {
		t.Fatalf("parseAdvFile(stream): %v", err)
	}
	panicF, err := parseAdvFile(advResultsDir, "panic-*.txt")
	if err != nil {
		t.Fatalf("parseAdvFile(panic): %v", err)
	}
	gcF, err := parseAdvFile(advResultsDir, "gc-*.txt")
	if err != nil {
		t.Fatalf("parseAdvFile(gc): %v", err)
	}
	soak, err := parseAdvFile(advResultsDir, "soak-*.txt")
	if err != nil {
		t.Fatalf("parseAdvFile(soak): %v", err)
	}
	pts, err := readSoakJSONL(filepath.Join(advResultsDir, "soak-gusset.jsonl"))
	if err != nil {
		t.Fatalf("readSoakJSONL: %v", err)
	}

	md := renderAdversarialMarkdown(storm, stream, panicF, gcF, soak)
	for _, want := range []string{
		"Open-loop deadline storm",
		"Multi-MiB single-shot and chunked streaming",
		"Panic injection and handle-reopen",
		"GC pause profiling under FFI load",
		"5-minute mixed-load soak",
		"Gusset win:",
		"Gusset loss",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("rendered markdown missing %q", want)
		}
	}

	stormSVG := renderStormSVG(storm)
	if !strings.HasPrefix(stormSVG, "<svg ") || !strings.Contains(stormSVG, "</svg>") {
		t.Errorf("storm SVG malformed")
	}
	soakSVG := renderSoakSVG(pts)
	if !strings.HasPrefix(soakSVG, "<svg ") || !strings.Contains(soakSVG, "</svg>") {
		t.Errorf("soak SVG malformed")
	}
}
