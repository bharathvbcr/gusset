// Package analyzer implements the go/analysis static boundary and lifetime
// checker for Gusset (R5, R4, R1, Buffer.Bytes lifetime, missing Buffer.Free,
// concurrent Submit buffer writes, and uncollected Submit tickets).
package analyzer

import (
	"flag"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
)

// ExportsFlag holds the optional path to an explicit exports manifest file.
// When empty, C function declarations are auto-discovered from import "C"
// preambles (and their local #include "..." headers).
var ExportsFlag string

// Analyzer is the top-level go/analysis Analyzer for gussetvet.
var Analyzer = &analysis.Analyzer{
	Name:     "gussetvet",
	Doc:      "check Gusset FFI boundary rules (R5, R4, R1) and Buffer/Submit lifetime safety",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Flags:    newFlags(),
	Run:      run,
}

func newFlags() flag.FlagSet {
	fs := flag.NewFlagSet("gussetvet", flag.ContinueOnError)
	fs.StringVar(&ExportsFlag, "exports", "", "optional path to exports manifest file (one C symbol per line); when omitted, C declarations are auto-discovered from import \"C\" preambles")
	return *fs
}

func run(pass *analysis.Pass) (any, error) {
	if err := runCgoChecks(pass, ExportsFlag); err != nil {
		return nil, err
	}
	runLifetimeChecks(pass)
	return nil, nil
}
