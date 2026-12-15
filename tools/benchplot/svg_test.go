package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

func loadTestFile(t *testing.T, rel string) *benchfile.File {
	t.Helper()
	path := filepath.Join("..", "..", rel)
	f, err := benchfile.Parse(path)
	if err != nil {
		t.Fatalf("Parse(%s): %v", rel, err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("RequireProvenance(%s): %v", rel, err)
	}
	return f
}

func loadTestGlob(t *testing.T, relDir, glob string) *benchfile.File {
	t.Helper()
	hits, err := filepath.Glob(filepath.Join("..", "..", relDir, glob))
	if err != nil || len(hits) != 1 {
		t.Fatalf("glob %s/%s: got %v (err %v)", relDir, glob, hits, err)
	}
	f, err := benchfile.Parse(hits[0])
	if err != nil {
		t.Fatalf("Parse(%s): %v", hits[0], err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("RequireProvenance(%s): %v", hits[0], err)
	}
	return f
}

func TestCommittedSVGsHaveWhiskersAndValidXML(t *testing.T) {
	tm := loadTestGlob(t, resultsDir, "transport-*.txt").ByName
	rm := loadTestGlob(t, resultsDir, "scaling-rawcgo-*.txt").ByName
	gm := loadTestGlob(t, resultsDir, "scaling-gusset-*.txt").ByName
	dRaw := loadTestGlob(t, resultsDir, "threads-rawcgo-*.txt").ByName
	dGus := loadTestGlob(t, resultsDir, "threads-gusset-*.txt").ByName

	scRaw := loadTestFile(t, filepath.Join(vmResultsDir, "scaling-rawcgo.txt")).ByName
	scBefore := loadTestFile(t, filepath.Join(vmResultsDir, "scaling-gusset-before.txt")).ByName
	scAfter := loadTestFile(t, filepath.Join(vmResultsDir, "scaling-gusset-after.txt")).ByName
	thRaw := loadTestFile(t, filepath.Join(vmResultsDir, "threads-rawcgo.txt")).ByName
	thBefore := loadTestFile(t, filepath.Join(vmResultsDir, "threads-gusset-before.txt")).ByName
	thAfter := loadTestFile(t, filepath.Join(vmResultsDir, "threads-gusset-after.txt")).ByName

	works := discoverWorks(tm)
	concs := discoverConcurrencies(rm)
	vmConcs := discoverConcurrencies(scRaw)

	withWhiskers := map[string]string{
		"crossover.svg":       crossoverChart(tm, works),
		"threads.svg":         threadChart(rm, gm, concs),
		"memory.svg":          memChart(rm, gm, concs, "Peak RSS", "Measured with ps(1)."),
		"vm-scaling-time.svg": scalingTimeChart(scRaw, scBefore, scAfter, vmConcs),
		"vm-memory.svg":       memChart(scRaw, scAfter, vmConcs, "Peak RSS (VM)", "Measured with ps(1)."),
	}
	for name, svg := range withWhiskers {
		t.Run(name, func(t *testing.T) {
			wellFormed(t, svg)
			if strings.Contains(svg, "NaN") {
				t.Errorf("%s contains NaN", name)
			}
			if !strings.Contains(svg, `class="whisker"`) {
				t.Errorf("%s has no whisker elements", name)
			}
		})
	}

	t.Run("thread-pressure.svg", func(t *testing.T) {
		svg := pressureChart(dRaw, dGus, thRaw, thBefore, thAfter)
		wellFormed(t, svg)
		if strings.Contains(svg, `class="whisker"`) {
			t.Error("single-sample thread-pressure.svg must not fabricate whisker elements")
		}
		if !strings.Contains(svg, "n=1") {
			t.Error("single-sample thread-pressure.svg must note n=1 clearly")
		}
	})
}

func TestDocBlocksRenderSpreadAndDetectDrift(t *testing.T) {
	simd := loadTestFile(t, filepath.Join(vmResultsDir, "simd.txt")).ByName
	simdMV := loadTestFile(t, filepath.Join(vmResultsDir, "simd-ring-multiversion.txt")).ByName
	vmRaw := loadTestFile(t, filepath.Join(vmResultsDir, "scaling-rawcgo.txt")).ByName
	vmGus := loadTestFile(t, filepath.Join(vmResultsDir, "scaling-gusset-after.txt")).ByName
	vmConcs := discoverConcurrencies(vmRaw)

	simdTable := renderSIMDTable(simd, "Gusset → Rust (chunked kernel)", "bench/results/linux-amd64-vm/simd.txt")
	for _, want := range []string{"| 256 B |", "| 4 KB |", "| 64 KiB |", "| 1 MiB |", "IQR ", "95% CI ", "n=6"} {
		if !strings.Contains(simdTable, want) {
			t.Errorf("simd table missing %q:\n%s", want, simdTable)
		}
	}

	simdMVTable := renderSIMDTable(simdMV, "Gusset → Rust (multiversioned)", "bench/results/linux-amd64-vm/simd-ring-multiversion.txt")
	for _, want := range []string{"| 256 B |", "| 1 MiB |", "45.97 µs", "69.44 µs", "n=6"} {
		if !strings.Contains(simdMVTable, want) {
			t.Errorf("simd-mv table missing %q:\n%s", want, simdMVTable)
		}
	}

	vmTable := renderVMScalingBlock(vmRaw, vmGus, vmConcs)
	for _, want := range []string{"20.1 MiB", "16.3 MiB", "+5.6%", "+23.4%", "IQR ", "95% CI ", "n=6"} {
		if !strings.Contains(vmTable, want) {
			t.Errorf("vm scaling table missing %q:\n%s", want, vmTable)
		}
	}

	// Verify writeDocBlocks detects drift in -check mode.
	dir := t.TempDir()
	p := filepath.Join(dir, "doc.md")
	begin, end := docblock.Markers(vmBlockScaling)
	initial := "# Doc\n\n" + begin + "\nstale\n" + end + "\n"
	if err := os.WriteFile(p, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if !writeDocBlocks(p, []namedBlock{{vmBlockScaling, vmTable}}, true) {
		t.Fatal("writeDocBlocks(-check) did not detect stale block")
	}
	if writeDocBlocks(p, []namedBlock{{vmBlockScaling, vmTable}}, false) {
		t.Fatal("writeDocBlocks(write) reported stale=true")
	}
	if writeDocBlocks(p, []namedBlock{{vmBlockScaling, vmTable}}, true) {
		t.Fatal("writeDocBlocks(-check) reported stale on freshly written block")
	}
}
