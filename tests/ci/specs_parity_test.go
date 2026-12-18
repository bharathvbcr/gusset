package ci_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Zero-dependency pure-Go specification validator for specs/001-* and specs/002-*.
// Enforces:
//  1. 7-layer specs/NNN-* directory structure and specs/README.md indexing.
//  2. specs/001-in-process-runtime-contract/contracts/abi-exports.md and
//     data-model.md parity against internal/ffi/exports.txt and internal/ffi/gusset.h.
//  3. specs/002-out-of-process-isolation/contracts/service.yaml parity against
//     internal/isolate/wire.go and internal/isolate/proc.go.
//
// Each validator is a pure function over paths/contents so TestSpecPlantedDriftIsCaught
// proves every check can fail on real drift.

var (
	specDirPattern   = regexp.MustCompile(`^[0-9]{3}-`)
	exportCountRe    = regexp.MustCompile(`(?m)^##\s+Exports\s+\(exactly\s+(\d+)\)\s*$`)
	tableExportRowRe = regexp.MustCompile("^\\|\\s*`([a-z0-9_]+)`\\s*\\|")
	cStatusDefRe     = regexp.MustCompile(`(?m)^#define\s+(FFI_[A-Z0-9_]+)\s+(\d+)\b`)
	mdStatusCodeRe   = regexp.MustCompile("`(FFI_[A-Z0-9_]+)`\\s+(\\d+)\\b")

	// Zero-dependency line extractors for specs/002-.../contracts/service.yaml.
	yamlEnvRe         = regexp.MustCompile(`(?m)^\s*env:\s*([A-Z0-9_]+)\b`)
	yamlReqFrameRe    = regexp.MustCompile(`(?m)^\s*request_frame_bytes:\s*(\d+)\b`)
	yamlRespFrameRe   = regexp.MustCompile(`(?m)^\s*response_frame_bytes:\s*"([^"]+)"`)
	yamlInlineInputRe = regexp.MustCompile(`(?m)^\s*inline_input_bytes:\s*(\d+)\b`)
	yamlVersionRe     = regexp.MustCompile(`(?m)^\s*first_frame_from_worker:.*\bversion:\s*(\d+)\b`)
	yamlReqOpEnumRe   = regexp.MustCompile(`(?m)^\s*op:\s*\{enum:\s*\[([^\]]+)\]\}`)
	yamlErrKindEnumRe = regexp.MustCompile(`(?m)^\s*kind:\s*\{enum:\s*\[([^\]]+)\]\}`)
	yamlHostMethodsRe = regexp.MustCompile(`(?m)^\s*host_methods:\s*\[([^\]]+)\]`)
)

// requiredSpecLayers are the 7 markdown layers required in every specs/NNN-* directory.
var requiredSpecLayers = []string{
	"spec.md",
	"plan.md",
	"tasks.md",
	"data-model.md",
	"research.md",
	"quickstart.md",
	"verification.md",
}

// validateSpecLayout verifies that every specs/NNN-* directory under specsDir
// has all 7 required layer files (each non-empty with a top-level heading),
// a non-empty contracts/ directory, and an entry in specs/README.md.
func validateSpecLayout(specsDir string) []string {
	entries, err := os.ReadDir(specsDir)
	if err != nil {
		return []string{fmt.Sprintf("read %s: %v", specsDir, err)}
	}

	var specDirs []string
	for _, e := range entries {
		if e.IsDir() && specDirPattern.MatchString(e.Name()) {
			specDirs = append(specDirs, e.Name())
		}
	}
	sort.Strings(specDirs)
	if len(specDirs) == 0 {
		return []string{fmt.Sprintf("%s contains no NNN-* specification directories", specsDir)}
	}

	var problems []string
	for _, name := range specDirs {
		dir := filepath.Join(specsDir, name)
		for _, layer := range requiredSpecLayers {
			p := filepath.Join(dir, layer)
			raw, err := os.ReadFile(p)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: missing required layer %s", name, layer))
				continue
			}
			trimmed := strings.TrimSpace(string(raw))
			if trimmed == "" {
				problems = append(problems, fmt.Sprintf("%s/%s: layer file is empty", name, layer))
				continue
			}
			if !strings.HasPrefix(trimmed, "# ") {
				problems = append(problems, fmt.Sprintf("%s/%s: layer file must start with a top-level '# ' heading", name, layer))
			}
		}

		contractsDir := filepath.Join(dir, "contracts")
		cEntries, err := os.ReadDir(contractsDir)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: missing required contracts/ directory", name))
		} else {
			nonEmptyFiles := 0
			for _, ce := range cEntries {
				if ce.IsDir() {
					continue
				}
				info, statErr := ce.Info()
				if statErr == nil && info.Size() > 0 {
					nonEmptyFiles++
				}
			}
			if nonEmptyFiles == 0 {
				problems = append(problems, fmt.Sprintf("%s/contracts: directory must contain at least one non-empty contract file", name))
			}
		}
	}

	readmePath := filepath.Join(specsDir, "README.md")
	readmeRaw, err := os.ReadFile(readmePath)
	if err != nil {
		problems = append(problems, fmt.Sprintf("missing %s: %v", readmePath, err))
	} else {
		readme := string(readmeRaw)
		for _, name := range specDirs {
			if !strings.Contains(readme, name+"/spec.md") {
				problems = append(problems, fmt.Sprintf("specs/README.md does not link to %s/spec.md", name))
			}
		}
	}

	return problems
}

// validateABIExportsParity checks abi-exports.md and 001 data-model.md against
// internal/ffi/exports.txt and internal/ffi/gusset.h.
func validateABIExportsParity(exportsTxt, gussetH, abiExportsMD, dataModelMD string) []string {
	var problems []string

	// Parse authoritative exports.txt.
	wantSet := map[string]bool{}
	var wantList []string
	for _, line := range strings.Split(exportsTxt, "\n") {
		sym := strings.TrimSpace(line)
		if sym == "" || strings.HasPrefix(sym, "#") {
			continue
		}
		if wantSet[sym] {
			problems = append(problems, fmt.Sprintf("exports.txt: duplicate symbol %q", sym))
			continue
		}
		wantSet[sym] = true
		wantList = append(wantList, sym)
	}
	sort.Strings(wantList)
	if len(wantList) == 0 {
		return []string{"exports.txt: contains no symbols"}
	}

	// Check heading count in abi-exports.md.
	if m := exportCountRe.FindStringSubmatch(abiExportsMD); m == nil {
		problems = append(problems, "abi-exports.md: missing '## Exports (exactly N)' heading")
	} else if declared, err := strconv.Atoi(m[1]); err != nil || declared != len(wantList) {
		problems = append(problems, fmt.Sprintf("abi-exports.md: heading declares %s exports, exports.txt has %d", m[1], len(wantList)))
	}

	// Parse markdown table rows in abi-exports.md.
	gotSet := map[string]bool{}
	for _, line := range strings.Split(abiExportsMD, "\n") {
		m := tableExportRowRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		sym := m[1]
		if gotSet[sym] {
			problems = append(problems, fmt.Sprintf("abi-exports.md: duplicate symbol %q", sym))
			continue
		}
		gotSet[sym] = true
	}

	for _, sym := range wantList {
		if !gotSet[sym] {
			problems = append(problems, fmt.Sprintf("abi-exports.md: missing export %q from internal/ffi/exports.txt", sym))
		}
	}
	var extra []string
	for sym := range gotSet {
		if !wantSet[sym] {
			extra = append(extra, sym)
		}
	}
	sort.Strings(extra)
	for _, sym := range extra {
		problems = append(problems, fmt.Sprintf("abi-exports.md: documents %q which is not in internal/ffi/exports.txt", sym))
	}

	// Parse authoritative FFI_* status codes from gusset.h.
	wantStatus := map[string]int{}
	for _, m := range cStatusDefRe.FindAllStringSubmatch(gussetH, -1) {
		v, err := strconv.Atoi(m[2])
		if err == nil {
			wantStatus[m[1]] = v
		}
	}
	if len(wantStatus) == 0 {
		problems = append(problems, "gusset.h: found no '#define FFI_*' status codes")
	} else {
		checkStatusDoc := func(docName, src string) {
			gotStatus := map[string]int{}
			for _, m := range mdStatusCodeRe.FindAllStringSubmatch(src, -1) {
				v, err := strconv.Atoi(m[2])
				if err == nil {
					gotStatus[m[1]] = v
				}
			}
			var keys []string
			for k := range wantStatus {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				v, ok := gotStatus[k]
				if !ok {
					problems = append(problems, fmt.Sprintf("%s: missing status code %s %d from gusset.h", docName, k, wantStatus[k]))
				} else if v != wantStatus[k] {
					problems = append(problems, fmt.Sprintf("%s: status code %s is %d, gusset.h defines %d", docName, k, v, wantStatus[k]))
				}
			}
			for k := range gotStatus {
				if _, ok := wantStatus[k]; !ok {
					problems = append(problems, fmt.Sprintf("%s: documents unknown status code %s", docName, k))
				}
			}
		}
		checkStatusDoc("abi-exports.md", abiExportsMD)
		checkStatusDoc("001 data-model.md", dataModelMD)
	}

	return problems
}

type isolateCodeFacts struct {
	protocolVersion int
	maxInlineInput  int
	maxRequestFrame int
	respFrameExpr   string
	envProtocolFD   string
	ops             []string
	kinds           []string
	procMethods     map[string]bool
}

func extractIsolateFacts(wireSrc, procSrc string) (isolateCodeFacts, error) {
	fset := token.NewFileSet()
	wireAST, err := parser.ParseFile(fset, "wire.go", wireSrc, 0)
	if err != nil {
		return isolateCodeFacts{}, fmt.Errorf("parse wire.go: %w", err)
	}
	procAST, err := parser.ParseFile(fset, "proc.go", procSrc, 0)
	if err != nil {
		return isolateCodeFacts{}, fmt.Errorf("parse proc.go: %w", err)
	}

	facts := isolateCodeFacts{procMethods: map[string]bool{}}

	evalIntExpr := func(e ast.Expr) (int, bool) {
		switch x := e.(type) {
		case *ast.BasicLit:
			if x.Kind == token.INT {
				v, err := strconv.Atoi(x.Value)
				return v, err == nil
			}
		case *ast.BinaryExpr:
			if x.Op == token.SHL {
				l, lok := x.X.(*ast.BasicLit)
				r, rok := x.Y.(*ast.BasicLit)
				if lok && rok && l.Kind == token.INT && r.Kind == token.INT {
					lv, err1 := strconv.Atoi(l.Value)
					rv, err2 := strconv.Atoi(r.Value)
					if err1 == nil && err2 == nil {
						return lv << rv, true
					}
				}
			}
		}
		return 0, false
	}

	unquote := func(e ast.Expr) (string, bool) {
		lit, ok := e.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(lit.Value)
		return s, err == nil
	}

	for _, decl := range wireAST.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				val := vs.Values[i]
				switch name.Name {
				case "protocolVersion":
					if v, ok := evalIntExpr(val); ok {
						facts.protocolVersion = v
					}
				case "maxInlineInput":
					if v, ok := evalIntExpr(val); ok {
						facts.maxInlineInput = v
					}
				case "maxRequestFrame":
					if v, ok := evalIntExpr(val); ok {
						facts.maxRequestFrame = v
					}
				case "maxResponseFrame":
					start := fset.Position(val.Pos()).Offset
					end := fset.Position(val.End()).Offset
					if start >= 0 && end <= len(wireSrc) && start < end {
						facts.respFrameExpr = strings.TrimSpace(wireSrc[start:end])
					}
				default:
					if strings.HasPrefix(name.Name, "op") {
						if s, ok := unquote(val); ok {
							facts.ops = append(facts.ops, s)
						}
					} else if strings.HasPrefix(name.Name, "kind") {
						if s, ok := unquote(val); ok {
							facts.kinds = append(facts.kinds, s)
						}
					}
				}
			}
		}
	}

	for _, decl := range procAST.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.CONST {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if name.Name == "EnvProtocolFD" && i < len(vs.Values) {
						if s, ok := unquote(vs.Values[i]); ok {
							facts.envProtocolFD = s
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Recv == nil || len(d.Recv.List) != 1 || !d.Name.IsExported() {
				continue
			}
			typ := d.Recv.List[0].Type
			if star, ok := typ.(*ast.StarExpr); ok {
				typ = star.X
			}
			if id, ok := typ.(*ast.Ident); ok && id.Name == "Proc" {
				facts.procMethods[d.Name.Name] = true
			}
		}
	}

	sort.Strings(facts.ops)
	sort.Strings(facts.kinds)
	return facts, nil
}

func parseYAMLFlowList(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(item)
		if len(tok) >= 2 && ((tok[0] == '"' && tok[len(tok)-1] == '"') || (tok[0] == '\'' && tok[len(tok)-1] == '\'')) {
			tok = tok[1 : len(tok)-1]
		}
		out = append(out, tok)
	}
	return out
}

func equalStringSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	for i := range ac {
		if ac[i] != bc[i] {
			return false
		}
	}
	return true
}

// validateIsolateServiceParity checks specs/002-out-of-process-isolation/contracts/service.yaml
// against internal/isolate/wire.go and internal/isolate/proc.go.
func validateIsolateServiceParity(serviceYAML, wireSrc, procSrc string) []string {
	facts, err := extractIsolateFacts(wireSrc, procSrc)
	if err != nil {
		return []string{err.Error()}
	}

	var problems []string

	if m := yamlEnvRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing transport.env")
	} else if m[1] != facts.envProtocolFD {
		problems = append(problems, fmt.Sprintf("service.yaml: transport.env is %q, internal/isolate/proc.go defines %q", m[1], facts.envProtocolFD))
	}

	if m := yamlReqFrameRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing bounds.request_frame_bytes")
	} else if v, err := strconv.Atoi(m[1]); err != nil || v != facts.maxRequestFrame {
		problems = append(problems, fmt.Sprintf("service.yaml: request_frame_bytes is %s, wire.go maxRequestFrame is %d", m[1], facts.maxRequestFrame))
	}

	if m := yamlInlineInputRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing bounds.inline_input_bytes")
	} else if v, err := strconv.Atoi(m[1]); err != nil || v != facts.maxInlineInput {
		problems = append(problems, fmt.Sprintf("service.yaml: inline_input_bytes is %s, wire.go maxInlineInput is %d", m[1], facts.maxInlineInput))
	}

	if m := yamlRespFrameRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing bounds.response_frame_bytes")
	} else {
		// Normalize 64<<10 to 65536 when comparing the symbolic formula.
		normCode := strings.ReplaceAll(strings.ReplaceAll(facts.respFrameExpr, "64<<10", "65536"), " ", "")
		normYAML := strings.ReplaceAll(m[1], " ", "")
		if normYAML != normCode {
			problems = append(problems, fmt.Sprintf("service.yaml: response_frame_bytes is %q, wire.go maxResponseFrame is %q", m[1], facts.respFrameExpr))
		}
	}

	if m := yamlVersionRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing handshake.first_frame_from_worker.version")
	} else if v, err := strconv.Atoi(m[1]); err != nil || v != facts.protocolVersion {
		problems = append(problems, fmt.Sprintf("service.yaml: handshake version is %s, wire.go protocolVersion is %d", m[1], facts.protocolVersion))
	}

	if m := yamlReqOpEnumRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing request.op.enum")
	} else {
		gotOps := parseYAMLFlowList(m[1])
		if !equalStringSets(gotOps, facts.ops) {
			problems = append(problems, fmt.Sprintf("service.yaml: request.op.enum is %v, wire.go defines %v", gotOps, facts.ops))
		}
	}

	if m := yamlErrKindEnumRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing response.err.kind.enum")
	} else {
		gotKinds := parseYAMLFlowList(m[1])
		if !equalStringSets(gotKinds, facts.kinds) {
			problems = append(problems, fmt.Sprintf("service.yaml: response.err.kind.enum is %v, wire.go defines %v", gotKinds, facts.kinds))
		}
	}

	if m := yamlHostMethodsRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml: missing host_methods")
	} else {
		gotMethods := parseYAMLFlowList(m[1])
		var procList []string
		for k := range facts.procMethods {
			procList = append(procList, k)
		}
		sort.Strings(procList)
		if !equalStringSets(gotMethods, procList) {
			problems = append(problems, fmt.Sprintf("service.yaml: host_methods is %v, *isolate.Proc exports %v", gotMethods, procList))
		}
	}

	return problems
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestSpecStructureIsValid(t *testing.T) {
	for _, p := range validateSpecLayout("../../specs") {
		t.Error(p)
	}
}

func TestSpecABIExportsParity(t *testing.T) {
	exportsTxt := readFileString(t, "../../internal/ffi/exports.txt")
	gussetH := readFileString(t, "../../internal/ffi/gusset.h")
	abiMD := readFileString(t, "../../specs/001-in-process-runtime-contract/contracts/abi-exports.md")
	dataModelMD := readFileString(t, "../../specs/001-in-process-runtime-contract/data-model.md")

	for _, p := range validateABIExportsParity(exportsTxt, gussetH, abiMD, dataModelMD) {
		t.Error(p)
	}
}

func TestSpecIsolateServiceParity(t *testing.T) {
	serviceYAML := readFileString(t, "../../specs/002-out-of-process-isolation/contracts/service.yaml")
	wireSrc := readFileString(t, "../../internal/isolate/wire.go")
	procSrc := readFileString(t, "../../internal/isolate/proc.go")

	for _, p := range validateIsolateServiceParity(serviceYAML, wireSrc, procSrc) {
		t.Error(p)
	}
}

// TestSpecPlantedDriftIsCaught proves every spec parity rule fails loudly on drift.
func TestSpecPlantedDriftIsCaught(t *testing.T) {
	t.Run("missing layer file", func(t *testing.T) {
		root := t.TempDir()
		specDir := filepath.Join(root, "001-demo")
		if err := os.MkdirAll(filepath.Join(specDir, "contracts"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, layer := range requiredSpecLayers {
			if layer == "verification.md" {
				continue
			}
			if err := os.WriteFile(filepath.Join(specDir, layer), []byte("# Heading\nbody\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(specDir, "contracts", "c.md"), []byte("# C\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("001-demo/spec.md\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		probs := validateSpecLayout(root)
		if len(probs) == 0 || !strings.Contains(strings.Join(probs, "\n"), "verification.md") {
			t.Fatalf("expected missing verification.md error, got %v", probs)
		}
	})

	t.Run("unindexed spec in README", func(t *testing.T) {
		root := t.TempDir()
		specDir := filepath.Join(root, "003-orphan")
		if err := os.MkdirAll(filepath.Join(specDir, "contracts"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, layer := range requiredSpecLayers {
			if err := os.WriteFile(filepath.Join(specDir, layer), []byte("# Heading\nbody\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(specDir, "contracts", "c.md"), []byte("# C\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Specs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		probs := validateSpecLayout(root)
		if len(probs) == 0 || !strings.Contains(strings.Join(probs, "\n"), "003-orphan/spec.md") {
			t.Fatalf("expected README link error, got %v", probs)
		}
	})

	exportsTxt := readFileString(t, "../../internal/ffi/exports.txt")
	gussetH := readFileString(t, "../../internal/ffi/gusset.h")
	abiMD := readFileString(t, "../../specs/001-in-process-runtime-contract/contracts/abi-exports.md")
	dataModelMD := readFileString(t, "../../specs/001-in-process-runtime-contract/data-model.md")

	t.Run("ABI missing export", func(t *testing.T) {
		drifted := exportsTxt + "gusset_planted_extra\n"
		probs := validateABIExportsParity(drifted, gussetH, abiMD, dataModelMD)
		if !strings.Contains(strings.Join(probs, "\n"), "gusset_planted_extra") {
			t.Fatalf("expected missing export error, got %v", probs)
		}
	})

	t.Run("ABI wrong status code", func(t *testing.T) {
		drifted := strings.Replace(abiMD, "`FFI_BAD_ARG` 4", "`FFI_BAD_ARG` 99", 1)
		probs := validateABIExportsParity(exportsTxt, gussetH, drifted, dataModelMD)
		if !strings.Contains(strings.Join(probs, "\n"), "FFI_BAD_ARG") {
			t.Fatalf("expected FFI_BAD_ARG mismatch, got %v", probs)
		}
	})

	serviceYAML := readFileString(t, "../../specs/002-out-of-process-isolation/contracts/service.yaml")
	wireSrc := readFileString(t, "../../internal/isolate/wire.go")
	procSrc := readFileString(t, "../../internal/isolate/proc.go")

	serviceCases := []struct {
		name    string
		old     string
		new     string
		wantSub string
	}{
		{"env mismatch", "GUSSET_ISOLATE_PROTOCOL_FD", "GUSSET_WRONG_ENV", "transport.env"},
		{"request frame bound", "request_frame_bytes: 65536", "request_frame_bytes: 32768", "request_frame_bytes"},
		{"inline input bound", "inline_input_bytes: 4096", "inline_input_bytes: 8192", "inline_input_bytes"},
		{"protocol version", "version: 1", "version: 2", "handshake version"},
		{"request op enum", "[hello, submit, cancel]", "[hello, submit]", "request.op.enum"},
		{"err kind enum", `["", closed, shutdown, deadline, canceled, other]`, `["", closed, other]`, "response.err.kind.enum"},
		{"host methods", "[Call, Submit, Wait, Discard, Close]", "[Call, Submit, Wait, Close]", "host_methods"},
	}
	for _, tc := range serviceCases {
		t.Run("service.yaml "+tc.name, func(t *testing.T) {
			drifted := strings.Replace(serviceYAML, tc.old, tc.new, 1)
			if drifted == serviceYAML {
				t.Fatalf("test fixture did not mutate service.yaml for %q", tc.name)
			}
			probs := validateIsolateServiceParity(drifted, wireSrc, procSrc)
			if !strings.Contains(strings.Join(probs, "\n"), tc.wantSub) {
				t.Fatalf("expected %q error, got %v", tc.wantSub, probs)
			}
		})
	}
}
