package analyzer_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzer"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestLifetimeAnalyzer(t *testing.T) {
	analyzer.ExportsFlag = ""
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzer.Analyzer, "lifetime")
}

// TestCgoRulesViaAnalysistest verifies R5 (#cgo noescape/nocallback and no
// //export), R4 (no C.free and no preamble free()), R1 (every export has a Go
// wrapper), auto-discovery from preamble and local #include headers, and
// explicit -exports manifest mode.
func TestCgoRulesViaAnalysistest(t *testing.T) {
	t.Run("R5_auto_discovered_missing_directives_and_prefix_evasion", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "src/r5bad/r5bad.go", `package r5bad

/*
#cgo noescape my_cancel_all
#cgo nocallback my_cancel_all
int my_cancel(void);
int my_cancel_all(void);
*/
import "C"

// #cgo noescape my_cancel
// #cgo nocallback my_cancel
func Call() {
	_ = C.my_cancel()     // want "R5: missing '#cgo noescape my_cancel'" "R5: missing '#cgo nocallback my_cancel'"
	_ = C.my_cancel_all()
}
`)
		analyzer.ExportsFlag = ""
		analysistest.Run(t, dir, analyzer.Analyzer, "r5bad")
	})

	t.Run("R5_no_export_callback", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "src/r5cb/r5cb.go", `package r5cb

//export goCallback // want "R5: //export makes Go callable from C"
func goCallback() {}
`)
		analyzer.ExportsFlag = ""
		analysistest.Run(t, dir, analyzer.Analyzer, "r5cb")
	})

	t.Run("R4_c_free_and_preamble_free", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "src/r4bad/r4bad.go", `package r4bad

// #include <stdlib.h>
// static void drop_it(void* p) { free(p); } // want "R4: free\\(\\) in a cgo preamble"
// static void ok_free(void* p) { (void)p; } // free(p); in C line comment is fine
import "C"
import "unsafe"

func Direct(p unsafe.Pointer) {
	C.free(p) // want "R4: C\\.free on Rust-owned memory"
}

func Aliased() unsafe.Pointer {
	return C.free // want "R4: C\\.free on Rust-owned memory"
}
`)
		analyzer.ExportsFlag = ""
		analysistest.Run(t, dir, analyzer.Analyzer, "r4bad")
	})

	t.Run("R1_auto_discovered_missing_wrapper", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "src/r1bad/r1bad.go", `package r1bad

// #cgo noescape engine_used
// #cgo nocallback engine_used
// int engine_used(void);
// int engine_unused(void); // want "R1: export engine_unused has no Go wrapper"
import "C"

func Used() { _ = C.engine_used() }
`)
		analyzer.ExportsFlag = ""
		analysistest.Run(t, dir, analyzer.Analyzer, "r1bad")
	})

	t.Run("R5_R1_auto_discovered_local_header_clean", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "src/cgoclean/shim.h", `#ifndef SHIM_H
#define SHIM_H
#ifdef __cplusplus
extern "C" {
#endif
typedef struct { int x; } ShimStruct;
int shim_init(void);
void shim_run(ShimStruct* s);
#ifdef __cplusplus
}
#endif
#endif
`)
		writeTestFile(t, dir, "src/cgoclean/shim.go", `package cgoclean

/*
#cgo CFLAGS: -I${SRCDIR}
#cgo noescape shim_init
#cgo nocallback shim_init
#cgo noescape shim_run
#cgo nocallback shim_run
#include "shim.h"
static int local_helper(void) { return 0; }
*/
import "C"

func Init() {
	_ = C.shim_init()
	_ = C.local_helper()
}
`)
		writeTestFile(t, dir, "src/cgoclean/run.go", `package cgoclean

/*
#include "shim.h"
*/
import "C"

func Run() {
	var s C.ShimStruct
	C.shim_run(&s)
}
`)
		analyzer.ExportsFlag = ""
		analysistest.Run(t, dir, analyzer.Analyzer, "cgoclean")
	})

	t.Run("explicit_exports_flag_manifest_mode", func(t *testing.T) {
		dir := t.TempDir()
		exportsPath := filepath.Join(dir, "exports.txt")
		if err := os.WriteFile(exportsPath, []byte("# manifest\nfn_present\nfn_missing_wrapper\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, dir, "src/manifest/manifest.go", `package manifest

/*
#cgo noescape fn_present
#cgo nocallback fn_present
int fn_present(void);
*/
import "C" // want "R1: export fn_missing_wrapper has no Go wrapper"

func Call() { _ = C.fn_present() }
`)
		analyzer.ExportsFlag = exportsPath
		t.Cleanup(func() { analyzer.ExportsFlag = "" })
		analysistest.Run(t, dir, analyzer.Analyzer, "manifest")
	})

	t.Run("explicit_exports_flag_empty_file_errors", func(t *testing.T) {
		dir := t.TempDir()
		emptyPath := filepath.Join(dir, "empty.txt")
		if err := os.WriteFile(emptyPath, []byte("# only comments\n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, dir, "src/emptyexp/emptyexp.go", `package emptyexp
/*
int fn_a(void);
*/
import "C"
func Call() { _ = C.fn_a() }
`)
		analyzer.ExportsFlag = emptyPath
		t.Cleanup(func() { analyzer.ExportsFlag = "" })
		results := analysistest.Run(&nopTestingT{}, dir, analyzer.Analyzer, "emptyexp")
		if len(results) == 0 || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "no exports listed") {
			t.Fatalf("expected error for empty exports file, got results=%+v", results)
		}
	})
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// nopTestingT captures analysistest.Run errors without failing the outer test
// when we explicitly assert that the analyzer returns an error.
type nopTestingT struct{}

func (nopTestingT) Errorf(format string, args ...any) {}
