package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLexDetectsAliasesMultilineReallocAndIgnoresSafeUses(t *testing.T) {
	src := `// Line 1: free(p) and realloc(p, 0) in a line comment
/*
 * Line 3: free(p) and realloc(p, 0) in a block comment
 */
#include <stdlib.h>
#include <free.h>
#cgo LDFLAGS: -lfree
const char* msg = "free(p) and realloc(p, 0) in string";
char ch = 'f';
struct ops;
static void ok(struct ops *op, struct ops val, void *p) {
    op->free(p);
    val.free(p);
    op->realloc(p, 0);
    val.realloc(p, 0);
    gusset_buf_free(0, 0, 0);
    gusset_status_free(0);
}
static void bad_alias(void *p) {
    void (*fp)(void*) = free;
    fp(p);
}
static void bad_paren(void *p) {
    (free)(p);
}
static void bad_multiline(void *p) {
    free
    (p);
}
static void bad_realloc(void *p) {
    (void)realloc(p, 0);
}
static void bad_realloc_multiline(void *p) {
    (void)realloc
    (p, 0);
}
`
	hits := scanCSource(src)
	want := []cViolation{
		{line: 20, symbol: "free"},
		{line: 24, symbol: "free"},
		{line: 27, symbol: "free"},
		{line: 31, symbol: "realloc"},
		{line: 34, symbol: "realloc"},
	}
	if len(hits) != len(want) {
		t.Fatalf("got %d hits %+v, want %d hits %+v", len(hits), hits, len(want), want)
	}
	for i := range want {
		if hits[i] != want[i] {
			t.Errorf("hit[%d] = %+v, want %+v", i, hits[i], want[i])
		}
	}
}

func TestR4PreambleAliasesParenMultilineAndRealloc(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.com/r4\n\ngo 1.27\n")
	write(t, dir, "bypass.go", `package r4
/*
#include <stdlib.h>
static void alias_drop(void *p) { void (*fp)(void*) = free; fp(p); }
static void paren_drop(void *p) { (free)(p); }
static void multi_drop(void *p) {
	free
	(p);
}
static void realloc_drop(void *p) { (void)realloc(p, 0); }
static void safe_member(struct ops *s, void *p) { s->free(p); }
*/
import "C"
`)
	v, err := checkAllocatorSymmetry(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(v, "\n")
	for _, want := range []string{
		"bypass.go:4: R4: free",
		"bypass.go:5: R4: free",
		"bypass.go:7: R4: free",
		"bypass.go:10: R4: realloc",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if len(v) != 4 {
		t.Errorf("want exactly 4 violations (s->free ignored), got %d:\n%s", len(v), got)
	}
}

func TestR4ScansSiblingCAndHeaderFiles(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod":              "module example.com/cfiles\n\ngo 1.27\n",
		"pkg/helper.c":        "#include <stdlib.h>\nvoid drop_c(void *p) { free(p); }\n",
		"pkg/helper.h":        "static inline void drop_h(void *p) {\n\t(void)realloc(p, 0);\n}\n",
		"pkg/extra.cc":        "void drop_cc(void *p) { (free)(p); }\n",
		"pkg/extra.cpp":       "void drop_cpp(void *p) { void (*fp)(void*) = free; fp(p); }\n",
		"pkg/extra.hh":        "inline void drop_hh(void *p) { free(p); }\n",
		"pkg/clean.h":         "/* free(p) in comment */\nvoid gusset_buf_free(void *p);\n",
		"testdata/ignore.c":   "void x(void *p) { free(p); }\n",
		"_skip/ignore.h":      "void x(void *p) { free(p); }\n",
		".hidden/ignore.c":    "void x(void *p) { free(p); }\n",
		"target/ignore.c":     "void x(void *p) { free(p); }\n",
		"vendor/ignore.c":     "void x(void *p) { free(p); }\n",
		"nested/go.mod":       "module example.com/nested\n\ngo 1.27\n",
		"nested/ignore.c":     "void x(void *p) { free(p); }\n",
		"internal/target/a.c": "void x(void *p) { free(p); }\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	v, err := checkAllocatorSymmetry(root)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(v, "\n")
	for _, want := range []string{
		filepath.Join("pkg", "helper.c") + ":2: R4: free",
		filepath.Join("pkg", "helper.h") + ":2: R4: realloc",
		filepath.Join("pkg", "extra.cc") + ":1: R4: free",
		filepath.Join("pkg", "extra.cpp") + ":1: R4: free",
		filepath.Join("pkg", "extra.hh") + ":1: R4: free",
		filepath.Join("internal", "target", "a.c") + ":1: R4: free",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"clean.h", "testdata", "_skip", ".hidden", "nested", "vendor"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("unexpected hit for %q in:\n%s", forbidden, got)
		}
	}
	if len(v) != 6 {
		t.Errorf("want exactly 6 violations, got %d:\n%s", len(v), got)
	}
}
