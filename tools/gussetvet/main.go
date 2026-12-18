package main

import (
	"flag"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzer"
	"golang.org/x/tools/go/analysis/multichecker"
)

func main() {
	// Also expose -exports directly on the command line alongside
	// -gussetvet.exports so both `go vet -vettool=... -exports=...` and
	// `go vet -vettool=... -gussetvet.exports=...` work seamlessly.
	if flag.Lookup("exports") == nil {
		flag.StringVar(&analyzer.ExportsFlag, "exports", "", "optional path to exports manifest file (one C symbol per line); when omitted, C declarations are auto-discovered from import \"C\" preambles")
	}
	multichecker.Main(analyzer.Analyzer)
}
