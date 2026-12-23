package main

import (
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAdversarialR4PreambleEvasionAttempts exercises anti-bypass scenarios for
// the R4 cgo preamble scanner (modeled on GoSree's adversarial challenger
// suite): comments, parentheses, newlines, line splices, function-pointer
// aliases, and realloc(..., 0), verifying exact source line reporting.
func TestAdversarialR4PreambleEvasionAttempts(t *testing.T) {
	cases := []struct {
		name     string
		file     string
		src      string
		wantLine string // e.g. "evade.go:4:"
		wantSub  string
	}{
		{
			name: "comment_between_free_and_paren",
			file: "evade.go",
			src: `package p
// #include <stdlib.h>
// static void drop(void *p) {
//     free/*comment*/(p);
// }
import "C"
`,
			wantLine: "evade.go:4:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "multiple_comments_between_free_and_paren",
			file: "evade.go",
			src: `package p
// #include <stdlib.h>
// static void drop(void *p) {
//     free /* a */ /* b */ (p);
// }
import "C"
`,
			wantLine: "evade.go:4:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "parenthesized_free_call",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    (free)(p);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "double_parenthesized_and_deref_free",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    ((*free))(p);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "multiline_free_call_paren_next_line",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    free
    (
        p
    );
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "multiline_free_arg_next_line",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    free(
        p
    );
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name:     "line_spliced_free_identifier",
			file:     "evade.go",
			src:      "package p\n/*\n#include <stdlib.h>\nstatic void drop(void *p) {\n    fr\\\nee(p);\n}\n*/\nimport \"C\"\n",
			wantLine: "evade.go:5:",
			wantSub:  "R4: free() in a cgo preamble",
		},
		{
			name: "function_pointer_alias_direct",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    void (*fn)(void *) = free;
    fn(p);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free reference in a cgo preamble",
		},
		{
			name: "function_pointer_alias_addr_of",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    void (*fn)(void *) = &free;
    fn(p);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: free reference in a cgo preamble",
		},
		{
			name: "function_pointer_passed_as_arg",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void run_dtor(void (*fn)(void *), void *p) { fn(p); }
static void drop(void *p) {
    run_dtor(free, p);
}
*/
import "C"
`,
			wantLine: "evade.go:6:",
			wantSub:  "R4: free reference in a cgo preamble",
		},
		{
			name: "macro_alias_to_free",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
#define MY_RELEASE free
static void drop(void *p) { MY_RELEASE(p); }
*/
import "C"
`,
			wantLine: "evade.go:4:",
			wantSub:  "R4: free reference in a cgo preamble",
		},
		{
			name: "realloc_zero_basic",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    realloc(p, 0);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: realloc(..., 0)",
		},
		{
			name: "realloc_zero_cast_and_hex_suffix",
			file: "evade.go",
			src: `package p
/*
#include <stdlib.h>
static void drop(void *p) {
    realloc(p, (size_t)0x0UL);
}
*/
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: realloc(..., 0)",
		},
		{
			name: "realloc_zero_parenthesized_commented_multiline",
			file: "evade.go",
			src: `package p
// #include <stdlib.h>
// static void *pick(void *a, int b) { return a; }
// static void drop(void *p) {
//     (realloc)/*sneak*/(
//         pick(p, 1),
//         (0)
//     );
// }
import "C"
`,
			wantLine: "evade.go:5:",
			wantSub:  "R4: realloc(..., 0)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.file, tc.src)
			v, err := checkAllocatorSymmetry(dir)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(v, "\n")
			if len(v) == 0 {
				t.Fatalf("evasion bypassed R4 preamble scanner!\nsrc:\n%s", tc.src)
			}
			if !strings.Contains(got, tc.wantLine) {
				t.Errorf("wrong line number: want %q in:\n%s", tc.wantLine, got)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("missing expected diagnostic %q in:\n%s", tc.wantSub, got)
			}
		})
	}
}

// TestAdversarialR4PreambleNegativeControls ensures the hardened C preamble
// scanner does not produce false positives on comments, strings, *_free
// exports, non-zero realloc, or struct field/tag names.
func TestAdversarialR4PreambleNegativeControls(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "clean.go", `package p
// #include <stdlib.h>
// /* block comment mentioning free(p) and realloc(p, 0) */
// // line comment mentioning free(p) and realloc(p, 0)
// static const char *msg = "free(p) and realloc(p, 0)";
// struct free { int free; };
// static void *grow(void *p, size_t n) { return realloc(p, n); }
// static void *grow64(void *p) { return realloc(p, 64); }
// static void ok(struct free *s) { s->free = 1; gusset_buf_free(0, 0, 0); }
import "C"
`)
	v, err := checkAllocatorSymmetry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 0 {
		t.Fatalf("false positive(s) on clean preamble:\n%s", strings.Join(v, "\n"))
	}
}

// TestAdversarialR5ModuleAndUnlistedCallEvasions exercises R5 bypass attempts:
// unlisted C.<fn> calls inside targetDir, parenthesized calls, out-of-targetDir
// cgo packages lacking directives, and verifies exemptions for cgo helpers, C
// type conversions, and crossFreeAllowed.
func TestAdversarialR5ModuleAndUnlistedCallEvasions(t *testing.T) {
	t.Run("unlisted_call_in_targetDir_without_directives", func(t *testing.T) {
		ffi, list := writeModule(t, map[string]string{
			"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
void hidden_c_fn(void);
*/
import "C"
func Init() {
	C.myservice_engine_init()
	C.hidden_c_fn()
}
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("unlisted C.hidden_c_fn() bypassed R5! exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		got := stderr.String()
		for _, want := range []string{
			"unlisted C.hidden_c_fn",
			"missing '#cgo noescape hidden_c_fn'",
			"missing '#cgo nocallback hidden_c_fn'",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in stderr:\n%s", want, got)
			}
		}
	})

	t.Run("unlisted_call_in_targetDir_even_with_directives", func(t *testing.T) {
		ffi, list := writeModule(t, map[string]string{
			"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
#cgo noescape hidden_c_fn
#cgo nocallback hidden_c_fn
void myservice_engine_init(void);
void hidden_c_fn(void);
*/
import "C"
func Init() {
	C.myservice_engine_init()
	(C.hidden_c_fn)()
}
`,
		})
		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("unlisted (C.hidden_c_fn)() bypassed exports.txt check! exit=%d stdout=%s", code, stdout.String())
		}
		if !strings.Contains(stderr.String(), "unlisted C.hidden_c_fn") {
			t.Errorf("expected unlisted C.hidden_c_fn violation, got:\n%s", stderr.String())
		}
	})

	t.Run("out_of_targetDir_cgo_package_missing_directives", func(t *testing.T) {
		ffi, list := writeModule(t, map[string]string{
			"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
*/
import "C"
func Init() { C.myservice_engine_init() }
`,
		})
		modRoot := filepath.Dir(ffi)
		otherPkg := filepath.Join(modRoot, "pkg", "sneaky")
		if err := os.MkdirAll(otherPkg, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, otherPkg, "sneaky.go", `package sneaky
/*
void sneaky_call(void);
*/
import "C"
func Run() {
	C.sneaky_call()
}
`)
		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("out-of-targetDir cgo package bypassed R5! exit=%d stdout=%s", code, stdout.String())
		}
		got := stderr.String()
		for _, want := range []string{
			filepath.Join("pkg", "sneaky", "sneaky.go"),
			"missing '#cgo noescape sneaky_call' (line 7)",
			"missing '#cgo nocallback sneaky_call' (line 7)",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in stderr:\n%s", want, got)
			}
		}
	})

	t.Run("out_of_targetDir_cgo_package_with_directives_passes", func(t *testing.T) {
		ffi, list := writeModule(t, map[string]string{
			"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
*/
import "C"
func Init() { C.myservice_engine_init() }
`,
		})
		modRoot := filepath.Dir(ffi)
		otherPkg := filepath.Join(modRoot, "pkg", "good")
		if err := os.MkdirAll(otherPkg, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, otherPkg, "good.go", `package good
/*
#cgo noescape good_call
#cgo nocallback good_call
#include <stdint.h>
void good_call(uint32_t x);
*/
import "C"
func Run(x uint32) {
	C.good_call(C.uint32_t(x))
}
`)
		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("compliant out-of-targetDir cgo package failed: exit=%d stderr:\n%s", code, stderr.String())
		}
	})

	t.Run("exempt_cgo_helpers_c_types_and_allowlisted_probes", func(t *testing.T) {
		ffi, list := writeModule(t, map[string]string{
			"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
#include <stdint.h>
#include <stddef.h>
struct foo { int x; };
void myservice_engine_init(uint32_t a, size_t b, int c);
*/
import "C"
import "unsafe"
func Init(p unsafe.Pointer, s string) {
	_ = C.GoBytes(p, C.int(4))
	_ = C.GoString((*C.char)(p))
	_ = C.GoStringN((*C.char)(p), C.int(4))
	_ = C.CString(s)
	_ = C.CBytes([]byte(s))
	_ = C.struct_foo{}
	C.myservice_engine_init(C.uint32_t(1), C.size_t(2), C.int(3))
}
`,
		})
		modRoot := filepath.Dir(ffi)
		probeDir := filepath.Join(modRoot, "tests", "cgoprobe")
		if err := os.MkdirAll(probeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, probeDir, "probe.go", `package cgoprobe
/*
#include <stdlib.h>
static void *slot(void) { return malloc(8); }
static void drop(void *p) { free(p); }
*/
import "C"
func Probe() { p := C.slot(); C.drop(p) }
`)
		write(t, probeDir, "crossfree.go", `package cgoprobe
/*
#include <stdlib.h>
*/
import "C"
import "unsafe"
func CrossFree(p unsafe.Pointer) { C.free(p) }
`)
		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exempt helpers/types or allowlisted cgoprobe flagged: exit=%d stderr:\n%s", code, stderr.String())
		}
	})
}

// TestCoverageNarrowingWarnings verifies fail-closed stderr warnings when
// invocation flags or build configuration narrow analysis coverage.
func TestCoverageNarrowingWarnings(t *testing.T) {
	ffi, list := writeModule(t, map[string]string{
		"shim.go": `package shim
/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
*/
import "C"
func Init() { C.myservice_engine_init() }
`,
	})

	t.Run("tags_flag_warns_on_stderr", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := realMain([]string{"-tags", "gusset_pkgconfig", "-exports", list, ffi}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING") || !strings.Contains(stderr.String(), "-tags=gusset_pkgconfig") {
			t.Errorf("expected coverage-narrowing WARNING for -tags on stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("repeated_tags_flag_warns_on_stderr", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := realMain([]string{"-tags", "first", "-tags", "gusset_pkgconfig", "-exports", list, ffi}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING: -tags was given more than once") {
			t.Errorf("expected repeated -tags WARNING on stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("cgo_disabled_warns_on_stderr", func(t *testing.T) {
		orig := build.Default.CgoEnabled
		build.Default.CgoEnabled = false
		t.Cleanup(func() { build.Default.CgoEnabled = orig })

		var stdout, stderr strings.Builder
		code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "WARNING: CGO_ENABLED=0") {
			t.Errorf("expected CGO_ENABLED=0 WARNING on stderr, got:\n%s", stderr.String())
		}
	})
}
