package main

import (
	"fmt"
	"strings"
	"unicode"
)

// deterministicOpcode computes the FNV-1a 32-bit nonzero opcode matching
// crates/gusset-macros/src/lib.rs::deterministic_opcode.
func deterministicOpcode(modName, methodName string) uint32 {
	var hash uint32 = 0x811c9dc5
	key := modName + "::" + methodName
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 0x01000193
	}
	if hash == 0 {
		return 1
	}
	return hash
}

type typeKind int

const (
	typeUnit typeKind = iota
	typePrim
	typeString
	typeBytes
	typeVec
	typeOption
	typeResult
	typeNamed
)

type typeExpr struct {
	kind  typeKind
	name  string    // prim or named type
	elem  *typeExpr // Vec/Option/Result Ok
	errTy *typeExpr // Result Err
}

type fieldDef struct {
	name string
	ty   typeExpr
}

type structDef struct {
	name   string
	fields []fieldDef
}

type variantKind int

const (
	variantUnit variantKind = iota
	variantTuple
	variantStruct
)

type variantDef struct {
	name   string
	kind   variantKind
	tuple  []typeExpr
	fields []fieldDef
}

type enumDef struct {
	name     string
	variants []variantDef
	isError  bool
}

func (e enumDef) isUnitOnly() bool {
	for _, v := range e.variants {
		if v.kind != variantUnit {
			return false
		}
	}
	return true
}

type methodDef struct {
	name     string
	opcode   uint32
	takesCtx bool
	params   []fieldDef
	ret      typeExpr
}

type serviceDef struct {
	modName  string
	initName string
	structs  []structDef
	enums    []enumDef
	methods  []methodDef
}

type token struct {
	kind string // "ident", "punct", "string", "number"
	text string
}

func lexRust(src string) []token {
	var toks []token
	n := len(src)
	i := 0
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		// Line comment
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment (nested)
		if c == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		// String literal
		if c == '"' {
			start := i
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '"' {
					i++
					break
				}
				i++
			}
			toks = append(toks, token{kind: "string", text: src[start:i]})
			continue
		}
		// Raw string r#"..."#
		if c == 'r' && i+1 < n && (src[i+1] == '#' || src[i+1] == '"') {
			start := i
			i++
			hashes := 0
			for i < n && src[i] == '#' {
				hashes++
				i++
			}
			if i < n && src[i] == '"' {
				i++
				for i < n {
					if src[i] == '"' {
						j := i + 1
						h := 0
						for j < n && h < hashes && src[j] == '#' {
							h++
							j++
						}
						if h == hashes {
							i = j
							break
						}
					}
					i++
				}
				toks = append(toks, token{kind: "string", text: src[start:i]})
				continue
			}
			i = start
		}
		// Char literal or lifetime
		if c == '\'' {
			if i+2 < n && src[i+1] == '\\' {
				i += 3
				for i < n && src[i] != '\'' {
					i++
				}
				if i < n {
					i++
				}
				toks = append(toks, token{kind: "string", text: "'?'"})
				continue
			}
			if i+2 < n && src[i+2] == '\'' {
				toks = append(toks, token{kind: "string", text: src[i : i+3]})
				i += 3
				continue
			}
			// Lifetime
			i++
			for i < n && (unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i])) || src[i] == '_') {
				i++
			}
			continue
		}
		// Identifier
		if unicode.IsLetter(rune(c)) || c == '_' {
			start := i
			for i < n && (unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i])) || src[i] == '_') {
				i++
			}
			toks = append(toks, token{kind: "ident", text: src[start:i]})
			continue
		}
		// Number
		if unicode.IsDigit(rune(c)) {
			start := i
			for i < n && (unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i])) || src[i] == '_' || src[i] == '.') {
				i++
			}
			toks = append(toks, token{kind: "number", text: src[start:i]})
			continue
		}
		// Two-char punct
		if i+1 < n {
			two := src[i : i+2]
			if two == "::" || two == "->" {
				toks = append(toks, token{kind: "punct", text: two})
				i += 2
				continue
			}
		}
		toks = append(toks, token{kind: "punct", text: src[i : i+1]})
		i++
	}
	return toks
}

type parser struct {
	toks []token
	pos  int
}

func (p *parser) peek() token {
	if p.pos >= len(p.toks) {
		return token{}
	}
	return p.toks[p.pos]
}

func (p *parser) next() token {
	if p.pos >= len(p.toks) {
		return token{}
	}
	t := p.toks[p.pos]
	p.pos++
	return t
}

func (p *parser) skipBalanced(open, close string) error {
	if p.peek().text != open {
		return fmt.Errorf("expected %q, found %q", open, p.peek().text)
	}
	p.next()
	depth := 1
	for p.pos < len(p.toks) && depth > 0 {
		t := p.next()
		if t.text == open {
			depth++
		} else if t.text == close {
			depth--
		}
	}
	if depth != 0 {
		return fmt.Errorf("unbalanced %q", open)
	}
	return nil
}

func parseService(src string) (*serviceDef, error) {
	p := &parser{toks: lexRust(src)}

	// Scan for #[...service...] attribute before `mod <name> {`
	var initOverride string
	foundService := false
	for p.pos < len(p.toks) {
		if p.peek().text == "#" && p.pos+1 < len(p.toks) && p.toks[p.pos+1].text == "[" {
			p.next() // #
			p.next() // [
			var attrToks []token
			depth := 1
			for p.pos < len(p.toks) && depth > 0 {
				t := p.next()
				if t.text == "[" {
					depth++
				} else if t.text == "]" {
					depth--
					if depth == 0 {
						break
					}
				}
				attrToks = append(attrToks, t)
			}
			if isServiceAttr(attrToks) {
				foundService = true
				initOverride = extractInitOverride(attrToks)
				break
			}
			continue
		}
		p.next()
	}
	if !foundService {
		return nil, fmt.Errorf("no #[gusset::service] module found")
	}

	// Skip any additional attributes or `pub` before `mod`
	for p.pos < len(p.toks) {
		if p.peek().text == "#" {
			p.next()
			if err := p.skipBalanced("[", "]"); err != nil {
				return nil, err
			}
			continue
		}
		if p.peek().text == "pub" {
			p.next()
			if p.peek().text == "(" {
				if err := p.skipBalanced("(", ")"); err != nil {
					return nil, err
				}
			}
			continue
		}
		break
	}

	if p.next().text != "mod" {
		return nil, fmt.Errorf("expected `mod` after #[gusset::service]")
	}
	modTok := p.next()
	if modTok.kind != "ident" {
		return nil, fmt.Errorf("expected module name, found %q", modTok.text)
	}
	if p.next().text != "{" {
		return nil, fmt.Errorf("expected `{` opening module %s", modTok.text)
	}

	svc := &serviceDef{
		modName:  modTok.text,
		initName: initOverride,
	}
	if svc.initName == "" {
		svc.initName = "gusset_init_" + svc.modName
	}

	// Parse module body until matching `}`
	for p.pos < len(p.toks) && p.peek().text != "}" {
		for p.peek().text == "#" {
			p.next()
			if err := p.skipBalanced("[", "]"); err != nil {
				return nil, err
			}
		}
		if p.peek().text == "}" {
			break
		}

		isPub := false
		if p.peek().text == "pub" {
			p.next()
			if p.peek().text == "(" {
				if err := p.skipBalanced("(", ")"); err != nil {
					return nil, err
				}
			} else {
				isPub = true
			}
		}

		kw := p.peek().text
		switch {
		case isPub && kw == "struct":
			p.next()
			st, err := p.parseStruct()
			if err != nil {
				return nil, err
			}
			svc.structs = append(svc.structs, st)
		case isPub && kw == "enum":
			p.next()
			en, err := p.parseEnum()
			if err != nil {
				return nil, err
			}
			svc.enums = append(svc.enums, en)
		case isPub && kw == "fn":
			p.next()
			m, err := p.parseMethod(svc.modName)
			if err != nil {
				return nil, err
			}
			svc.methods = append(svc.methods, m)
		default:
			if err := p.skipItem(); err != nil {
				return nil, err
			}
		}
	}

	if len(svc.methods) == 0 {
		return nil, fmt.Errorf("service module %q has no pub fn methods", svc.modName)
	}

	// Mark enums used as Result Err types (or named *Error) as Go errors.
	errNames := map[string]bool{}
	for _, m := range svc.methods {
		if m.ret.kind == typeResult && m.ret.errTy != nil && m.ret.errTy.kind == typeNamed {
			errNames[m.ret.errTy.name] = true
		}
	}
	for i := range svc.enums {
		if errNames[svc.enums[i].name] || strings.HasSuffix(svc.enums[i].name, "Error") {
			svc.enums[i].isError = true
		}
	}

	return svc, nil
}

func isServiceAttr(toks []token) bool {
	for i, t := range toks {
		if t.kind == "ident" && t.text == "service" {
			if i == 0 || toks[i-1].text == "::" {
				return true
			}
		}
	}
	return false
}

func extractInitOverride(toks []token) string {
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].text == "init" && toks[i+1].text == "=" {
			return toks[i+2].text
		}
	}
	return ""
}

func (p *parser) skipItem() error {
	for p.pos < len(p.toks) {
		t := p.peek()
		if t.text == ";" {
			p.next()
			return nil
		}
		if t.text == "{" {
			return p.skipBalanced("{", "}")
		}
		if t.text == "}" {
			return nil
		}
		p.next()
	}
	return nil
}

func (p *parser) parseStruct() (structDef, error) {
	name := p.next()
	if name.kind != "ident" {
		return structDef{}, fmt.Errorf("expected struct name, found %q", name.text)
	}
	if p.next().text != "{" {
		return structDef{}, fmt.Errorf("expected `{` for struct %s", name.text)
	}
	fields, err := p.parseNamedFields()
	if err != nil {
		return structDef{}, err
	}
	return structDef{name: name.text, fields: fields}, nil
}

func (p *parser) parseNamedFields() ([]fieldDef, error) {
	var fields []fieldDef
	for p.pos < len(p.toks) && p.peek().text != "}" {
		for p.peek().text == "#" {
			p.next()
			if err := p.skipBalanced("[", "]"); err != nil {
				return nil, err
			}
		}
		if p.peek().text == "}" {
			break
		}
		if p.peek().text == "pub" {
			p.next()
			if p.peek().text == "(" {
				if err := p.skipBalanced("(", ")"); err != nil {
					return nil, err
				}
			}
		}
		fname := p.next()
		if fname.kind != "ident" {
			return nil, fmt.Errorf("expected field name, found %q", fname.text)
		}
		if p.next().text != ":" {
			return nil, fmt.Errorf("expected `:` after field %s", fname.text)
		}
		ty, err := p.parseType()
		if err != nil {
			return nil, err
		}
		fields = append(fields, fieldDef{name: fname.text, ty: ty})
		if p.peek().text == "," {
			p.next()
		}
	}
	if p.next().text != "}" {
		return nil, fmt.Errorf("expected `}` closing fields")
	}
	return fields, nil
}

func (p *parser) parseEnum() (enumDef, error) {
	name := p.next()
	if name.kind != "ident" {
		return enumDef{}, fmt.Errorf("expected enum name, found %q", name.text)
	}
	if p.next().text != "{" {
		return enumDef{}, fmt.Errorf("expected `{` for enum %s", name.text)
	}
	var variants []variantDef
	for p.pos < len(p.toks) && p.peek().text != "}" {
		for p.peek().text == "#" {
			p.next()
			if err := p.skipBalanced("[", "]"); err != nil {
				return enumDef{}, err
			}
		}
		if p.peek().text == "}" {
			break
		}
		vname := p.next()
		if vname.kind != "ident" {
			return enumDef{}, fmt.Errorf("expected variant name in enum %s, found %q", name.text, vname.text)
		}
		vd := variantDef{name: vname.text, kind: variantUnit}
		switch p.peek().text {
		case "(":
			p.next()
			vd.kind = variantTuple
			for p.pos < len(p.toks) && p.peek().text != ")" {
				ty, err := p.parseType()
				if err != nil {
					return enumDef{}, err
				}
				vd.tuple = append(vd.tuple, ty)
				if p.peek().text == "," {
					p.next()
				}
			}
			if p.next().text != ")" {
				return enumDef{}, fmt.Errorf("expected `)` closing tuple variant %s::%s", name.text, vname.text)
			}
		case "{":
			p.next()
			vd.kind = variantStruct
			fields, err := p.parseNamedFields()
			if err != nil {
				return enumDef{}, err
			}
			vd.fields = fields
		}
		variants = append(variants, vd)
		// Skip optional `= expr` and `,`
		for p.pos < len(p.toks) && p.peek().text != "}" {
			t := p.next()
			if t.text == "," {
				break
			}
		}
	}
	if p.next().text != "}" {
		return enumDef{}, fmt.Errorf("expected `}` closing enum %s", name.text)
	}
	return enumDef{name: name.text, variants: variants}, nil
}

func (p *parser) parseMethod(modName string) (methodDef, error) {
	name := p.next()
	if name.kind != "ident" {
		return methodDef{}, fmt.Errorf("expected fn name, found %q", name.text)
	}
	if p.next().text != "(" {
		return methodDef{}, fmt.Errorf("expected `(` for fn %s", name.text)
	}

	m := methodDef{
		name:   name.text,
		opcode: deterministicOpcode(modName, name.text),
		ret:    typeExpr{kind: typeUnit},
	}

	first := true
	for p.pos < len(p.toks) && p.peek().text != ")" {
		pname := p.next()
		if pname.text == "mut" {
			pname = p.next()
		}
		if pname.kind != "ident" {
			return methodDef{}, fmt.Errorf("expected param name in fn %s, found %q", name.text, pname.text)
		}
		if p.next().text != ":" {
			return methodDef{}, fmt.Errorf("expected `:` after param %s in fn %s", pname.text, name.text)
		}

		if first && p.peek().text == "&" {
			// Check if `&...JobContext`
			save := p.pos
			p.next() // &
			lastIdent := ""
			for p.pos < len(p.toks) && p.peek().text != "," && p.peek().text != ")" {
				t := p.next()
				if t.kind == "ident" {
					lastIdent = t.text
				}
			}
			if lastIdent == "JobContext" {
				m.takesCtx = true
				if p.peek().text == "," {
					p.next()
				}
				first = false
				continue
			}
			p.pos = save
		}
		first = false

		ty, err := p.parseType()
		if err != nil {
			return methodDef{}, err
		}
		m.params = append(m.params, fieldDef{name: pname.text, ty: ty})
		if p.peek().text == "," {
			p.next()
		}
	}
	if p.next().text != ")" {
		return methodDef{}, fmt.Errorf("expected `)` closing params of fn %s", name.text)
	}

	if p.peek().text == "->" {
		p.next()
		ret, err := p.parseType()
		if err != nil {
			return methodDef{}, err
		}
		m.ret = ret
	}

	if err := p.skipBalanced("{", "}"); err != nil {
		return methodDef{}, err
	}
	return m, nil
}

func (p *parser) parseType() (typeExpr, error) {
	if p.peek().text == "(" && p.pos+1 < len(p.toks) && p.toks[p.pos+1].text == ")" {
		p.next()
		p.next()
		return typeExpr{kind: typeUnit}, nil
	}
	tok := p.next()
	if tok.kind != "ident" {
		return typeExpr{}, fmt.Errorf("expected type name, found %q", tok.text)
	}
	name := tok.text
	for p.peek().text == "::" {
		p.next()
		seg := p.next()
		name = seg.text
	}

	if p.peek().text == "<" {
		p.next()
		switch name {
		case "Vec":
			elem, err := p.parseType()
			if err != nil {
				return typeExpr{}, err
			}
			if p.next().text != ">" {
				return typeExpr{}, fmt.Errorf("expected `>` after Vec<T>")
			}
			if elem.kind == typePrim && elem.name == "u8" {
				return typeExpr{kind: typeBytes}, nil
			}
			return typeExpr{kind: typeVec, elem: &elem}, nil
		case "Option":
			elem, err := p.parseType()
			if err != nil {
				return typeExpr{}, err
			}
			if p.next().text != ">" {
				return typeExpr{}, fmt.Errorf("expected `>` after Option<T>")
			}
			return typeExpr{kind: typeOption, elem: &elem}, nil
		case "Result":
			okTy, err := p.parseType()
			if err != nil {
				return typeExpr{}, err
			}
			if p.next().text != "," {
				return typeExpr{}, fmt.Errorf("expected `,` in Result<T, E>")
			}
			errTy, err := p.parseType()
			if err != nil {
				return typeExpr{}, err
			}
			if p.next().text != ">" {
				return typeExpr{}, fmt.Errorf("expected `>` after Result<T, E>")
			}
			return typeExpr{kind: typeResult, elem: &okTy, errTy: &errTy}, nil
		default:
			return typeExpr{}, fmt.Errorf("unsupported generic type %s", name)
		}
	}

	switch name {
	case "bool", "u8", "i8", "u16", "i16", "u32", "i32", "u64", "i64", "f32", "f64":
		return typeExpr{kind: typePrim, name: name}, nil
	case "String":
		return typeExpr{kind: typeString}, nil
	default:
		return typeExpr{kind: typeNamed, name: name}, nil
	}
}
