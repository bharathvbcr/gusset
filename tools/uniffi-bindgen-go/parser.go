package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ComponentMetadata is the parsed UniFFI component IR extracted from Rust
// #[uniffi::export] and #[derive(uniffi::*)] annotations.
type ComponentMetadata struct {
	Namespace          string
	InitSymbol         string
	Opcode             uint32
	Enums              []EnumDef
	Errors             []ErrorDef
	Records            []RecordDef
	CallbackInterfaces []CallbackInterfaceDef
	Functions          []FunctionDef
}

// EnumDef represents a #[derive(uniffi::Enum)] string enum.
type EnumDef struct {
	Name        string
	Variants    []string
	CatchAllVar string
}

// ErrorDef represents a #[derive(uniffi::Error)] error code enum.
type ErrorDef struct {
	Name       string
	CodePrefix string
	Variants   []ErrorVariant
}

// ErrorVariant is one error code variant with its explicit numeric wire value.
type ErrorVariant struct {
	Name  string
	Value int32
}

// RecordDef represents a #[derive(uniffi::Record)] struct.
type RecordDef struct {
	Name   string
	Fields []FieldDef
}

// FieldDef is a typed struct field or function parameter.
type FieldDef struct {
	Name     string
	RustType string
}

// CallbackInterfaceDef represents a #[uniffi::export(callback_interface)] trait.
type CallbackInterfaceDef struct {
	Name    string
	IfaceID uint32
	Methods []CallbackMethodDef
}

// CallbackMethodDef is one method on a callback interface.
type CallbackMethodDef struct {
	Name       string
	MethodID   uint32
	Params     []FieldDef
	ReturnType string
	Fallible   bool
}

// FunctionDef represents a #[uniffi::export] function.
type FunctionDef struct {
	Name           string
	FnID           uint8
	Mode           string // "direct", "streaming", "framed"
	HasCtx         bool
	DurationMillis bool
	Params         []FieldDef
	ReturnType     string
	ErrorType      string // "" if infallible, "String" for generic string error, or named error type
	CallbackParam  string // parameter name of callback interface if any
	CallbackType   string // callback interface name if any
}

var (
	reAttr       = regexp.MustCompile(`^#\[(.*)\]$`)
	rePubStruct  = regexp.MustCompile(`^pub\s+struct\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	rePubEnum    = regexp.MustCompile(`^pub\s+enum\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	rePubTrait   = regexp.MustCompile(`^pub\s+trait\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	rePubFn      = regexp.MustCompile(`^pub\s+fn\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)\s*(?:->\s*(.+?))?\s*\{`)
	reTraitFn    = regexp.MustCompile(`^fn\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)\s*(?:->\s*(.+?))?\s*;`)
	reField      = regexp.MustCompile(`^(?:pub\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*:\s*([^,}]+?)\s*,?$`)
	reEnumVal    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:\s*=\s*(-?\d+))?\s*,?$`)
	reEnumTuple  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*String\s*\)\s*,?$`)
	reReturnsArg = regexp.MustCompile(`returns\s*=\s*"([^"]+)"`)
)

func parseRustSource(src, namespace, initSymbol string) (*ComponentMetadata, error) {
	meta := &ComponentMetadata{
		Namespace:  namespace,
		InitSymbol: initSymbol,
		Opcode:     componentOpcode(namespace),
	}

	lines := strings.Split(src, "\n")
	var pendingAttrs []string
	var nextFnID uint8 = 1

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(stripLineComment(lines[i]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#[") {
			pendingAttrs = append(pendingAttrs, line)
			continue
		}

		// Handle multi-line function signatures up to '{'
		if hasExportAttr(pendingAttrs) && strings.HasPrefix(line, "pub fn ") && !strings.Contains(line, "{") {
			for i+1 < len(lines) && !strings.Contains(line, "{") {
				i++
				line += " " + strings.TrimSpace(stripLineComment(lines[i]))
			}
		}

		switch {
		case hasDerive(pendingAttrs, "uniffi::Enum") && rePubEnum.MatchString(line):
			name := rePubEnum.FindStringSubmatch(line)[1]
			body, endIdx := collectBraceBlock(lines, i)
			i = endIdx
			variants, catchAll, err := parseSimpleEnumVariants(body)
			if err != nil {
				return nil, fmt.Errorf("enum %s: %w", name, err)
			}
			meta.Enums = append(meta.Enums, EnumDef{Name: name, Variants: variants, CatchAllVar: catchAll})

		case hasDerive(pendingAttrs, "uniffi::Error") && rePubEnum.MatchString(line):
			name := rePubEnum.FindStringSubmatch(line)[1]
			body, endIdx := collectBraceBlock(lines, i)
			i = endIdx
			variants, err := parseErrorVariants(body)
			if err != nil {
				return nil, fmt.Errorf("error enum %s: %w", name, err)
			}
			meta.Errors = append(meta.Errors, ErrorDef{
				Name:       name,
				CodePrefix: strings.TrimSuffix(name, "Code"),
				Variants:   variants,
			})

		case hasDerive(pendingAttrs, "uniffi::Record") && rePubStruct.MatchString(line):
			name := rePubStruct.FindStringSubmatch(line)[1]
			body, endIdx := collectBraceBlock(lines, i)
			i = endIdx
			fields, err := parseStructFields(body)
			if err != nil {
				return nil, fmt.Errorf("record %s: %w", name, err)
			}
			meta.Records = append(meta.Records, RecordDef{Name: name, Fields: fields})

		case hasExportKind(pendingAttrs, "callback_interface") && rePubTrait.MatchString(line):
			name := rePubTrait.FindStringSubmatch(line)[1]
			body, endIdx := collectBraceBlock(lines, i)
			i = endIdx
			methods, err := parseTraitMethods(body)
			if err != nil {
				return nil, fmt.Errorf("callback_interface %s: %w", name, err)
			}
			meta.CallbackInterfaces = append(meta.CallbackInterfaces, CallbackInterfaceDef{
				Name:    name,
				IfaceID: componentOpcode(namespace + "::" + name),
				Methods: methods,
			})

		case hasExportAttr(pendingAttrs) && rePubFn.MatchString(line):
			m := rePubFn.FindStringSubmatch(line)
			fnName := m[1]
			rawParams := strings.TrimSpace(m[2])
			rawRet := strings.TrimSpace(m[3])

			fn := FunctionDef{
				Name: fnName,
				FnID: nextFnID,
				Mode: "direct",
			}
			nextFnID++

			if hasExportKind(pendingAttrs, "streaming") {
				fn.Mode = "streaming"
			} else if hasExportKind(pendingAttrs, "framed") {
				fn.Mode = "framed"
			}
			if hasExportKind(pendingAttrs, "duration_millis") {
				fn.DurationMillis = true
			}

			if rawParams != "" {
				for _, part := range splitTopLevel(rawParams, ',') {
					part = strings.TrimSpace(part)
					if part == "" {
						continue
					}
					fm := reField.FindStringSubmatch(part)
					if fm == nil {
						return nil, fmt.Errorf("fn %s: malformed param %q", fnName, part)
					}
					pName := fm[1]
					pType := strings.TrimSpace(fm[2])
					if pType == "&JobContext" || pType == "&gusset_core::JobContext" {
						fn.HasCtx = true
						continue
					}
					fn.Params = append(fn.Params, FieldDef{Name: pName, RustType: pType})
				}
			}

			if rawRet != "" {
				if okType, errType, isRes := splitResultType(rawRet); isRes {
					fn.ReturnType = okType
					fn.ErrorType = errType
				} else {
					fn.ReturnType = rawRet
				}
			}
			if retOverride := extractReturnsAttr(pendingAttrs); retOverride != "" {
				fn.ReturnType = retOverride
			} else if fn.Mode == "framed" && fn.ReturnType == "TurnOutput" {
				fn.ReturnType = "Vec<u8>"
			}
			meta.Functions = append(meta.Functions, fn)
		}
		pendingAttrs = nil
	}

	// Resolve callback interface parameters on functions.
	cbSet := map[string]bool{}
	for _, cb := range meta.CallbackInterfaces {
		cbSet[cb.Name] = true
	}
	for idx := range meta.Functions {
		fn := &meta.Functions[idx]
		var kept []FieldDef
		for _, p := range fn.Params {
			cleanType := strings.TrimPrefix(strings.TrimPrefix(p.RustType, "&dyn "), "Box<dyn ")
			cleanType = strings.TrimSuffix(cleanType, ">")
			if cbSet[cleanType] {
				fn.CallbackParam = p.Name
				fn.CallbackType = cleanType
				if fn.Mode == "direct" {
					fn.Mode = "framed"
				}
				continue
			}
			kept = append(kept, p)
		}
		fn.Params = kept
	}

	return meta, nil
}

func stripLineComment(line string) string {
	if idx := strings.Index(line, "//"); idx >= 0 {
		return line[:idx]
	}
	return line
}

func hasDerive(attrs []string, name string) bool {
	for _, a := range attrs {
		if strings.Contains(a, "derive(") && strings.Contains(a, name) {
			return true
		}
	}
	return false
}

func hasExportAttr(attrs []string) bool {
	for _, a := range attrs {
		if strings.HasPrefix(a, "#[uniffi::export") {
			return true
		}
	}
	return false
}

func hasExportKind(attrs []string, kind string) bool {
	for _, a := range attrs {
		if strings.HasPrefix(a, "#[uniffi::export(") && strings.Contains(a, kind) {
			return true
		}
	}
	return false
}

func extractReturnsAttr(attrs []string) string {
	for _, a := range attrs {
		if strings.HasPrefix(a, "#[uniffi::export(") {
			if m := reReturnsArg.FindStringSubmatch(a); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

func collectBraceBlock(lines []string, startIdx int) ([]string, int) {
	depth := 0
	var body []string
	started := false
	for i := startIdx; i < len(lines); i++ {
		raw := stripLineComment(lines[i])
		if i == startIdx {
			openIdx := strings.Index(raw, "{")
			closeIdx := strings.LastIndex(raw, "}")
			if openIdx >= 0 && closeIdx > openIdx {
				inner := strings.TrimSpace(raw[openIdx+1 : closeIdx])
				if inner != "" {
					body = append(body, inner)
				}
				return body, i
			}
		}
		for _, ch := range raw {
			if ch == '{' {
				depth++
				started = true
			} else if ch == '}' {
				depth--
			}
		}
		if i > startIdx && depth > 0 {
			body = append(body, strings.TrimSpace(raw))
		}
		if started && depth == 0 {
			return body, i
		}
	}
	return body, len(lines) - 1
}

func parseSimpleEnumVariants(body []string) ([]string, string, error) {
	var out []string
	var catchAll string
	for _, line := range body {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#[") {
			continue
		}
		for _, part := range splitTopLevel(line, ',') {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if tm := reEnumTuple.FindStringSubmatch(part); tm != nil {
				catchAll = tm[1]
				continue
			}
			m := reEnumVal.FindStringSubmatch(part)
			if m == nil {
				return nil, "", fmt.Errorf("unexpected enum variant %q", part)
			}
			out = append(out, m[1])
		}
	}
	return out, catchAll, nil
}

func parseErrorVariants(body []string) ([]ErrorVariant, error) {
	var out []ErrorVariant
	var nextVal int32 = 1
	for _, line := range body {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#[") {
			continue
		}
		for _, part := range splitTopLevel(line, ',') {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			m := reEnumVal.FindStringSubmatch(part)
			if m == nil {
				return nil, fmt.Errorf("unexpected error variant %q", part)
			}
			val := nextVal
			if m[2] != "" {
				parsed, err := strconv.ParseInt(m[2], 10, 32)
				if err != nil {
					return nil, fmt.Errorf("variant %s: %w", m[1], err)
				}
				val = int32(parsed)
			}
			nextVal = val + 1
			out = append(out, ErrorVariant{Name: m[1], Value: val})
		}
	}
	return out, nil
}

func parseStructFields(body []string) ([]FieldDef, error) {
	var out []FieldDef
	for _, line := range body {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#[") {
			continue
		}
		for _, part := range splitTopLevel(line, ',') {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			m := reField.FindStringSubmatch(part)
			if m == nil {
				return nil, fmt.Errorf("unexpected struct field %q", part)
			}
			out = append(out, FieldDef{Name: m[1], RustType: strings.TrimSpace(m[2])})
		}
	}
	return out, nil
}

func parseTraitMethods(body []string) ([]CallbackMethodDef, error) {
	var out []CallbackMethodDef
	var methodID uint32 = 1
	for _, line := range body {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#[") {
			continue
		}
		m := reTraitFn.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("unexpected trait method %q", line)
		}
		var params []FieldDef
		for _, part := range splitTopLevel(m[2], ',') {
			part = strings.TrimSpace(part)
			if part == "" || part == "&self" || part == "&mut self" || part == "self" {
				continue
			}
			fm := reField.FindStringSubmatch(part)
			if fm == nil {
				return nil, fmt.Errorf("trait method %s: malformed param %q", m[1], part)
			}
			params = append(params, FieldDef{Name: fm[1], RustType: strings.TrimSpace(fm[2])})
		}
		retType := strings.TrimSpace(m[3])
		fallible := false
		if okT, _, isRes := splitResultType(retType); isRes {
			retType = okT
			fallible = true
		}
		out = append(out, CallbackMethodDef{
			Name:       m[1],
			MethodID:   methodID,
			Params:     params,
			ReturnType: retType,
			Fallible:   fallible,
		})
		methodID++
	}
	return out, nil
}

func splitResultType(s string) (okType, errType string, isResult bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "Result<") || !strings.HasSuffix(s, ">") {
		return "", "", false
	}
	inner := s[len("Result<") : len(s)-1]
	parts := splitTopLevel(inner, ',')
	if len(parts) != 2 {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

func splitTopLevel(s string, sep rune) []string {
	var out []string
	depth := 0
	start := 0
	for i, r := range s {
		switch r {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			depth--
		case sep:
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func snakeToPascal(s string) string {
	parts := strings.Split(s, "_")
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		if len(p) > 1 {
			b.WriteString(p[1:])
		}
	}
	return b.String()
}

func snakeToCamel(s string) string {
	p := snakeToPascal(s)
	if p == "" {
		return ""
	}
	return strings.ToLower(p[:1]) + p[1:]
}
