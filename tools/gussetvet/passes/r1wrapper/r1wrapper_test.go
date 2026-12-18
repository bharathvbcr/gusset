package r1wrapper_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gusset/tools/gussetvet/passes/r1wrapper"
)

func TestAnalyzer(t *testing.T) {
	testdata := analysistest.TestData()
	a := r1wrapper.NewAnalyzer(r1wrapper.Config{
		Exports: []string{"fn_wrapped", "fn_missing"},
	})
	analysistest.Run(t, testdata, a, "missing")

	aClean := r1wrapper.NewAnalyzer(r1wrapper.Config{
		Exports: []string{"fn_wrapped"},
	})
	analysistest.Run(t, testdata, aClean, "clean")
}
