package analyzers

import (
	"sort"

	"golang.org/x/tools/go/analysis"
)

// R4Analyzer enforces Gusset Rule R4 across all analyzed packages:
// Go and C shims must never call or reference C.free, C.realloc, free, or realloc
// on Rust-owned memory (including parenthesized calls, macro aliases, function
// pointers, and sibling .c files), honoring the tests/cgoprobe allowlist.
var R4Analyzer = &analysis.Analyzer{
	Name: "gussetr4",
	Doc:  "enforces Gusset R4: no C.free/C.realloc or C free/realloc (including macros, parens, fn-ptrs, and .c files)",
	Run:  runR4,
}

func runR4(pass *analysis.Pass) (any, error) {
	info, err := InspectCgo(pass)
	if err != nil {
		return nil, err
	}

	// 1. Flag Go-side C.free and C.realloc references (call, alias, function value, etc.).
	for _, ref := range info.GoCRefs {
		if ref.Name != "free" && ref.Name != "realloc" {
			continue
		}
		if CrossFreeAllowed(ref.Filename) {
			continue
		}
		pass.Reportf(ref.Pos, "R4: C.%s on Rust-owned memory; use gusset_buf_free / Buffer.Free", ref.Name)
	}

	// 2. Flag C-side free and realloc references (in cgo preambles and sibling .c files),
	//    including (free)(p), (realloc)(p, n), macro aliases, and function pointers.
	if info.CGraph != nil && len(info.CGraph.AllocRefs) > 0 {
		refs := append([]cRefWithSort(nil), makeSortedAllocRefs(info)...)
		type key struct {
			file string
			line int
			sym  string
		}
		seen := make(map[key]bool, len(refs))
		for _, r := range refs {
			if CrossFreeAllowed(r.filename) {
				continue
			}
			k := key{file: r.filename, line: r.line, sym: r.sym}
			if seen[k] {
				continue
			}
			seen[k] = true
			pos := info.PosForFileLine(pass, r.filename, r.line, r.col)
			pass.Reportf(pos, "R4: %s in C code; Rust memory is released only by its own *_free export", r.sym)
		}
	}

	return nil, nil
}

type cRefWithSort struct {
	filename string
	line     int
	col      int
	sym      string
}

func makeSortedAllocRefs(info *PackageCgoInfo) []cRefWithSort {
	out := make([]cRefWithSort, 0, len(info.CGraph.AllocRefs))
	for _, r := range info.CGraph.AllocRefs {
		out = append(out, cRefWithSort{
			filename: r.Filename,
			line:     r.Line,
			col:      r.Column,
			sym:      r.Symbol,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].filename != out[j].filename {
			return out[i].filename < out[j].filename
		}
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].sym < out[j].sym
	})
	return out
}
