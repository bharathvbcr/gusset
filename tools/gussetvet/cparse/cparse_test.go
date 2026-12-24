package cparse

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePreamble_AllocViolations(t *testing.T) {
	src := `
#cgo LDFLAGS: -lgusset
#include <stdlib.h>

#define MY_FREE free
#define DROP(x) free(x)
#define GROW(p, n) realloc(p, n)
#define CAT(a, b) a##b

static void direct_free(void *p) { free(p); }
static void paren_free(void *p) { (free)(p); }
static void macro_obj_free(void *p) { MY_FREE(p); }
static void macro_fn_free(void *p) { DROP(p); }
static void token_paste_free(void *p) { CAT(fr, ee)(p); }
static void* direct_realloc(void *p, size_t n) { return realloc(p, n); }
static void* paren_realloc(void *p, size_t n) { return (realloc)(p, n); }
static void* macro_realloc(void *p, size_t n) { return GROW(p, n); }
static void fnptr_free(void *p) {
	void (*fn)(void*) = free;
	fn(p);
}
static void fnptr_addr_realloc(void) {
	void *(*fn)(void*, size_t) = &realloc;
	(void)fn;
}
static void (*global_free)(void*) = free;
`
	u := ParsePreamble("test.go", src, ParseOptions{LineOffset: 10})
	if u.UsedFallback {
		t.Fatalf("expected modernc.org/cc/v4 parse, got fallback: %v", u.ParseErr)
	}

	wantCallers := map[string]string{
		"direct_free":        "free",
		"paren_free":         "free",
		"macro_obj_free":     "free",
		"macro_fn_free":      "free",
		"token_paste_free":   "free",
		"direct_realloc":     "realloc",
		"paren_realloc":      "realloc",
		"macro_realloc":      "realloc",
		"fnptr_free":         "free",
		"fnptr_addr_realloc": "realloc",
		"global_free":        "free",
		"MY_FREE":            "free",
		"DROP":               "free",
		"GROW":               "realloc",
	}

	found := map[string]string{}
	for _, r := range u.AllocRefs {
		found[r.Caller] = r.Symbol
		if r.Line <= 10 {
			t.Errorf("ref %+v did not apply LineOffset=10", r)
		}
	}
	for caller, wantSym := range wantCallers {
		gotSym, ok := found[caller]
		if !ok {
			t.Errorf("missing alloc violation for caller %q (want %q); got refs: %+v", caller, wantSym, u.AllocRefs)
		} else if gotSym != wantSym {
			t.Errorf("caller %q: got symbol %q, want %q", caller, gotSym, wantSym)
		}
	}
}

func TestParsePreamble_NoFalsePositives(t *testing.T) {
	src := `
#include <stdlib.h>
#include <stdint.h>

typedef struct {
	int free;
	int realloc;
} MyStruct;

extern void gusset_buf_free(void *h, uint64_t id, void *st);
extern void gusset_status_free(void *st);

static int clean_fn(MyStruct *s, void *h, uint64_t id, void *st) {
	// free(p) in a comment
	const char *msg = "free(p) and realloc(p, 1) in a string";
	(void)msg;
	gusset_buf_free(h, id, st);
	gusset_status_free(st);
	return s->free + s->realloc;
}

static int shadowed_local(int free) {
	int realloc = free + 1;
	return realloc;
}
`
	u := ParsePreamble("clean.go", src, ParseOptions{})
	if u.UsedFallback {
		t.Fatalf("expected modernc.org/cc/v4 parse, got fallback")
	}
	if len(u.AllocRefs) != 0 {
		t.Fatalf("expected 0 alloc violations, got: %+v", u.AllocRefs)
	}
}

func TestGraph_DirectAndTransitiveTrampolines(t *testing.T) {
	preamble := `
#include <stdint.h>
extern int32_t gusset_submit(void *h);
extern int32_t helper_c(void *h);

#define SUBMIT_ALIAS gusset_submit

static int32_t direct_wrap(void *h) {
	return gusset_submit(h);
}

static int32_t macro_wrap(void *h) {
	return SUBMIT_ALIAS(h);
}

static int32_t hop1(void *h) {
	return helper_c(h);
}

static int32_t fnptr_wrap(void *h) {
	int32_t (*fn)(void*) = gusset_submit;
	return fn(h);
}

static int32_t innocent(int32_t x) {
	return x + 1;
}
`
	dir := t.TempDir()
	cPath := filepath.Join(dir, "helper.c")
	cSrc := `
#include <stdint.h>
extern int32_t gusset_submit(void *h);

static int32_t hop2(void *h) {
	return (gusset_submit)(h);
}

int32_t helper_c(void *h) {
	return hop2(h);
}
`
	if err := os.WriteFile(cPath, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	u1 := ParsePreamble("shim.go", preamble, ParseOptions{IncludeDirs: []string{dir}})
	if u1.UsedFallback {
		t.Fatalf("preamble used fallback")
	}
	u2, err := ParseFile(cPath, ParseOptions{IncludeDirs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	if u2.UsedFallback {
		t.Fatalf("helper.c used fallback")
	}

	g := Merge(u1, u2)
	exports := map[string]bool{"gusset_submit": true}
	trampolines := g.FindTrampolines(exports)

	byName := map[string]Trampoline{}
	for _, tr := range trampolines {
		byName[tr.Name] = tr
	}

	for _, want := range []string{"direct_wrap", "macro_wrap", "hop1", "helper_c", "hop2", "fnptr_wrap", "SUBMIT_ALIAS"} {
		tr, ok := byName[want]
		if !ok {
			t.Errorf("missing trampoline %q; found: %+v", want, trampolines)
			continue
		}
		if tr.Export != "gusset_submit" {
			t.Errorf("trampoline %q: export = %q, want gusset_submit", want, tr.Export)
		}
	}
	if _, ok := byName["innocent"]; ok {
		t.Errorf("innocent should not be flagged as a trampoline")
	}
	if chain := FormatChain(byName["hop1"].Chain); !strings.Contains(chain, "hop1 -> helper_c -> hop2 -> gusset_submit") {
		t.Errorf("unexpected multi-hop chain for hop1: %q", chain)
	}
}
