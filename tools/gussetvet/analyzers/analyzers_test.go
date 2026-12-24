package analyzers_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)

func TestR4Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R4Analyzer, "r4clean")
}

func TestR4Analyzer_BadGoAndPreamble(t *testing.T) {
	diags := runCheckerOnDir(t, filepath.Join(analysistest.TestData(), "src", "r4bad"), analyzers.R4Analyzer)
	joined := strings.Join(diags, "\n")

	wantSubstrings := []string{
		"r4bad.go:6: R4: free in C code",     // #define MY_FREE free
		"r4bad.go:7: R4: free in C code",     // #define DROP(x) free(x)
		"r4bad.go:8: R4: realloc in C code",  // #define GROW(p, n) realloc(p, n)
		"r4bad.go:10: R4: free in C code",    // direct_free
		"r4bad.go:11: R4: free in C code",    // paren_free
		"r4bad.go:12: R4: free in C code",    // macro_obj
		"r4bad.go:13: R4: free in C code",    // macro_fn
		"r4bad.go:14: R4: realloc in C code", // direct_realloc
		"r4bad.go:15: R4: realloc in C code", // paren_realloc
		"r4bad.go:16: R4: realloc in C code", // macro_realloc
		"r4bad.go:18: R4: free in C code",    // fnptr_free
		"r4bad.go:22: R4: realloc in C code", // fnptr_realloc
		"r4bad.go:32: R4: C.free on Rust-owned memory",
		"r4bad.go:33: R4: C.realloc on Rust-owned memory",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	// Ensure gusset_buf_free on line 26 was NOT flagged.
	if strings.Contains(joined, "r4bad.go:26:") {
		t.Errorf("gusset_buf_free must not be flagged:\n%s", joined)
	}
}

func TestR5Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R5Analyzer, "r5clean")
}

func TestR5Analyzer_BadDirectivesTrampolinesCallbacks(t *testing.T) {
	diags := runCheckerOnDir(t, filepath.Join(analysistest.TestData(), "src", "r5bad"), analyzers.R5Analyzer)
	joined := strings.Join(diags, "\n")

	wantSubstrings := []string{
		"r5bad.go:11: R5: C trampoline SUBMIT_ALIAS reaches export gusset_submit",
		"r5bad.go:13: R5: C trampoline direct_tramp reaches export gusset_submit",
		"r5bad.go:17: R5: C trampoline hop2 reaches export gusset_submit",
		"r5bad.go:21: R5: C trampoline hop1 reaches export gusset_submit (hop1 -> hop2 -> gusset_submit)",
		"r5bad.go:28: R5: missing '#cgo noescape gusset_cancel'",
		"r5bad.go:28: R5: missing '#cgo nocallback gusset_cancel'",
		"r5bad.go:30: R5: C.direct_tramp invokes C trampoline reaching export gusset_submit",
		"r5bad.go:31: R5: C.hop1 invokes C trampoline reaching export gusset_submit (hop1 -> hop2 -> gusset_submit)",
		"r5bad.go:34: R5: //export makes Go callable from C",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "gusset_cancel_all") {
		t.Errorf("gusset_cancel_all has both directives and must not be flagged:\n%s", joined)
	}
}

func TestR1Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R1Analyzer, "r1clean", "r1bad")
}

func TestR6Analyzer(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, analyzers.R6Analyzer, "r6bad")
}

// TestSiblingCFile_R4AndR5 verifies that sibling .c files compiled by cgo are
// parsed with modernc.org/cc/v4, catching both R4 free/realloc (including macros
// and parenthesized calls) and R5 multi-hop C trampolines with exact .c:line positions.
func TestSiblingCFile_R4AndR5(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/sibtest\n\ngo 1.27\n")
	writeFile(t, dir, "shim.go", `package sibtest

/*
#include <stdint.h>
extern void c_entry(void);
extern void c_free_entry(void *p);
*/
import "C"
import "unsafe"

func Run(p unsafe.Pointer) {
	C.c_entry()
	C.c_free_entry(p)
}
`)
	writeFile(t, dir, "helper.c", `#include <stdlib.h>
#include <stdint.h>

extern void gusset_submit(void);

#define OBLITERATE(p) (free)(p)

static void inner_hop(void) {
	gusset_submit();
}

void c_entry(void) {
	inner_hop();
}

void c_free_entry(void *p) {
	OBLITERATE(p);
	(void)realloc(p, 32);
}
`)

	r4Diags := runCheckerOnDir(t, dir, analyzers.R4Analyzer)
	r4Joined := strings.Join(r4Diags, "\n")
	for _, want := range []string{
		"helper.c:6: R4: free in C code",
		"helper.c:17: R4: free in C code",
		"helper.c:18: R4: realloc in C code",
	} {
		if !strings.Contains(r4Joined, want) {
			t.Errorf("R4 missing %q in:\n%s", want, r4Joined)
		}
	}

	r5Diags := runCheckerOnDir(t, dir, analyzers.R5Analyzer)
	r5Joined := strings.Join(r5Diags, "\n")
	for _, want := range []string{
		"helper.c:8: R5: C trampoline inner_hop reaches export gusset_submit",
		"helper.c:12: R5: C trampoline c_entry reaches export gusset_submit (c_entry -> inner_hop -> gusset_submit)",
		"shim.go:12: R5: C.c_entry invokes C trampoline reaching export gusset_submit (c_entry -> inner_hop -> gusset_submit)",
	} {
		if !strings.Contains(r5Joined, want) {
			t.Errorf("R5 missing %q in:\n%s", want, r5Joined)
		}
	}
}

// TestR4Allowlist_CgoProbe verifies tests/cgoprobe/probe.go and crossfree.go
// remain allowlisted for both R4 and R6.
func TestR4Allowlist_CgoProbe(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/probetest\n\ngo 1.27\n")
	probeDir := filepath.Join(root, "tests", "cgoprobe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, probeDir, "crossfree.go", `package cgoprobe
/*
#include <stdlib.h>
*/
import "C"
import "unsafe"
func FreeWithLibcFree(p unsafe.Pointer) { C.free(p) }
`)
	writeFile(t, probeDir, "probe.go", `package cgoprobe
/*
#include <stdlib.h>
static void** slot(void) { return (void**)malloc(sizeof(void*)); }
static void drop(void** p) { free(p); }
*/
import "C"
import "unsafe"
func Probe() {
	s := C.slot()
	defer C.drop(s)
	v := new(int)
	dst := (*unsafe.Pointer)(unsafe.Pointer(s))
	*dst = unsafe.Pointer(v)
}
`)

	diags := runCheckerOnDir(t, probeDir, analyzers.R4Analyzer, analyzers.R6Analyzer)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for allowlisted tests/cgoprobe, got:\n%s", strings.Join(diags, "\n"))
	}
}

func runCheckerOnDir(t *testing.T, dir string, an ...*analysis.Analyzer) []string {
	t.Helper()
	env := append(os.Environ(), "CGO_ENABLED=1")
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		// Inside testdata/src/<pkg>: load in GOPATH mode like analysistest does.
		env = append(env, "GO111MODULE=off", "GOPATH="+analysistest.TestData())
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env:  env,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load(%s): %v", dir, err)
	}
	if len(pkgs) == 0 {
		t.Fatalf("packages.Load(%s) returned 0 packages", dir)
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("packages.Load(%s) package errors: %v", dir, p.Errors)
		}
	}
	graph, err := checker.Analyze(an, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	var out []string
	for _, act := range graph.Roots {
		if act.Err != nil {
			t.Fatalf("analyzer %s failed: %v", act.Analyzer.Name, act.Err)
		}
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			out = append(out, fmt.Sprintf("%s:%d: %s", filepath.Base(p.Filename), p.Line, d.Message))
		}
	}
	return out
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
