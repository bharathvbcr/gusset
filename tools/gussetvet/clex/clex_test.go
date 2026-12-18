package clex

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func parseGo(t *testing.T, src string) (*token.FileSet, []Finding) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parseGo: %v", err)
	}
	return fset, ScanPreambleR4(f)
}

func TestScanPreambleR4_AdversarialEvasions(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantLine int
		wantSub  string
	}{
		{
			name: "direct free call",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) { free(p); }
*/
import "C"
`,
			wantLine: 4,
			wantSub:  "free()",
		},
		{
			name: "block comment between free and paren in line-comment preamble",
			src: `package p
// #include <stdlib.h>
// static void drop(void* p) {
//   free /* bypass */ (p);
// }
import "C"
`,
			wantLine: 4,
			wantSub:  "free()",
		},
		{
			name: "line comment between free and paren",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  free // bypass
  (p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "parenthesized (free)(p)",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  (free)(p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "double parenthesized and deref (*free)(p)",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  ((*free))(p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "multi-line free call",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  free
    (p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "backslash line continuation in free",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  fr\
ee(p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "function pointer alias",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  void (*fn)(void*) = free;
  fn(p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "address-of function pointer alias",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  void (*fn)(void*) = &free;
  fn(p);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "free()",
		},
		{
			name: "macro wrapping free",
			src: `package p
/*
#include <stdlib.h>
#define DROP(x) (free)(x)
*/
import "C"
`,
			wantLine: 4,
			wantSub:  "free()",
		},
		{
			name: "realloc with literal 0",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  realloc(p, 0);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "realloc(..., 0)",
		},
		{
			name: "realloc with cast (size_t)0UL",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  realloc(p, (size_t)0UL);
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "realloc(..., 0)",
		},
		{
			name: "realloc with hex 0x0 and parens",
			src: `package p
/*
#include <stdlib.h>
static void drop(void* p) {
  (realloc)(p, (0x0));
}
*/
import "C"
`,
			wantLine: 5,
			wantSub:  "realloc(..., 0)",
		},
	}

	for _, tc := range cases {
		if tc.wantLine == 0 {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			fset, findings := parseGo(t, tc.src)
			if len(findings) != 1 {
				t.Fatalf("want 1 finding, got %d: %+v", len(findings), findings)
			}
			gotLine := fset.Position(findings[0].Pos).Line
			if gotLine != tc.wantLine {
				t.Errorf("line = %d, want %d (msg: %s)", gotLine, tc.wantLine, findings[0].Message)
			}
			if !strings.Contains(findings[0].Message, tc.wantSub) {
				t.Errorf("message %q does not contain %q", findings[0].Message, tc.wantSub)
			}
		})
	}
}

func TestScanPreambleR4_IgnoresCommentsStringsAndSafeSymbols(t *testing.T) {
	src := `package p
// #include <stdlib.h>
// #cgo noescape gusset_buf_free
// #cgo nocallback gusset_buf_free
// /* free(p) inside a C block comment must be ignored */
// // free(p) inside a C line comment must be ignored
// static const char* msg = "free(p) and realloc(p, 0) in a string literal";
// struct Holder { int free; };
// static void ok(struct Holder* h, void* p) {
//   h->free = 1;
//   (*h).free = 2;
//   gusset_buf_free(p);
//   void* q = realloc(p, 64);
//   (void)q;
// }
import "C"
`
	_, findings := parseGo(t, src)
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings on clean preamble, got %d: %+v", len(findings), findings)
	}
}

func TestExtractTypedefs(t *testing.T) {
	src := `package p
/*
typedef uint64_t MyHandle;
typedef struct {
  int32_t code;
  char* msg;
} FfiStatus;
typedef void (*CallbackFn)(int);
*/
import "C"
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	got := ExtractTypedefs(f)
	for _, want := range []string{"MyHandle", "FfiStatus"} {
		if !got[want] {
			t.Errorf("missing typedef %q in %v", want, got)
		}
	}
}
