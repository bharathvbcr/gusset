package analyzers

import (
	"fmt"
	"sort"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gusset/tools/gussetvet/cparse"
)

var r5ExportsFlag string

// R5Analyzer enforces Gusset Rule R5 across all analyzed packages:
//   - Every Go reference to an exported C symbol carries both `#cgo noescape`
//     and `#cgo nocallback` in the package's `import "C"` preambles.
//   - No C function or macro in an `import "C"` preamble or sibling `.c` file
//     acts as a direct or transitive trampoline calling an exported symbol.
//   - No Go function uses `//export` to create a callback from C into Go.
var R5Analyzer = &analysis.Analyzer{
	Name: "gussetr5",
	Doc:  "enforces Gusset R5: #cgo noescape/nocallback directives, no C trampolines, and no //export callbacks",
	Run:  runR5,
}

func init() {
	R5Analyzer.Flags.StringVar(&r5ExportsFlag, "exports", "", "path to exports.txt listing exported C symbols")
}

func runR5(pass *analysis.Pass) (any, error) {
	info, err := InspectCgo(pass)
	if err != nil {
		return nil, err
	}

	// 1. Reject //export callbacks from C into Go in any file of any package.
	for _, ec := range info.ExportComments {
		pass.Reportf(ec.Pos, "R5: //export makes Go callable from C; Gusset exports must never call back into Go")
	}

	// If the package has no cgo references, no preambles, and no sibling .c files,
	// there is nothing more to check for R5.
	if len(info.GoCRefs) == 0 && !info.SawCgo && len(info.CFiles) == 0 &&
		(info.CGraph == nil || (len(info.CGraph.Functions) == 0 && len(info.CGraph.MacroDefs) == 0)) {
		return nil, nil
	}

	exportSet, _, err := resolveExports(r5ExportsFlag, info.PkgDir)
	if err != nil {
		return nil, err
	}

	// 2. Check #cgo noescape and #cgo nocallback for every Go reference to an export.
	type missingKey struct {
		file string
		sym  string
		kind string
	}
	reportedMissing := make(map[missingKey]bool)
	for _, ref := range info.GoCRefs {
		if !exportSet[ref.Name] {
			continue
		}
		for _, kind := range []string{"noescape", "nocallback"} {
			want := fmt.Sprintf("#cgo %s %s", kind, ref.Name)
			if !info.Directives[want] {
				k := missingKey{file: ref.Filename, sym: ref.Name, kind: kind}
				if reportedMissing[k] {
					continue
				}
				reportedMissing[k] = true
				pass.Reportf(ref.Pos, "R5: missing '%s'", want)
			}
		}
	}

	// 3. Detect direct and transitive C trampolines in preambles and sibling .c files.
	trampolines := info.CGraph.FindTrampolines(exportSet)
	trampolineByName := make(map[string]cparse.Trampoline, len(trampolines))
	for _, tr := range trampolines {
		trampolineByName[tr.Name] = tr
		pos := info.PosForFileLine(pass, tr.Def.Filename, tr.Def.Line, tr.Def.Column)
		pass.Reportf(pos, "R5: C trampoline %s reaches export %s (%s), bypassing #cgo noescape/nocallback",
			tr.Name, tr.Export, cparse.FormatChain(tr.Chain))
	}

	// 4. Also flag Go call sites that invoke a detected C trampoline via C.<name>.
	if len(trampolineByName) > 0 {
		type goTrampKey struct {
			file string
			line int
			name string
		}
		seenGoTramp := make(map[goTrampKey]bool)
		// Sort refs for deterministic output.
		refs := append([]GoCRef(nil), info.GoCRefs...)
		sort.Slice(refs, func(i, j int) bool {
			if refs[i].Filename != refs[j].Filename {
				return refs[i].Filename < refs[j].Filename
			}
			if refs[i].Line != refs[j].Line {
				return refs[i].Line < refs[j].Line
			}
			return refs[i].Name < refs[j].Name
		})
		for _, ref := range refs {
			tr, ok := trampolineByName[ref.Name]
			if !ok {
				continue
			}
			k := goTrampKey{file: ref.Filename, line: ref.Line, name: ref.Name}
			if seenGoTramp[k] {
				continue
			}
			seenGoTramp[k] = true
			pass.Reportf(ref.Pos, "R5: C.%s invokes C trampoline reaching export %s (%s), bypassing #cgo noescape/nocallback",
				ref.Name, tr.Export, cparse.FormatChain(tr.Chain))
		}
	}

	return nil, nil
}
