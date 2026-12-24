package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R5 must enforce #cgo noescape and #cgo nocallback across every package in the
// module that imports "C" and matches the active build tags, not only targetDir.
func TestR5ChecksDirectivesAcrossAllModulePackages(t *testing.T) {
	mod := t.TempDir()
	write(t, mod, "go.mod", "module example.com/adopter\n\ngo 1.27\n")
	ffi := filepath.Join(mod, "internal", "ffi")
	other := filepath.Join(mod, "pkg", "other")
	gated := filepath.Join(mod, "pkg", "gated")
	for _, d := range []string{ffi, other, gated} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, ffi, "exports.txt", "gusset_a\n")
	write(t, ffi, "ffi.go", `package ffi
/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
void gusset_a(void);
*/
import "C"
func A() { C.gusset_a() }
`)
	// A package outside internal/ffi that calls C.gusset_a without directives.
	write(t, other, "caller.go", `package other
/*
void gusset_a(void);
*/
import "C"
func Direct() { C.gusset_a() }
`)
	// A package gated behind an inactive build tag must not be flagged unless that tag is active.
	write(t, gated, "gated.go", `//go:build extra_tag

package gated
/*
void gusset_a(void);
*/
import "C"
func Gated() { C.gusset_a() }
`)

	var stdout, stderr strings.Builder
	if code := run(ffi, &stdout, &stderr); code != 3 {
		t.Fatalf("expected exit 3 for missing directives outside targetDir, got %d\nstdout:\n%s\nstderr:\n%s",
			code, stdout.String(), stderr.String())
	}
	got := stderr.String()
	for _, want := range []string{
		filepath.Join("pkg", "other", "caller.go"),
		"'#cgo noescape gusset_a'",
		"'#cgo nocallback gusset_a'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in stderr:\n%s", want, got)
		}
	}
	if strings.Contains(got, "gated.go") {
		t.Errorf("inactive build-tagged package should not be flagged:\n%s", got)
	}

	// With -tags extra_tag, pkg/gated must also be checked and flagged.
	var out2, err2 strings.Builder
	if code := realMain([]string{"-tags", "extra_tag", ffi}, &out2, &err2); code != 3 {
		t.Fatalf("expected exit 3 with -tags extra_tag, got %d", code)
	}
	if !strings.Contains(err2.String(), filepath.Join("pkg", "gated", "gated.go")) {
		t.Errorf("active build-tagged package was not flagged:\n%s", err2.String())
	}
}

// C preamble trampolines (function bodies or #define macros) and sibling .c
// wrappers calling any exported Rust symbol defeat #cgo noescape/nocallback (R5).
func TestR5RejectsCTrampolinesCallingExports(t *testing.T) {
	cases := []struct {
		name     string
		files    map[string]string
		wantFile string
		wantLine string
	}{
		{
			name: "preamble function trampoline",
			files: map[string]string{
				"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
static void wrap_init(void) {
	myservice_engine_init();
}
*/
import "C"
func Init() { C.myservice_engine_init(); C.wrap_init() }
`,
			},
			wantFile: "shim.go",
			wantLine: ":6:", // the definition, not the call inside it
		},
		{
			name: "preamble macro trampoline",
			files: map[string]string{
				"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
#define WRAP_INIT() myservice_engine_init()
*/
import "C"
func Init() { C.myservice_engine_init() }
`,
			},
			wantFile: "shim.go",
			wantLine: ":6:",
		},
		{
			name: "sibling .c trampoline",
			files: map[string]string{
				"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
void c_wrap_init(void);
*/
import "C"
func Init() { C.myservice_engine_init(); C.c_wrap_init() }
`,
				"tramp.c": `extern void myservice_engine_init(void);
void c_wrap_init(void) {
	myservice_engine_init();
}
`,
			},
			wantFile: "tramp.c",
			wantLine: ":2:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ffi, list := writeModule(t, tc.files)
			var stdout, stderr strings.Builder
			code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
			got := stderr.String()
			if code != 3 {
				t.Fatalf("exit %d, want 3; stdout:\n%s\nstderr:\n%s", code, stdout.String(), got)
			}
			if !strings.Contains(got, tc.wantFile+tc.wantLine) || !strings.Contains(got, "R5") {
				t.Errorf("want R5 violation at %s%s, got:\n%s", tc.wantFile, tc.wantLine, got)
			}
		})
	}
}

// Forward declarations, extern "C" blocks, comments, and string literals
// mentioning exports must not trigger false-positive R5 trampoline violations.
func TestR5AllowsPrototypesAndComments(t *testing.T) {
	ffi, list := writeModule(t, map[string]string{
		"shim.go": `package shim
/*
// myservice_engine_init() in a comment is documentation, not a trampoline.
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
#include "shim.h"
static const char* doc_name(void) { return "myservice_engine_init()"; }
*/
import "C"
func Init() { C.myservice_engine_init() }
`,
		"shim.h": `#ifdef __cplusplus
extern "C" {
#endif
/* Calls to myservice_engine_init() must come directly from Go. */
void myservice_engine_init(void);
#ifdef __cplusplus
}
#endif
`,
	})
	var stdout, stderr strings.Builder
	if code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr); code != 0 {
		t.Fatalf("unexpected violation (exit %d):\n%s", code, stderr.String())
	}
}

// R4 must reject C.realloc, sibling .c free/realloc(..., 0), parenthesized calls,
// and bare function-pointer references, while allowing comments, strings, struct
// member accesses (.free / ->free / .realloc / ->realloc), and gusset_*_free.
func TestR4HardenedChecksAndFalsePositiveGuards(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "realloc_go.go", `package p
import "C"
import "unsafe"
func r(p unsafe.Pointer, n C.size_t) unsafe.Pointer { return C.realloc(p, n) }
func rAlias() any { return C.realloc }
`)
	write(t, dir, "preamble_bypasses.go", `package p
/*
#include <stdlib.h>
static void paren_free(void *p) { (free)(p); }
static void *paren_realloc(void *p) { return (realloc)(p, 0); }
static void (*fn_free)(void*) = free;
static void *direct_realloc(void *p) { return realloc(p, 0); }
*/
import "C"
`)
	write(t, dir, "helper.c", `#include <stdlib.h>
void c_free(void *p) { free(p); }
void *c_realloc(void *p) { return realloc(p, 0); }
void c_paren(void *p) { (free)(p); }
void (*c_fp)(void*) = free;
`)
	write(t, dir, "clean_c.go", `package p
// // Never call free(p) or realloc(p, 0) on Rust memory.
// /* Block comment: (free)(p) and void (*fn)(void*) = free; */
// static int ok_struct(struct Pool s, struct Pool *p) {
// 	const char *msg = "do not call free(p) or realloc(p, 0)";
// 	gusset_buf_free(0, 0, 0);
// 	gusset_status_free(0);
// 	return s.free + p->free + s.realloc + p->realloc + (msg[0] != 0);
// }
import "C"
`)
	write(t, dir, "clean_helper.c", `/* free(p) and realloc(p, 0) in block comment */
// (free)(p) in line comment
int clean_c_fn(struct Pool s, struct Pool *p) {
	const char *s1 = "free(p)";
	const char *s2 = "realloc(p, 0)";
	gusset_buf_free(0, 0, 0);
	return s.free + p->free + s.realloc + p->realloc + (s1[0] != 0) + (s2[0] != 0);
}
`)

	v, err := checkAllocatorSymmetry(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(v, "\n")
	for _, want := range []string{
		"realloc_go.go:4:",
		"realloc_go.go:5:",
		"preamble_bypasses.go:4:",
		"preamble_bypasses.go:5:",
		"preamble_bypasses.go:6:",
		"preamble_bypasses.go:7:",
		"helper.c:2:",
		"helper.c:3:",
		"helper.c:4:",
		"helper.c:5:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing R4 violation %q in:\n%s", want, got)
		}
	}
	for _, clean := range []string{"clean_c.go", "clean_helper.c"} {
		if strings.Contains(got, clean) {
			t.Errorf("false positive in %s:\n%s", clean, got)
		}
	}
}

// Sibling .c files follow the exact same module-boundary rules as .go files:
// scanned in module packages and locally replaced modules, skipped in nested
// modules, testdata, _-prefixed, dot-prefixed, and root target/vendor dirs.
func TestWalkScansSiblingCFilesFollowingGoModBoundaries(t *testing.T) {
	cFreeSrc := "#include <stdlib.h>\nvoid drop(void *p) { free(p); }\n"
	root := tree(t, map[string]string{
		"go.mod":                "module example.com/app\n\ngo 1.27\n\nreplace example.com/dep => ./dep\n",
		"plain/bad.c":           cFreeSrc,
		"dep/go.mod":            "module example.com/dep\n\ngo 1.27\n",
		"dep/bad.c":             cFreeSrc,
		"nested/go.mod":         "module example.com/nested\n\ngo 1.27\n",
		"nested/bad.c":          cFreeSrc,
		"target/bad.c":          cFreeSrc,
		"vendor/bad.c":          cFreeSrc,
		"testdata/bad.c":        cFreeSrc,
		"_old/bad.c":            cFreeSrc,
		".hidden/bad.c":         cFreeSrc,
		"internal/target/bad.c": cFreeSrc,
	})
	want := []string{"dep/bad.c", "internal/target/bad.c", "plain/bad.c"}
	if got := reported(t, root); !eq(got, want) {
		t.Fatalf("reported %v, want %v", got, want)
	}
}
