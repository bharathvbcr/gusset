package analyzers_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestR5Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.NewR5Analyzer(analyzers.Config{}), "r5bad", "r5export")
}

func TestR4Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.NewR4Analyzer(analyzers.Config{}), "r4bad")
}

// TestR4PreambleFree verifies R4 catches free() inside a /* ... */ cgo preamble
// at the exact line of the free() call (analysistest's inline // want parser
// cannot appear inside a C block comment).
func TestR4PreambleFree(t *testing.T) {
	testdata := analysistest.TestData()
	// Use a dummy testing.T-compatible reporter to capture diagnostics without
	// failing on missing // want comments.
	var capture noopTestingT
	results := analysistest.Run(&capture, testdata, analyzers.NewR4Analyzer(analyzers.Config{}), "r4preamble")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	diags := results[0].Diagnostics
	if len(diags) != 1 {
		t.Fatalf("got %d diagnostics, want 1: %+v", len(diags), diags)
	}
	if !strings.Contains(diags[0].Message, "free() in a cgo preamble") {
		t.Fatalf("unexpected diagnostic message: %q", diags[0].Message)
	}
	pos := results[0].Pass.Fset.Position(diags[0].Pos)
	if pos.Line != 5 {
		t.Fatalf("diagnostic reported on line %d, want line 5", pos.Line)
	}
}

type noopTestingT struct{}

func (noopTestingT) Errorf(string, ...any) {}

func TestR1Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	// Test both auto-discovered exports.txt and explicit ExportsFile config.
	analysistest.Run(t, testdata, analyzers.NewR1Analyzer(analyzers.Config{}), "r1bad")
	analysistest.Run(t, testdata, analyzers.NewR1Analyzer(analyzers.Config{
		ExportsFile: filepath.Join(testdata, "src", "r1bad", "exports.txt"),
	}), "r1bad")
}

func TestBufferAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.NewBufferAnalyzer(analyzers.Config{}), "bufbad")
}

func TestSubmitAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.NewSubmitAnalyzer(analyzers.Config{}), "submitbad")
}
