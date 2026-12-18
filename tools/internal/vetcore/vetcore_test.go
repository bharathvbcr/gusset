package vetcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSanitizeGOFLAGS(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"equals form", "-toolexec=/tmp/gusset-gate -tags=foo", "-tags=foo"},
		{"double dash equals", "--toolexec=/tmp/gusset-gate -v", "-v"},
		{"space separated", "-toolexec /tmp/gusset-gate -tags=foo", "-tags=foo"},
		{"double dash space separated", "--toolexec /tmp/gusset-gate -v", "-v"},
		{"quoted equals", `-toolexec='/tmp/gusset-gate --arg' -race`, "-race"},
		{"quoted space separated", `-toolexec "/tmp/gusset-gate --arg" -v`, "-v"},
		{"only toolexec space separated", "-toolexec /tmp/gusset-gate", ""},
		{"middle of flags", "-v -toolexec /tmp/gate -tags=gusset_pkgconfig", "-v -tags=gusset_pkgconfig"},
		{"unrelated flags", "-v -race -tags=a,b", "-v -race -tags=a,b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeGOFLAGS(tc.in); got != tc.want {
				t.Errorf("SanitizeGOFLAGS(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCleanEnvFromRemovesEmptyGOFLAGS(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"GOFLAGS=-toolexec /tmp/gusset-gate",
		"HOME=/tmp",
	}
	got := CleanEnvFrom(in)
	for _, e := range got {
		if strings.HasPrefix(e, "GOFLAGS=") {
			t.Fatalf("empty GOFLAGS was not removed: %v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("got %v, want 2 entries", got)
	}
}

// Grouped `/* preamble */ import ("unsafe"; "C")` has len(g.Specs) == 2, so
// cmd/cgo silently drops g.Doc. R5 must reject it while still accepting
// single-spec `/* preamble */ import "C"` and per-spec `import ( /* ... */ "C" )`.
func TestR5RejectsGroupedImportCGenDeclDoc(t *testing.T) {
	exports := []string{"gusset_a"}

	grouped := t.TempDir()
	writeFile(t, grouped, "ffi.go", `package ffi

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
*/
import (
	"unsafe"
	"C"
)

var _ unsafe.Pointer
func A() { C.gusset_a() }
`)
	if v, err := CheckDirectives(BuildContext(nil), grouped, exports); err == nil && len(v) == 0 {
		t.Fatalf("grouped import (unsafe; C) with GenDecl doc must not pass R5")
	}

	perSpec := t.TempDir()
	writeFile(t, perSpec, "ffi.go", `package ffi

import (
	"unsafe"

	/*
	#cgo noescape gusset_a
	#cgo nocallback gusset_a
	*/
	"C"
)

var _ unsafe.Pointer
func A() { C.gusset_a() }
`)
	if v, err := CheckDirectives(BuildContext(nil), perSpec, exports); err != nil || len(v) != 0 {
		t.Fatalf("per-spec import C doc should pass R5, got v=%v err=%v", v, err)
	}
}

// R5 must inspect every package in the module that imports "C" and references
// an export in exports.txt, not only targetDir.
func TestR5ChecksCrossPackageCgoReferences(t *testing.T) {
	mod := t.TempDir()
	writeFile(t, mod, "go.mod", "module example.com/mod\n\ngo 1.27\n")
	writeFile(t, mod, "internal/ffi/exports.txt", "gusset_a\n")
	writeFile(t, mod, "internal/ffi/ffi.go", `package ffi
/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
void gusset_a(void);
*/
import "C"
func A() { C.gusset_a() }
`)
	writeFile(t, mod, "other/bypass.go", `package other
/*
void gusset_a(void);
*/
import "C"
func Sneaky() { C.gusset_a() }
`)
	v, err := CheckModuleDirectives(mod, filepath.Join(mod, "internal", "ffi"), nil, []string{"gusset_a"})
	if err != nil {
		t.Fatalf("CheckModuleDirectives error: %v", err)
	}
	got := strings.Join(v, "\n")
	if !strings.Contains(got, "bypass.go") ||
		!strings.Contains(got, "#cgo noescape gusset_a") ||
		!strings.Contains(got, "#cgo nocallback gusset_a") {
		t.Fatalf("expected cross-package R5 violation in other/bypass.go, got:\n%s", got)
	}
}

// R4 C preprocessor scan must catch macro-expanded free, C function-pointer
// aliases, parenthesized calls, multi-line calls, realloc, and sibling .c/.h
// files, while not triggering false positives on #include <stdlib.h>, comments,
// string literals, or struct field accesses.
func TestR4PreprocessorScanCatchesAllVariantsWithoutStdlibFalsePositives(t *testing.T) {
	mod := t.TempDir()
	writeFile(t, mod, "go.mod", "module example.com/r4\n\ngo 1.27\n")

	// Clean file including <stdlib.h>, comments mentioning free(), string literal,
	// and identifiers containing free/realloc as substrings.
	writeFile(t, mod, "clean/clean.go", `package clean
/*
#include <stdlib.h>
// free(p) and realloc(p, 0) in a comment are fine.
static const char* msg(void) { return "free(p) realloc(p, 0)"; }
static void gusset_buf_free(void *p) { (void)p; }
static void my_realloc_helper(void *p) { (void)p; }
*/
import "C"
`)

	// Macro-expanded free.
	writeFile(t, mod, "macro/macro.go", `package macro
/*
#include <stdlib.h>
#define MY_RELEASE(ptr) free(ptr)
static void drop_macro(void *p) { MY_RELEASE(p); }
*/
import "C"
`)

	// Function-pointer alias.
	writeFile(t, mod, "alias/alias.go", `package alias
/*
#include <stdlib.h>
static void drop_alias(void *p) { void (*fp)(void*) = free; fp(p); }
*/
import "C"
`)

	// Parenthesized call.
	writeFile(t, mod, "paren/paren.go", `package paren
/*
#include <stdlib.h>
static void drop_paren(void *p) { (free)(p); }
*/
import "C"
`)

	// Multi-line call.
	writeFile(t, mod, "multiline/multiline.go", `package multiline
/*
#include <stdlib.h>
static void drop_multi(void *p) {
	free
	(p);
}
*/
import "C"
`)

	// realloc call.
	writeFile(t, mod, "reallocpkg/realloc.go", `package reallocpkg
/*
#include <stdlib.h>
static void* shrink(void *p) { return realloc(p, 0); }
*/
import "C"
`)

	// Sibling .c file.
	writeFile(t, mod, "clib/helper.c", `#include <stdlib.h>
void helper_drop(void *p) { free(p); }
`)

	// Sibling .h file.
	writeFile(t, mod, "hlib/helper.h", `#include <stdlib.h>
static inline void header_drop(void *p) { realloc(p, 0); }
`)

	v, err := CheckAllocatorSymmetry(mod)
	if err != nil {
		t.Fatalf("CheckAllocatorSymmetry failed: %v", err)
	}
	got := strings.Join(v, "\n")

	if strings.Contains(got, "clean.go") {
		t.Errorf("false positive on clean.go (#include <stdlib.h>, comments, strings, struct fields):\n%s", got)
	}
	for _, want := range []string{
		"macro/macro.go",
		"alias/alias.go",
		"paren/paren.go",
		"multiline/multiline.go",
		"reallocpkg/realloc.go",
		"clib/helper.c",
		"hlib/helper.h",
	} {
		if !strings.Contains(filepath.ToSlash(got), want) {
			t.Errorf("missing R4 violation for %s in:\n%s", want, got)
		}
	}
}

// R4 must fail closed when the C preprocessor is missing or cannot resolve an #include.
func TestR4FailsClosedOnMissingCCOrUnresolvedInclude(t *testing.T) {
	t.Run("missing CC", func(t *testing.T) {
		t.Setenv("CC", "/nonexistent/cc-binary-for-test")
		if _, err := ResolveCC(); err == nil {
			t.Fatalf("ResolveCC succeeded with nonexistent CC")
		}
	})

	t.Run("unresolved include", func(t *testing.T) {
		mod := t.TempDir()
		writeFile(t, mod, "go.mod", "module example.com/badinc\n\ngo 1.27\n")
		writeFile(t, mod, "bad.go", `package badinc
/*
#include "this_header_does_not_exist_12345.h"
*/
import "C"
`)
		if _, err := CheckAllocatorSymmetry(mod); err == nil {
			t.Fatalf("CheckAllocatorSymmetry must fail closed on unresolved #include")
		}
	})
}
