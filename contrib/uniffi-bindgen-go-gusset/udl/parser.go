// Package udl parses UniFFI Interface Definition Language (UDL) schemas into
// an intermediate representation for the Gusset Go binding generator.
package udl

import (
	"fmt"
	"strings"
	"unicode"
)

// Schema is the parsed representation of a UniFFI UDL file.
type Schema struct {
	Namespace    string
	Functions    []Function
	Enums        []Enum
	Dictionaries []Dictionary
}

// Function represents a UniFFI namespace or interface method.
type Function struct {
	Opcode        uint8
	Name          string
	ReturnType    string // "void" or type name
	Params        []Param
	Throws        string // error enum name, or ""
	GussetContext bool
}

// Param represents a single function parameter.
type Param struct {
	Name           string
	Type           string
	DurationMillis bool
}

// Enum represents a UniFFI enum or [Error] enum.
type Enum struct {
	Name     string
	IsError  bool
	Variants []string
}

// Dictionary represents a UniFFI dictionary (record/struct).
type Dictionary struct {
	Name   string
	Fields []Field
}

// Field represents a field inside a UniFFI dictionary.
type Field struct {
	Name string
	Type string
}

// Parse parses a UniFFI UDL source string into a Schema.
func Parse(src string) (*Schema, error) {
	p := &parser{tokens: tokenize(src)}
	return p.parseSchema()
}

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokIdent
	tokString
	tokSymbol
)

type token struct {
	kind tokenKind
	val  string
	line int
}

func tokenize(src string) []token {
	var out []token
	line := 1
	i := 0
	for i < len(src) {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		// Line comment //
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			}
			continue
		}
		// String literal
		if c == '"' {
			i++
			start := i
			for i < len(src) && src[i] != '"' {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				i++
			}
			out = append(out, token{kind: tokString, val: src[start:i], line: line})
			if i < len(src) {
				i++
			}
			continue
		}
		// Identifier
		if isIdentStart(c) {
			start := i
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			out = append(out, token{kind: tokIdent, val: src[start:i], line: line})
			continue
		}
		// Single-char symbol
		out = append(out, token{kind: tokSymbol, val: string(c), line: line})
		i++
	}
	out = append(out, token{kind: tokEOF, line: line})
	return out
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

type parser struct {
	tokens []token
	pos    int
}

func (p *parser) peek() token {
	if p.pos >= len(p.tokens) {
		return token{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *parser) next() token {
	t := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return t
}

func (p *parser) expectSymbol(sym string) error {
	t := p.next()
	if t.kind != tokSymbol || t.val != sym {
		return fmt.Errorf("line %d: expected %q, got %q", t.line, sym, t.val)
	}
	return nil
}

func (p *parser) expectIdent() (string, error) {
	t := p.next()
	if t.kind != tokIdent {
		return "", fmt.Errorf("line %d: expected identifier, got %q", t.line, t.val)
	}
	return t.val, nil
}

func (p *parser) parseAttributes() (map[string]string, error) {
	attrs := make(map[string]string)
	for p.peek().kind == tokSymbol && p.peek().val == "[" {
		p.next() // consume '['
		for {
			name, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			val := "true"
			if p.peek().kind == tokSymbol && p.peek().val == "=" {
				p.next()
				vt := p.next()
				if vt.kind != tokIdent && vt.kind != tokString {
					return nil, fmt.Errorf("line %d: expected attribute value for %s, got %q", vt.line, name, vt.val)
				}
				val = vt.val
			}
			attrs[name] = val
			if p.peek().kind == tokSymbol && p.peek().val == "," {
				p.next()
				continue
			}
			break
		}
		if err := p.expectSymbol("]"); err != nil {
			return nil, err
		}
	}
	return attrs, nil
}

func (p *parser) parseSchema() (*Schema, error) {
	s := &Schema{}
	var nextOpcode uint8 = 1

	for p.peek().kind != tokEOF {
		attrs, err := p.parseAttributes()
		if err != nil {
			return nil, err
		}
		if p.peek().kind == tokEOF {
			break
		}
		kw, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		switch kw {
		case "namespace", "interface":
			name, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			if s.Namespace == "" {
				s.Namespace = name
			}
			fns, err := p.parseFunctionBlock(&nextOpcode)
			if err != nil {
				return nil, err
			}
			s.Functions = append(s.Functions, fns...)
		case "enum":
			e, err := p.parseEnum(attrs["Error"] == "true")
			if err != nil {
				return nil, err
			}
			s.Enums = append(s.Enums, e)
		case "dictionary":
			d, err := p.parseDictionary()
			if err != nil {
				return nil, err
			}
			s.Dictionaries = append(s.Dictionaries, d)
		default:
			return nil, fmt.Errorf("line %d: unexpected top-level keyword %q", p.peek().line, kw)
		}
	}
	if s.Namespace == "" {
		return nil, fmt.Errorf("udl: missing namespace or interface declaration")
	}
	return s, nil
}

func (p *parser) parseFunctionBlock(nextOpcode *uint8) ([]Function, error) {
	if err := p.expectSymbol("{"); err != nil {
		return nil, err
	}
	var fns []Function
	for !(p.peek().kind == tokSymbol && p.peek().val == "}") {
		if p.peek().kind == tokEOF {
			return nil, fmt.Errorf("unexpected EOF inside namespace block")
		}
		attrs, err := p.parseAttributes()
		if err != nil {
			return nil, err
		}
		retType, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		fnName, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		if err := p.expectSymbol("("); err != nil {
			return nil, err
		}
		var params []Param
		for !(p.peek().kind == tokSymbol && p.peek().val == ")") {
			pAttrs, err := p.parseAttributes()
			if err != nil {
				return nil, err
			}
			pType, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			pName, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			params = append(params, Param{
				Name:           pName,
				Type:           pType,
				DurationMillis: pAttrs["DurationMillis"] == "true",
			})
			if p.peek().kind == tokSymbol && p.peek().val == "," {
				p.next()
				continue
			}
			break
		}
		if err := p.expectSymbol(")"); err != nil {
			return nil, err
		}
		if err := p.expectSymbol(";"); err != nil {
			return nil, err
		}
		fns = append(fns, Function{
			Opcode:        *nextOpcode,
			Name:          fnName,
			ReturnType:    retType,
			Params:        params,
			Throws:        attrs["Throws"],
			GussetContext: attrs["GussetContext"] == "true",
		})
		*nextOpcode++
	}
	if err := p.expectSymbol("}"); err != nil {
		return nil, err
	}
	if p.peek().kind == tokSymbol && p.peek().val == ";" {
		p.next()
	}
	return fns, nil
}

func (p *parser) parseEnum(isError bool) (Enum, error) {
	name, err := p.expectIdent()
	if err != nil {
		return Enum{}, err
	}
	if err := p.expectSymbol("{"); err != nil {
		return Enum{}, err
	}
	var variants []string
	for !(p.peek().kind == tokSymbol && p.peek().val == "}") {
		t := p.next()
		if t.kind != tokString && t.kind != tokIdent {
			return Enum{}, fmt.Errorf("line %d: expected enum variant, got %q", t.line, t.val)
		}
		variants = append(variants, t.val)
		if p.peek().kind == tokSymbol && p.peek().val == "," {
			p.next()
		}
	}
	if err := p.expectSymbol("}"); err != nil {
		return Enum{}, err
	}
	if p.peek().kind == tokSymbol && p.peek().val == ";" {
		p.next()
	}
	return Enum{Name: name, IsError: isError, Variants: variants}, nil
}

func (p *parser) parseDictionary() (Dictionary, error) {
	name, err := p.expectIdent()
	if err != nil {
		return Dictionary{}, err
	}
	if err := p.expectSymbol("{"); err != nil {
		return Dictionary{}, err
	}
	var fields []Field
	for !(p.peek().kind == tokSymbol && p.peek().val == "}") {
		fType, err := p.expectIdent()
		if err != nil {
			return Dictionary{}, err
		}
		fName, err := p.expectIdent()
		if err != nil {
			return Dictionary{}, err
		}
		if err := p.expectSymbol(";"); err != nil {
			return Dictionary{}, err
		}
		fields = append(fields, Field{Name: fName, Type: fType})
	}
	if err := p.expectSymbol("}"); err != nil {
		return Dictionary{}, err
	}
	if p.peek().kind == tokSymbol && p.peek().val == ";" {
		p.next()
	}
	return Dictionary{Name: name, Fields: fields}, nil
}

// ToPascal converts snake_case or kebab-case identifiers to PascalCase.
func ToPascal(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		if r == '_' || r == '-' {
			upper = true
			continue
		}
		if upper {
			b.WriteRune(unicode.ToUpper(r))
			upper = false
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
