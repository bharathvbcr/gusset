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

// Pure-Go specification validation suite. Runs as part of `go test ./...` on
// every CI leg (and `make check-specs` locally) with zero external binaries.
// Each validator is a pure function so planted-drift tests prove it fails on
// every class of regression.

var requiredSpecLayers = []string{
	"spec.md",
	"plan.md",
	"data-model.md",
	"tasks.md",
	"quickstart.md",
	"research.md",
	"verification.md",
}

var specDirPattern = regexp.MustCompile(`^\d{3}-`)

// validateSpecDirs checks every specs/NNN-* directory under specsRoot for the
// 7-layer specification files, a non-empty contracts/ directory, level-1
// markdown headings, and an entry in specs/README.md.
func validateSpecDirs(specsRoot string) []string {
	var problems []string

	entries, err := os.ReadDir(specsRoot)
	if err != nil {
		return []string{fmt.Sprintf("cannot read specs directory %s: %v", specsRoot, err)}
	}

	readmeBytes, readmeErr := os.ReadFile(filepath.Join(specsRoot, "README.md"))
	if readmeErr != nil {
		problems = append(problems, fmt.Sprintf("missing specs/README.md: %v", readmeErr))
	}
	readmeText := string(readmeBytes)

	var specDirs []string
	for _, e := range entries {
		if e.IsDir() && specDirPattern.MatchString(e.Name()) {
			specDirs = append(specDirs, e.Name())
		}
	}
	sort.Strings(specDirs)
	if len(specDirs) == 0 {
		return append(problems, fmt.Sprintf("no specs/NNN-* directories found under %s", specsRoot))
	}

	for _, dir := range specDirs {
		fullDir := filepath.Join(specsRoot, dir)
		if readmeErr == nil && !strings.Contains(readmeText, dir) {
			problems = append(problems, fmt.Sprintf("specs/README.md does not reference %s", dir))
		}
		for _, layer := range requiredSpecLayers {
			p := filepath.Join(fullDir, layer)
			data, err := os.ReadFile(p)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: missing required layer file %s", dir, layer))
				continue
			}
			trimmed := strings.TrimSpace(string(data))
			if trimmed == "" {
				problems = append(problems, fmt.Sprintf("%s/%s: file is empty", dir, layer))
				continue
			}
			if !hasTopLevelHeading(trimmed) {
				problems = append(problems, fmt.Sprintf("%s/%s: missing top-level '# ' markdown heading", dir, layer))
			}
		}

		contractsDir := filepath.Join(fullDir, "contracts")
		cEntries, err := os.ReadDir(contractsDir)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: missing required contracts/ directory", dir))
			continue
		}
		fileCount := 0
		for _, ce := range cEntries {
			if !ce.IsDir() {
				fileCount++
			}
		}
		if fileCount == 0 {
			problems = append(problems, fmt.Sprintf("%s/contracts/: directory contains no contract files", dir))
		}
	}

	return problems
}

func hasTopLevelHeading(md string) bool {
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "# ") {
			return true
		}
	}
	return false
}

func TestSpecDirectoriesHaveRequiredLayers(t *testing.T) {
	for _, p := range validateSpecDirs("../../specs") {
		t.Error(p)
	}
}

// --- C ABI exports and status codes parity -----------------------------------

var (
	abiExportsHeadingRe = regexp.MustCompile(`(?m)^##\s+Exports\s+\(exactly\s+(\d+)\)`)
	abiTableRowRe       = regexp.MustCompile("^\\|\\s*`([a-zA-Z0-9_]+)`\\s*\\|")
	abiStatusPairRe     = regexp.MustCompile("`(FFI_[A-Z_]+)`\\s+(\\d+)")
	headerStatusRe      = regexp.MustCompile(`(?m)^#define\s+(FFI_[A-Z_]+)\s+(\d+)\s*$`)
)

func parseExportsTxt(src string) []string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func parseHeaderStatusCodes(headerSrc string) map[string]int {
	out := map[string]int{}
	for _, m := range headerStatusRe.FindAllStringSubmatch(headerSrc, -1) {
		v, err := strconv.Atoi(m[2])
		if err == nil {
			out[m[1]] = v
		}
	}
	return out
}

// validateABIExportsParity compares the markdown export table and status codes
// in abi-exports.md against internal/ffi/exports.txt and internal/ffi/gusset.h.
func validateABIExportsParity(abiDoc, exportsTxt, headerSrc string) []string {
	var problems []string

	wantExports := parseExportsTxt(exportsTxt)
	if len(wantExports) == 0 {
		return []string{"internal/ffi/exports.txt contains no exported symbols"}
	}

	// Check heading count: "## Exports (exactly N)"
	hm := abiExportsHeadingRe.FindStringSubmatch(abiDoc)
	if hm == nil {
		problems = append(problems, "abi-exports.md missing '## Exports (exactly N)' heading")
	} else {
		declaredCount, _ := strconv.Atoi(hm[1])
		if declaredCount != len(wantExports) {
			problems = append(problems, fmt.Sprintf("abi-exports.md declares 'exactly %d' exports, but exports.txt has %d", declaredCount, len(wantExports)))
		}
	}

	// Extract exports table rows inside the Exports section.
	docExports, dupes := parseMarkdownExportTable(abiDoc)
	for _, d := range dupes {
		problems = append(problems, fmt.Sprintf("abi-exports.md lists export %q more than once", d))
	}

	wantSet := make(map[string]bool, len(wantExports))
	for _, e := range wantExports {
		wantSet[e] = true
	}
	docSet := make(map[string]bool, len(docExports))
	for _, e := range docExports {
		docSet[e] = true
	}

	var missing, extra []string
	for _, e := range wantExports {
		if !docSet[e] {
			missing = append(missing, e)
		}
	}
	for _, e := range docExports {
		if !wantSet[e] {
			extra = append(extra, e)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		problems = append(problems, fmt.Sprintf("abi-exports.md missing exports present in exports.txt: %v", missing))
	}
	if len(extra) > 0 {
		problems = append(problems, fmt.Sprintf("abi-exports.md lists exports not in exports.txt: %v", extra))
	}

	// Check status codes parity against internal/ffi/gusset.h.
	wantStatus := parseHeaderStatusCodes(headerSrc)
	if len(wantStatus) == 0 {
		problems = append(problems, "internal/ffi/gusset.h defines no FFI_* status codes")
	}
	docStatus, statusSectionFound := parseMarkdownStatusCodes(abiDoc)
	if !statusSectionFound {
		problems = append(problems, "abi-exports.md missing '## Status codes' section")
	} else {
		var statusNames []string
		for k := range wantStatus {
			statusNames = append(statusNames, k)
		}
		sort.Strings(statusNames)
		for _, name := range statusNames {
			wantVal := wantStatus[name]
			gotVal, ok := docStatus[name]
			if !ok {
				problems = append(problems, fmt.Sprintf("abi-exports.md missing status code %s (%d)", name, wantVal))
			} else if gotVal != wantVal {
				problems = append(problems, fmt.Sprintf("abi-exports.md status code %s = %d, want %d (gusset.h)", name, gotVal, wantVal))
			}
		}
		var extraStatus []string
		for name := range docStatus {
			if _, ok := wantStatus[name]; !ok {
				extraStatus = append(extraStatus, name)
			}
		}
		sort.Strings(extraStatus)
		if len(extraStatus) > 0 {
			problems = append(problems, fmt.Sprintf("abi-exports.md documents status codes not in gusset.h: %v", extraStatus))
		}
	}

	return problems
}

func parseMarkdownExportTable(md string) (exports []string, dupes []string) {
	inSection := false
	seen := map[string]bool{}
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			if inSection {
				break
			}
			if abiExportsHeadingRe.MatchString(trimmed) {
				inSection = true
			}
			continue
		}
		if !inSection {
			continue
		}
		if m := abiTableRowRe.FindStringSubmatch(trimmed); m != nil {
			sym := m[1]
			if seen[sym] {
				dupes = append(dupes, sym)
			} else {
				seen[sym] = true
				exports = append(exports, sym)
			}
		}
	}
	return exports, dupes
}

func parseMarkdownStatusCodes(md string) (map[string]int, bool) {
	inSection := false
	out := map[string]int{}
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			if inSection {
				break
			}
			if strings.HasPrefix(trimmed, "## Status codes") {
				inSection = true
			}
			continue
		}
		if !inSection {
			continue
		}
		for _, m := range abiStatusPairRe.FindAllStringSubmatch(trimmed, -1) {
			v, err := strconv.Atoi(m[2])
			if err == nil {
				out[m[1]] = v
			}
		}
	}
	return out, inSection
}

func TestSpecABIExportsAndStatusCodesMatchSource(t *testing.T) {
	abiDoc, err := os.ReadFile("../../specs/001-in-process-runtime-contract/contracts/abi-exports.md")
	if err != nil {
		t.Fatal(err)
	}
	exportsTxt, err := os.ReadFile("../../internal/ffi/exports.txt")
	if err != nil {
		t.Fatal(err)
	}
	headerSrc, err := os.ReadFile("../../internal/ffi/gusset.h")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range validateABIExportsParity(string(abiDoc), string(exportsTxt), string(headerSrc)) {
		t.Error(p)
	}
}

// --- Isolate service.yaml parity against internal/isolate/ -------------------

type isolateRuntimeConstants struct {
	protocolVersion  int64
	maxInlineInput   int64
	maxRequestFrame  int64
	maxResponseFrame int64
	maxBufferBytes   int64
	envProtocolFD    string
	ops              []string
	errKinds         []string
}

func evalIntExpr(e ast.Expr, env map[string]int64) (int64, error) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.INT {
			return 0, fmt.Errorf("non-int literal %s", x.Value)
		}
		return strconv.ParseInt(x.Value, 0, 64)
	case *ast.ParenExpr:
		return evalIntExpr(x.X, env)
	case *ast.Ident:
		v, ok := env[x.Name]
		if !ok {
			return 0, fmt.Errorf("unknown identifier %q", x.Name)
		}
		return v, nil
	case *ast.SelectorExpr:
		key := fmt.Sprintf("%s.%s", x.X, x.Sel.Name)
		if id, ok := x.X.(*ast.Ident); ok {
			key = id.Name + "." + x.Sel.Name
		}
		v, ok := env[key]
		if !ok {
			return 0, fmt.Errorf("unknown selector %q", key)
		}
		return v, nil
	case *ast.BinaryExpr:
		l, err := evalIntExpr(x.X, env)
		if err != nil {
			return 0, err
		}
		r, err := evalIntExpr(x.Y, env)
		if err != nil {
			return 0, err
		}
		switch x.Op {
		case token.ADD:
			return l + r, nil
		case token.SUB:
			return l - r, nil
		case token.MUL:
			return l * r, nil
		case token.QUO:
			if r == 0 {
				return 0, fmt.Errorf("division by zero")
			}
			return l / r, nil
		case token.SHL:
			return l << uint(r), nil
		case token.SHR:
			return l >> uint(r), nil
		default:
			return 0, fmt.Errorf("unsupported binary op %s", x.Op)
		}
	default:
		return 0, fmt.Errorf("unsupported expression %T", e)
	}
}

func extractGoConsts(src string, intEnv map[string]int64) (ints map[string]int64, strs map[string]string, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil, nil, err
	}
	ints = map[string]int64{}
	strs = map[string]string{}
	env := map[string]int64{}
	for k, v := range intEnv {
		env[k] = v
	}
	for _, decl := range f.Decls {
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
				if lit, ok := val.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if u, err := strconv.Unquote(lit.Value); err == nil {
						strs[name.Name] = u
					}
					continue
				}
				if v, err := evalIntExpr(val, env); err == nil {
					ints[name.Name] = v
					env[name.Name] = v
				}
			}
		}
	}
	return ints, strs, nil
}

func loadIsolateRuntimeConstants(bufferSrc, wireSrc, procSrc string) (isolateRuntimeConstants, error) {
	bufInts, _, err := extractGoConsts(bufferSrc, nil)
	if err != nil {
		return isolateRuntimeConstants{}, fmt.Errorf("parse buffer.go: %w", err)
	}
	maxBuf, ok := bufInts["MaxBufferBytes"]
	if !ok {
		return isolateRuntimeConstants{}, fmt.Errorf("MaxBufferBytes not found in buffer.go")
	}

	wireInts, wireStrs, err := extractGoConsts(wireSrc, map[string]int64{
		"gusset.MaxBufferBytes": maxBuf,
	})
	if err != nil {
		return isolateRuntimeConstants{}, fmt.Errorf("parse wire.go: %w", err)
	}
	_, procStrs, err := extractGoConsts(procSrc, nil)
	if err != nil {
		return isolateRuntimeConstants{}, fmt.Errorf("parse proc.go: %w", err)
	}

	var ops []string
	for k, v := range wireStrs {
		if strings.HasPrefix(k, "op") {
			ops = append(ops, v)
		}
	}
	sort.Strings(ops)

	var kinds []string
	for k, v := range wireStrs {
		if strings.HasPrefix(k, "kind") {
			kinds = append(kinds, v)
		}
	}
	sort.Strings(kinds)

	return isolateRuntimeConstants{
		protocolVersion:  wireInts["protocolVersion"],
		maxInlineInput:   wireInts["maxInlineInput"],
		maxRequestFrame:  wireInts["maxRequestFrame"],
		maxResponseFrame: wireInts["maxResponseFrame"],
		maxBufferBytes:   maxBuf,
		envProtocolFD:    procStrs["EnvProtocolFD"],
		ops:              ops,
		errKinds:         kinds,
	}, nil
}

var (
	yamlRequestFrameRe  = regexp.MustCompile(`(?m)^\s*request_frame_bytes:\s*(\d+)`)
	yamlResponseFrameRe = regexp.MustCompile(`(?m)^\s*response_frame_bytes:\s*"([^"]+)"`)
	yamlInlineInputRe   = regexp.MustCompile(`(?m)^\s*inline_input_bytes:\s*(\d+)`)
	yamlHandshakeVerRe  = regexp.MustCompile(`(?m)^\s*first_frame_from_worker:.*\bversion:\s*(\d+)`)
	yamlEnvRe           = regexp.MustCompile(`(?m)^\s*env:\s*([A-Z0-9_]+)`)
	yamlOpEnumRe        = regexp.MustCompile(`(?m)^\s*op:\s*\{enum:\s*\[([^\]]+)\]`)
	yamlKindEnumRe      = regexp.MustCompile(`(?m)^\s*kind:\s*\{enum:\s*\[([^\]]+)\]`)
)

func parseYAMLInlineList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if len(p) >= 2 && ((p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'')) {
			p = p[1 : len(p)-1]
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// validateIsolateServiceParity compares specs/002-out-of-process-isolation/contracts/service.yaml
// against the runtime constants in internal/isolate/wire.go and internal/isolate/proc.go.
func validateIsolateServiceParity(serviceYAML string, rt isolateRuntimeConstants) []string {
	var problems []string

	// Protocol version
	if m := yamlHandshakeVerRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing handshake.first_frame_from_worker.version")
	} else {
		got, _ := strconv.ParseInt(m[1], 10, 64)
		if got != rt.protocolVersion {
			problems = append(problems, fmt.Sprintf("service.yaml protocol version = %d, want %d (internal/isolate/wire.go)", got, rt.protocolVersion))
		}
	}

	// Request frame bound
	if m := yamlRequestFrameRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing bounds.request_frame_bytes")
	} else {
		got, _ := strconv.ParseInt(m[1], 10, 64)
		if got != rt.maxRequestFrame {
			problems = append(problems, fmt.Sprintf("service.yaml request_frame_bytes = %d, want %d (maxRequestFrame)", got, rt.maxRequestFrame))
		}
	}

	// Response frame bound (expression referencing gusset.MaxBufferBytes)
	if m := yamlResponseFrameRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing bounds.response_frame_bytes")
	} else {
		expr, err := parser.ParseExpr(m[1])
		if err != nil {
			problems = append(problems, fmt.Sprintf("service.yaml response_frame_bytes %q cannot be parsed: %v", m[1], err))
		} else {
			got, err := evalIntExpr(expr, map[string]int64{"gusset.MaxBufferBytes": rt.maxBufferBytes})
			if err != nil {
				problems = append(problems, fmt.Sprintf("service.yaml response_frame_bytes %q cannot be evaluated: %v", m[1], err))
			} else if got != rt.maxResponseFrame {
				problems = append(problems, fmt.Sprintf("service.yaml response_frame_bytes = %d (%q), want %d (maxResponseFrame)", got, m[1], rt.maxResponseFrame))
			}
		}
	}

	// Inline input bound
	if m := yamlInlineInputRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing bounds.inline_input_bytes")
	} else {
		got, _ := strconv.ParseInt(m[1], 10, 64)
		if got != rt.maxInlineInput {
			problems = append(problems, fmt.Sprintf("service.yaml inline_input_bytes = %d, want %d (maxInlineInput)", got, rt.maxInlineInput))
		}
	}

	// Protocol FD env var
	if m := yamlEnvRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing transport.env")
	} else if m[1] != rt.envProtocolFD {
		problems = append(problems, fmt.Sprintf("service.yaml transport.env = %q, want %q (EnvProtocolFD)", m[1], rt.envProtocolFD))
	}

	// Request ops enum
	if m := yamlOpEnumRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing request.op.enum")
	} else {
		gotOps := parseYAMLInlineList(m[1])
		if strings.Join(gotOps, ",") != strings.Join(rt.ops, ",") {
			problems = append(problems, fmt.Sprintf("service.yaml request.op.enum = %v, want %v (wire.go)", gotOps, rt.ops))
		}
	}

	// Response error kind enum
	if m := yamlKindEnumRe.FindStringSubmatch(serviceYAML); m == nil {
		problems = append(problems, "service.yaml missing response.err.kind.enum")
	} else {
		gotKinds := parseYAMLInlineList(m[1])
		if strings.Join(gotKinds, ",") != strings.Join(rt.errKinds, ",") {
			problems = append(problems, fmt.Sprintf("service.yaml response.err.kind.enum = %v, want %v (wire.go)", gotKinds, rt.errKinds))
		}
	}

	return problems
}

func TestSpecIsolateServiceMatchesRuntime(t *testing.T) {
	serviceYAML, err := os.ReadFile("../../specs/002-out-of-process-isolation/contracts/service.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bufferSrc, err := os.ReadFile("../../buffer.go")
	if err != nil {
		t.Fatal(err)
	}
	wireSrc, err := os.ReadFile("../../internal/isolate/wire.go")
	if err != nil {
		t.Fatal(err)
	}
	procSrc, err := os.ReadFile("../../internal/isolate/proc.go")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := loadIsolateRuntimeConstants(string(bufferSrc), string(wireSrc), string(procSrc))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range validateIsolateServiceParity(string(serviceYAML), rt) {
		t.Error(p)
	}
}

// --- Guardrail: internal/formal stays pure Go (zero import "C") --------------

func TestSpecFormalPackageIsPureGo(t *testing.T) {
	entries, err := os.ReadDir("../../internal/formal")
	if err != nil {
		t.Fatalf("missing internal/formal package: %v", err)
	}
	fset := token.NewFileSet()
	goFiles := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		goFiles++
		p := filepath.Join("../../internal/formal", e.Name())
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		for _, imp := range f.Imports {
			if imp.Path.Value == `"C"` {
				t.Errorf("%s imports \"C\"; internal/formal must remain pure Go", p)
			}
		}
	}
	if goFiles == 0 {
		t.Fatal("internal/formal contains no .go files")
	}
}

// --- Planted-drift tests prove every spec validator can fail -----------------

func TestSpecPlantedDriftIsCaught(t *testing.T) {
	t.Run("spec_directory_layers", func(t *testing.T) {
		root := t.TempDir()
		specDir := filepath.Join(root, "001-sample")
		if err := os.MkdirAll(filepath.Join(specDir, "contracts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Specs\n\n- 001-sample\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, f := range requiredSpecLayers {
			if err := os.WriteFile(filepath.Join(specDir, f), []byte("# Heading\n\nbody\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(specDir, "contracts", "api.md"), []byte("# Contract\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := validateSpecDirs(root); len(got) != 0 {
			t.Fatalf("valid fixture failed: %v", got)
		}

		// Plant missing layer file.
		if err := os.Remove(filepath.Join(specDir, "verification.md")); err != nil {
			t.Fatal(err)
		}
		if got := validateSpecDirs(root); len(got) == 0 {
			t.Fatal("missing verification.md was not caught")
		}

		// Plant missing top-level heading.
		if err := os.WriteFile(filepath.Join(specDir, "verification.md"), []byte("no heading here\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := validateSpecDirs(root); len(got) == 0 {
			t.Fatal("missing heading in verification.md was not caught")
		}

		// Restore verification.md, empty contracts/.
		if err := os.WriteFile(filepath.Join(specDir, "verification.md"), []byte("# Verification\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(specDir, "contracts", "api.md")); err != nil {
			t.Fatal(err)
		}
		if got := validateSpecDirs(root); len(got) == 0 {
			t.Fatal("empty contracts/ directory was not caught")
		}
	})

	t.Run("abi_exports_and_status_codes", func(t *testing.T) {
		const exportsTxt = "gusset_a\ngusset_b\n"
		const headerSrc = "#define FFI_OK 0\n#define FFI_ERR 1\n#define FFI_PANIC 2\n"
		const validDoc = "# ABI\n\n## Exports (exactly 2)\n\n| Export | Role |\n| --- | --- |\n| `gusset_a` | A |\n| `gusset_b` | B |\n\n## Status codes\n\n`FFI_OK` 0, `FFI_ERR` 1, `FFI_PANIC` 2.\n"

		if got := validateABIExportsParity(validDoc, exportsTxt, headerSrc); len(got) != 0 {
			t.Fatalf("valid ABI fixture failed: %v", got)
		}

		cases := []struct {
			name string
			doc  string
			exp  string
			hdr  string
		}{
			{"missing_export", strings.Replace(validDoc, "| `gusset_b` | B |\n", "", 1), exportsTxt, headerSrc},
			{"extra_export", strings.Replace(validDoc, "| `gusset_b` | B |\n", "| `gusset_b` | B |\n| `gusset_c` | C |\n", 1), exportsTxt, headerSrc},
			{"renamed_export", strings.Replace(validDoc, "gusset_b", "gusset_z", 1), exportsTxt, headerSrc},
			{"wrong_heading_count", strings.Replace(validDoc, "exactly 2", "exactly 3", 1), exportsTxt, headerSrc},
			{"status_code_value_drift", strings.Replace(validDoc, "`FFI_PANIC` 2", "`FFI_PANIC` 9", 1), exportsTxt, headerSrc},
			{"missing_status_code", strings.Replace(validDoc, ", `FFI_PANIC` 2", "", 1), exportsTxt, headerSrc},
			{"new_export_in_exports_txt", validDoc, exportsTxt + "gusset_c\n", headerSrc},
		}
		for _, tc := range cases {
			if got := validateABIExportsParity(tc.doc, tc.exp, tc.hdr); len(got) == 0 {
				t.Errorf("planted ABI drift %q was not caught", tc.name)
			}
		}
	})

	t.Run("isolate_service_yaml", func(t *testing.T) {
		rt := isolateRuntimeConstants{
			protocolVersion:  1,
			maxInlineInput:   4096,
			maxRequestFrame:  65536,
			maxResponseFrame: (1<<30)/3*4 + 65536,
			maxBufferBytes:   1 << 30,
			envProtocolFD:    "GUSSET_ISOLATE_PROTOCOL_FD",
			ops:              []string{"cancel", "hello", "submit"},
			errKinds:         []string{"", "canceled", "closed", "deadline", "other", "shutdown"},
		}
		const validYAML = `transport:
  env: GUSSET_ISOLATE_PROTOCOL_FD
bounds:
  request_frame_bytes: 65536
  response_frame_bytes: "gusset.MaxBufferBytes/3*4 + 65536"
  inline_input_bytes: 4096
handshake:
  first_frame_from_worker: {op: hello, version: 1, pool_size: "n"}
request:
  op: {enum: [hello, submit, cancel]}
response:
  err:
    kind: {enum: ["", closed, shutdown, deadline, canceled, other]}
`
		if got := validateIsolateServiceParity(validYAML, rt); len(got) != 0 {
			t.Fatalf("valid service.yaml fixture failed: %v", got)
		}

		cases := []struct {
			name string
			yaml string
		}{
			{"protocol_version_drift", strings.Replace(validYAML, "version: 1", "version: 2", 1)},
			{"request_frame_drift", strings.Replace(validYAML, "request_frame_bytes: 65536", "request_frame_bytes: 32768", 1)},
			{"response_frame_drift", strings.Replace(validYAML, "+ 65536", "+ 4096", 1)},
			{"inline_input_drift", strings.Replace(validYAML, "inline_input_bytes: 4096", "inline_input_bytes: 8192", 1)},
			{"env_var_drift", strings.Replace(validYAML, "GUSSET_ISOLATE_PROTOCOL_FD", "GUSSET_WRONG_FD", 1)},
			{"op_enum_drift", strings.Replace(validYAML, "[hello, submit, cancel]", "[hello, submit]", 1)},
			{"kind_enum_drift", strings.Replace(validYAML, "other]", "other, extra]", 1)},
		}
		for _, tc := range cases {
			if got := validateIsolateServiceParity(tc.yaml, rt); len(got) == 0 {
				t.Errorf("planted service.yaml drift %q was not caught", tc.name)
			}
		}
	})
}
