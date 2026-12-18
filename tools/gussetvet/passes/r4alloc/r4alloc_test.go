package r4alloc_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r4alloc"
)

func TestAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, r4alloc.Analyzer, "bad", "clean")
}
