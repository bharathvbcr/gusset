package main

import (
	"fmt"
	"path/filepath"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// platformData is one platform's crossover and concurrency recordings, checked
// and ready to draw. The optional baselines (PureGo and SemCgo arms in the
// transport file, an isolate-* file, a scaling-semcgo-* file) are there only for
// a platform whose recording includes them.
type platformData struct {
	name string // GOOS/GOARCH, as the headings print it

	tm          map[string][]benchfile.Sample
	works       []workPoint
	parallel    string // the parallel columns' label, "18 goroutines"
	costCaption string

	raw, sem, gus  map[string][]benchfile.Sample // sem is nil when not recorded
	concs          []int
	scalingCaption string

	transportFile, scalingFile *benchfile.File
}

// baselines reports whether any transport beyond raw cgo and Gusset is present.
func (p platformData) baselines() bool {
	for _, arm := range []string{"PureGo", "SemCgo", "IsolateIPC"} {
		if hasTransport(p.tm, "BenchmarkCrossoverSerial/"+arm+"/", p.works) {
			return true
		}
	}
	return false
}

// loadPlatform reads one directory's recordings and applies every gate before
// anything is drawn from them.
//
// A chart is a claim, and these ask whether the data behind it came off one
// quiet machine. benchfile.Parse catches a file two processes wrote and rows
// whose numbers belong to another benchmark; RequireProvenance catches a
// recording nobody certified; checkCalibrationAgreement and
// checkTransportOrdering catch one process measured beside somebody else's load;
// checkPairProvenance catches files from different machines or toolchains in one
// table. All of it parses cleanly and none of it shows up as spread.
func loadPlatform(dir, name string) platformData {
	p := platformData{name: name}

	p.transportFile = mustLoadFile(mustOne(dir, "transport-*.txt"))
	costFiles := []*benchfile.File{p.transportFile}
	p.tm = p.transportFile.ByName
	if f := optionalFile(dir, "isolate-*.txt"); f != nil {
		costFiles = append(costFiles, f)
		p.tm = mergeSamples(p.tm, f.ByName)
	}
	p.costCaption = mustCaption(name, costFiles...)

	// The work-size fragments are read back out of the committed benchmark
	// names rather than hardcoded: the duration in each name is calibrated on
	// the machine that ran it, so hardcoding would break on the next host.
	p.works = discoverWorks(p.tm)
	if err := checkCalibrationAgreement(p.tm); err != nil {
		fatal(err)
	}
	if err := checkTransportOrdering(p.tm, p.works); err != nil {
		fatal(err)
	}
	// The parallel arm's row label is a count of goroutines, and the recording
	// is the only thing that knows it.
	parallel, err := parallelGoroutines(p.transportFile)
	if err != nil {
		fatal(err)
	}
	p.parallel = parallel

	p.scalingFile = mustLoadFile(mustOne(dir, "scaling-rawcgo-*.txt"))
	gus := mustLoadFile(mustOne(dir, "scaling-gusset-*.txt"))
	scaling := []*benchfile.File{p.scalingFile}
	if f := optionalFile(dir, "scaling-semcgo-*.txt"); f != nil {
		scaling = append(scaling, f)
		p.sem = f.ByName
	}
	scaling = append(scaling, gus)
	p.raw, p.gus = p.scalingFile.ByName, gus.ByName
	p.concs = discoverConcurrencies(p.raw)
	p.scalingCaption = mustCaption(name, scaling...)
	return p
}

// mustCaption is the provenance line under a table drawn from files, all of
// which must be from the named platform and share one toolchain.
func mustCaption(platform string, files ...*benchfile.File) string {
	ps := make([]fileProvenance, len(files))
	for i, f := range files {
		ps[i] = extractProvenance(f)
		if err := checkPlatform(ps[i], platform); err != nil {
			fatal(err)
		}
		if err := checkPairProvenance(files[0], f); err != nil {
			fatal(err)
		}
	}
	return formatCaption(ps...)
}

// checkPlatform refuses a recording filed under another platform's directory:
// its numbers would be printed under a heading that names the wrong machine.
func checkPlatform(p fileProvenance, platform string) error {
	if got := p.platform(); got != platform {
		return fmt.Errorf("%s was recorded on %q but is charted as %s", p.File, got, platform)
	}
	return nil
}

// optionalFile loads the one file matching glob, or returns nil when there is
// none. Two are refused, as mustOne does.
func optionalFile(dir, glob string) *benchfile.File {
	hits, err := filepath.Glob(filepath.Join(dir, glob))
	if err != nil {
		fatal(err)
	}
	if len(hits) == 0 {
		return nil
	}
	return mustLoadFile(mustOne(dir, glob))
}
