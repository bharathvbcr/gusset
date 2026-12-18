package r5cgo_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r5cgo"
)

func TestAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, r5cgo.Analyzer, "bad", "clean")
}
