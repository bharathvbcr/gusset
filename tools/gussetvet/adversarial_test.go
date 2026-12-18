package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTree creates a directory tree of files under t.TempDir() and returns the root.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const cleanFFIShim = `package ffi
/*
#cgo noescape gusset_ok
#cgo nocallback gusset_ok
#include <stdint.h>
typedef uint64_t MyHandle;
MyHandle gusset_ok(uint32_t x);
*/
import "C"

func OK(x uint32) uint64 {
	return uint64(C.MyHandle(C.gusset_ok(C.uint32_t(x))))
}
`

// TestAdversarialR4Evasions verifies that the C-token lexer catches every
// preamble free()/realloc(..., 0) evasion while ignoring comments, string
// literals, and safe *_free symbols.
func TestAdversarialR4Evasions(t *testing.T) {
	evasions := map[string]struct {
		src     string
		wantSub string
	}{
		"commented_free": {
			src: `package other
// #include <stdlib.h>
// static void drop(void* p) { free /* bypass */ (p); }
import "C"
`,
			wantSub: "R4: free() in a cgo preamble",
		},
		"parenthesized_free": {
			src: `package other
/*
#include <stdlib.h>
static void drop(void* p) { (free)(p); }
*/
import "C"
`,
			wantSub: "R4: free() in a cgo preamble",
		},
		"multiline_free": {
			src: `package other
/*
#include <stdlib.h>
static void drop(void* p) {
  free
    (p);
}
*/
import "C"
`,
			wantSub: "R4: free() in a cgo preamble",
		},
		"fnptr_alias_free": {
			src: `package other
/*
#include <stdlib.h>
static void drop(void* p) {
  void (*fn)(void*) = free;
  fn(p);
}
*/
import "C"
`,
			wantSub: "R4: free() in a cgo preamble",
		},
		"macro_free": {
			src: `package other
/*
#include <stdlib.h>
#define DROP(x) (free)(x)
*/
import "C"
`,
			wantSub: "R4: free() in a cgo preamble",
		},
		"realloc_zero": {
			src: `package other
/*
#include <stdlib.h>
static void drop(void* p) { realloc(p, 0); }
*/
import "C"
`,
			wantSub: "R4: realloc(..., 0) in a cgo preamble",
		},
		"realloc_cast_zero": {
			src: `package other
/*
#include <stdlib.h>
static void drop(void* p) { realloc(p, (size_t)0UL); }
*/
import "C"
`,
			wantSub: "R4: realloc(..., 0) in a cgo preamble",
		},
	}

	for name, tc := range evasions {
		t.Run(name, func(t *testing.T) {
			root := writeTree(t, map[string]string{
				"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
				"internal/ffi/exports.txt": "gusset_ok\n",
				"internal/ffi/ffi.go":      cleanFFIShim,
				"other/evade.go":           tc.src,
			})
			var stdout, stderr strings.Builder
			code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
			if code != exitViolation {
				t.Fatalf("evasion %s was not caught: exit %d, stdout=%q stderr=%q", name, code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantSub) {
				t.Errorf("want %q in stderr, got:\n%s", tc.wantSub, stderr.String())
			}
		})
	}

	t.Run("clean_comments_strings_and_types_zero_false_positives", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go":      cleanFFIShim,
			"other/safe.go": `package other
// #include <stdlib.h>
// /* free(p) inside a C block comment */
// // free(p) inside a C line comment
// static const char* s = "free(p) and realloc(p, 0)";
// #cgo noescape safe_helper
// #cgo nocallback safe_helper
// static void safe_helper(void* p) { (void)realloc(p, 128); }
import "C"
import "unsafe"

func Safe(p unsafe.Pointer) { C.safe_helper(p) }
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
		if code != exitClean {
			t.Fatalf("clean package falsely flagged: exit %d, stderr:\n%s", code, stderr.String())
		}
	})
}

// TestAdversarialR5AndNestedModuleEvasions tests R5 enforcement across
// targetDir unlisted calls, non-targetDir packages, custom build-tag matrices,
// and nested modules.
func TestAdversarialR5AndNestedModuleEvasions(t *testing.T) {
	t.Run("unlisted_C_call_in_targetDir_rejected", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go": `package ffi
/*
#cgo noescape gusset_ok
#cgo nocallback gusset_ok
#cgo noescape gusset_secret
#cgo nocallback gusset_secret
void gusset_ok(void);
void gusset_secret(void);
*/
import "C"

func OK()     { C.gusset_ok() }
func Secret() { C.gusset_secret() }
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
		if code != exitViolation {
			t.Fatalf("unlisted C call in targetDir was not caught: exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "unlisted C call C.gusset_secret") {
			t.Errorf("want unlisted C call diagnostic, got:\n%s", stderr.String())
		}
	})

	t.Run("non_targetDir_package_missing_directives_caught", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go":      cleanFFIShim,
			"examples/shim/shim.go": `package shim
/*
#include <stdint.h>
int32_t rogue_call(uint32_t x);
*/
import "C"

func Rogue(x uint32) int32 { return int32(C.rogue_call(C.uint32_t(x))) }
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
		if code != exitViolation {
			t.Fatalf("non-targetDir cgo package missing directives bypassed gate: exit %d", code)
		}
		got := stderr.String()
		for _, want := range []string{"missing '#cgo noescape rogue_call'", "missing '#cgo nocallback rogue_call'"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
		if strings.Contains(got, "uint32_t") {
			t.Errorf("C type conversion uint32_t falsely flagged:\n%s", got)
		}
	})

	t.Run("nested_module_R5_and_R4_and_callback_violations_caught", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go":      cleanFFIShim,
			"bench/nested/go.mod":      "module example.com/nested\n\ngo 1.27\n",
			"bench/nested/host.go": `package nested
/*
#include <stdlib.h>
void nested_fn(void);
static void sneaky(void* p) { (free)(p); }
*/
import "C"

func Call() { C.nested_fn() }

//export nestedCallback
func nestedCallback() {}
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
		if code != exitViolation {
			t.Fatalf("nested module violations bypassed gate: exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		got := stderr.String()
		for _, want := range []string{
			"missing '#cgo noescape nested_fn'",
			"missing '#cgo nocallback nested_fn'",
			"R4: free() in a cgo preamble",
			"R5: //export makes Go callable from C",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
	})

	t.Run("tag_matrix_checks_pkgconfig_and_custom_tags_without_archive_or_pc", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go": `package ffi
/*
#cgo !gusset_pkgconfig LDFLAGS: -L${SRCDIR}/../../target/gusset -lgusset
#cgo gusset_pkgconfig pkg-config: nonexistent_gusset_pkg
#cgo noescape gusset_ok
#cgo nocallback gusset_ok
void gusset_ok(void);
*/
import "C"
func OK() { C.gusset_ok() }
`,
			"examples/engine/link.go": `//go:build gusset_uniffi_engine

package engine
/*
#include <stdint.h>
int32_t init_engine(uint32_t op);
*/
import "C"

func Init(op uint32) int32 { return int32(C.init_engine(C.uint32_t(op))) }
`,
		})

		// Default + gusset_pkgconfig passes cleanly without libgusset.a or gusset.pc!
		var out1, err1 strings.Builder
		code := realMain([]string{"-tag-matrix", "default;gusset_pkgconfig", filepath.Join(root, "internal", "ffi")}, &out1, &err1)
		if code != exitClean {
			t.Fatalf("default;gusset_pkgconfig failed: exit %d, stderr:\n%s", code, err1.String())
		}

		// Adding gusset_uniffi_engine catches the missing directives in examples/engine/link.go!
		var out2, err2 strings.Builder
		code = realMain([]string{"-tag-matrix", "default;gusset_pkgconfig;gusset_uniffi_engine", filepath.Join(root, "internal", "ffi")}, &out2, &err2)
		if code != exitViolation {
			t.Fatalf("gusset_uniffi_engine violation was not caught: exit %d, stdout=%q stderr=%q", code, out2.String(), err2.String())
		}
		if !strings.Contains(err2.String(), "missing '#cgo noescape init_engine'") {
			t.Errorf("missing init_engine diagnostic:\n%s", err2.String())
		}
	})

	t.Run("broken_nested_package_fails_closed", func(t *testing.T) {
		root := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go":      cleanFFIShim,
			"bench/broken/go.mod":      "module example.com/broken\n\ngo 1.27\n",
			"bench/broken/bad.go":      "package broken\nfunc (\n", // syntax error
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{filepath.Join(root, "internal", "ffi")}, &stdout, &stderr)
		if code != exitViolation {
			t.Fatalf("broken nested package did not fail closed: exit %d, stdout=%q", code, stdout.String())
		}
	})
}

// TestPreflightFailClosedAndWarnings tests CLI preflight hardening modeled on
// GoSree cmd/gosree/preflight.go.
func TestPreflightFailClosedAndWarnings(t *testing.T) {
	refused := map[string][]string{
		"-fix":                     {"-fix"},
		"-fix=true":                {"-fix=true"},
		"-diff":                    {"-diff"},
		"-diff=true":               {"-diff=true"},
		"-h=false":                 {"-h=false"},
		"--help=false":             {"--help=false"},
		"-tags with -tag-matrix":   {"-tags", "gusset_pkgconfig", "-tag-matrix", "default;gusset_pkgconfig"},
		"empty -tag-matrix":        {"-tag-matrix", ""},
		"invalid tag in matrix":    {"-tag-matrix", "default;bad tag"},
		"missing flag value -tags": {"-tags"},
	}
	for name, args := range refused {
		t.Run("refused/"+name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := realMain(args, &stdout, &stderr); code != exitUsage {
				t.Fatalf("args %v: exit %d, want %d; stdout=%q stderr=%q", args, code, exitUsage, stdout.String(), stderr.String())
			}
		})
	}

	root := writeTree(t, map[string]string{
		"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
		"internal/ffi/exports.txt": "gusset_ok\n",
		"internal/ffi/ffi.go":      cleanFFIShim,
	})
	ffiDir := filepath.Join(root, "internal", "ffi")

	t.Run("warns_on_disabled_pass", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := realMain([]string{"-r4=false", ffiDir}, &stdout, &stderr)
		if code != exitClean {
			t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING") || !strings.Contains(stderr.String(), "switched off") {
			t.Errorf("expected stderr WARNING when disabling -r4, got:\n%s", stderr.String())
		}
	})

	t.Run("warns_on_nested_modules_disabled", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := realMain([]string{"-nested-modules=false", ffiDir}, &stdout, &stderr)
		if code != exitClean {
			t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING") || !strings.Contains(stderr.String(), "-nested-modules=false") {
			t.Errorf("expected stderr WARNING when disabling nested modules, got:\n%s", stderr.String())
		}
	})

	t.Run("warns_on_conflicting_repeated_flags", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := realMain([]string{"-r4=false", "-r4=true", ffiDir}, &stdout, &stderr)
		if code != exitClean {
			t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING") || !strings.Contains(stderr.String(), "more than once") {
			t.Errorf("expected stderr WARNING on conflicting repeated flags, got:\n%s", stderr.String())
		}
	})

	t.Run("double_dash_separator_does_not_bypass", func(t *testing.T) {
		badRoot := writeTree(t, map[string]string{
			"go.mod":                   "module example.com/adv\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_ok\n",
			"internal/ffi/ffi.go":      cleanFFIShim,
			"leak.go":                  "package adv\nimport \"C\"\nimport \"unsafe\"\nfunc L(p unsafe.Pointer) { C.free(p) }\n",
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{"--", filepath.Join(badRoot, "internal", "ffi")}, &stdout, &stderr)
		if code != exitViolation {
			t.Fatalf("double-dash bypassed violation: exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})
}
