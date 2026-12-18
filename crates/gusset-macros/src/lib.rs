//! Procedural macros for the Gusset Go-Rust runtime contract.
//!
//! Provides `#[gusset::service]`, a zero-dependency attribute macro that turns
//! a single Rust `mod` containing structs, enums, error types, and `pub fn`
//! service methods into a Gusset engine with:
//! - Deterministic nonzero FNV-1a 32-bit opcodes matching `tools/gussetgen`.
//! - Bounded little-endian binary codecs for all declared types and methods.
//! - A `OnceLock`-guarded `#[no_mangle] pub extern "C"` init hook that
//!   registers every method with Gusset's opcode registry.

use proc_macro::{Delimiter, Group, TokenStream, TokenTree};
use std::collections::BTreeSet;

/// Attribute macro declaring a Gusset service module.
///
/// # Attributes
/// - `crate = <ident>`: path to the `gusset` crate (defaults to `gusset`;
///   use `crate = gusset_core` in an umbrella staticlib whose `[lib] name = "gusset"`).
/// - `init = <ident>`: override the exported `extern "C"` init function name
///   (defaults to `gusset_init_<mod_name>`).
#[proc_macro_attribute]
pub fn service(attr: TokenStream, item: TokenStream) -> TokenStream {
    match expand_service(attr, item) {
        Ok(ts) => ts,
        Err(msg) => compile_error(&msg),
    }
}

fn compile_error(msg: &str) -> TokenStream {
    let escaped = msg.replace('\\', "\\\\").replace('"', "\\\"");
    format!("compile_error!(\"{}\");", escaped)
        .parse()
        .unwrap_or_default()
}

/// Deterministic nonzero FNV-1a 32-bit opcode shared with `tools/gussetgen`.
fn deterministic_opcode(mod_name: &str, method_name: &str) -> u32 {
    let mut hash: u32 = 0x811c_9dc5;
    for b in mod_name.as_bytes() {
        hash ^= *b as u32;
        hash = hash.wrapping_mul(0x0100_0193);
    }
    for b in b"::" {
        hash ^= *b as u32;
        hash = hash.wrapping_mul(0x0100_0193);
    }
    for b in method_name.as_bytes() {
        hash ^= *b as u32;
        hash = hash.wrapping_mul(0x0100_0193);
    }
    if hash == 0 {
        1
    } else {
        hash
    }
}

struct ServiceConfig {
    crate_path: String,
    init_name: Option<String>,
}

fn parse_attr(attr: TokenStream) -> Result<ServiceConfig, String> {
    let tokens: Vec<TokenTree> = attr.into_iter().collect();
    let mut cfg = ServiceConfig {
        crate_path: "gusset".to_string(),
        init_name: None,
    };
    let mut i = 0;
    while i < tokens.len() {
        let key = match &tokens[i] {
            TokenTree::Ident(id) => id.to_string(),
            other => {
                return Err(format!(
                    "#[gusset::service]: expected attribute key, found `{}`",
                    other
                ))
            }
        };
        i += 1;
        if i >= tokens.len() || tokens[i].to_string() != "=" {
            return Err(format!("#[gusset::service]: expected `=` after `{}`", key));
        }
        i += 1;
        if i >= tokens.len() {
            return Err(format!(
                "#[gusset::service]: expected value after `{} =`",
                key
            ));
        }
        let val = tokens[i].to_string();
        i += 1;
        match key.as_str() {
            "crate" => cfg.crate_path = val,
            "init" => cfg.init_name = Some(val),
            other => {
                return Err(format!(
                    "#[gusset::service]: unknown attribute `{}` (expected `crate` or `init`)",
                    other
                ))
            }
        }
        if i < tokens.len() {
            if tokens[i].to_string() == "," {
                i += 1;
            } else {
                return Err(format!(
                    "#[gusset::service]: expected `,`, found `{}`",
                    tokens[i]
                ));
            }
        }
    }
    Ok(cfg)
}

#[derive(Debug, Clone)]
enum TypeExpr {
    Unit,
    Prim(String),
    String,
    Bytes,
    Vec(Box<TypeExpr>),
    Option(Box<TypeExpr>),
    Result(Box<TypeExpr>, Box<TypeExpr>),
    Named(String),
}

#[derive(Debug)]
struct FieldDef {
    name: String,
    ty: TypeExpr,
}

#[derive(Debug)]
struct StructDef {
    name: String,
    fields: Vec<FieldDef>,
}

#[derive(Debug)]
enum VariantKind {
    Unit,
    Tuple(Vec<TypeExpr>),
    Struct(Vec<FieldDef>),
}

#[derive(Debug)]
struct VariantDef {
    name: String,
    kind: VariantKind,
}

#[derive(Debug)]
struct EnumDef {
    name: String,
    variants: Vec<VariantDef>,
}

#[derive(Debug)]
struct MethodDef {
    name: String,
    takes_ctx: bool,
    params: Vec<FieldDef>,
    ret: TypeExpr,
}

fn expand_service(attr: TokenStream, item: TokenStream) -> Result<TokenStream, String> {
    let cfg = parse_attr(attr)?;
    let tokens: Vec<TokenTree> = item.into_iter().collect();

    // Locate `mod <name> { ... }`
    let mut idx = 0;
    let mut prefix_tokens = Vec::new();
    while idx < tokens.len() {
        if let TokenTree::Ident(ref id) = tokens[idx] {
            if id.to_string() == "mod" {
                break;
            }
        }
        prefix_tokens.push(tokens[idx].clone());
        idx += 1;
    }
    if idx + 2 >= tokens.len() {
        return Err(
            "#[gusset::service] must be applied to an inline `mod name { ... }`".to_string(),
        );
    }
    let mod_name = match &tokens[idx + 1] {
        TokenTree::Ident(id) => id.to_string(),
        other => {
            return Err(format!(
                "#[gusset::service]: expected module name, found `{}`",
                other
            ))
        }
    };
    let body_group = match &tokens[idx + 2] {
        TokenTree::Group(g) if g.delimiter() == Delimiter::Brace => g.clone(),
        other => {
            return Err(format!(
                "#[gusset::service]: expected `{{ ... }}` module body, found `{}`",
                other
            ))
        }
    };

    let body_tokens: Vec<TokenTree> = body_group.stream().into_iter().collect();
    let parsed = parse_module_items(&body_tokens)?;

    if parsed.methods.is_empty() {
        return Err(format!(
            "#[gusset::service]: module `{}` must declare at least one `pub fn` method",
            mod_name
        ));
    }

    let mut custom_types = BTreeSet::new();
    for s in &parsed.structs {
        custom_types.insert(s.name.clone());
    }
    for e in &parsed.enums {
        custom_types.insert(e.name.clone());
    }

    let init_fn_name = cfg
        .init_name
        .unwrap_or_else(|| format!("gusset_init_{}", mod_name));

    let generated = generate_glue(
        &cfg.crate_path,
        &mod_name,
        &init_fn_name,
        &parsed.structs,
        &parsed.enums,
        &parsed.methods,
        &custom_types,
    )?;

    let generated_ts: TokenStream = generated.parse().map_err(|e| {
        format!(
            "#[gusset::service]: internal error parsing generated code: {}",
            e
        )
    })?;

    // Reconstruct the module with the generated items appended inside `{ ... }`.
    let mut new_body = body_group.stream();
    new_body.extend(generated_ts);

    let mut out = TokenStream::new();
    out.extend(prefix_tokens);
    out.extend([
        tokens[idx].clone(),
        tokens[idx + 1].clone(),
        TokenTree::Group(Group::new(Delimiter::Brace, new_body)),
    ]);
    Ok(out)
}

struct ParsedModule {
    structs: Vec<StructDef>,
    enums: Vec<EnumDef>,
    methods: Vec<MethodDef>,
}

fn parse_module_items(tokens: &[TokenTree]) -> Result<ParsedModule, String> {
    let mut structs = Vec::new();
    let mut enums = Vec::new();
    let mut methods = Vec::new();

    let mut i = 0;
    while i < tokens.len() {
        // Skip attributes `#[...]`
        while i + 1 < tokens.len() && tokens[i].to_string() == "#" {
            i += 2;
        }
        if i >= tokens.len() {
            break;
        }

        // Check visibility: only `pub` (without `pub(crate)`/`pub(super)`) is exported.
        let is_pub = if let TokenTree::Ident(ref id) = tokens[i] {
            if id.to_string() == "pub" {
                i += 1;
                if i < tokens.len() {
                    if let TokenTree::Group(ref g) = tokens[i] {
                        if g.delimiter() == Delimiter::Parenthesis {
                            i += 1;
                            false
                        } else {
                            true
                        }
                    } else {
                        true
                    }
                } else {
                    true
                }
            } else {
                false
            }
        } else {
            false
        };

        if i >= tokens.len() {
            break;
        }

        let kw = tokens[i].to_string();
        match kw.as_str() {
            "struct" if is_pub => {
                i += 1;
                let (s, next_i) = parse_struct(tokens, i)?;
                structs.push(s);
                i = next_i;
            }
            "enum" if is_pub => {
                i += 1;
                let (e, next_i) = parse_enum(tokens, i)?;
                enums.push(e);
                i = next_i;
            }
            "fn" if is_pub => {
                i += 1;
                let (m, next_i) = parse_method(tokens, i)?;
                methods.push(m);
                i = next_i;
            }
            _ => {
                i = skip_item(tokens, i);
            }
        }
    }

    Ok(ParsedModule {
        structs,
        enums,
        methods,
    })
}

fn skip_item(tokens: &[TokenTree], mut i: usize) -> usize {
    while i < tokens.len() {
        match &tokens[i] {
            TokenTree::Punct(p) if p.as_char() == ';' => return i + 1,
            TokenTree::Group(g) if g.delimiter() == Delimiter::Brace => return i + 1,
            _ => i += 1,
        }
    }
    i
}

fn parse_struct(tokens: &[TokenTree], mut i: usize) -> Result<(StructDef, usize), String> {
    let name = match tokens.get(i) {
        Some(TokenTree::Ident(id)) => id.to_string(),
        _ => return Err("expected struct name".to_string()),
    };
    i += 1;
    let group = match tokens.get(i) {
        Some(TokenTree::Group(g)) if g.delimiter() == Delimiter::Brace => g,
        _ => {
            return Err(format!(
                "#[gusset::service]: struct `{}` must use named brace fields",
                name
            ))
        }
    };
    let field_tokens: Vec<TokenTree> = group.stream().into_iter().collect();
    let fields = parse_named_fields(&field_tokens)?;
    Ok((StructDef { name, fields }, i + 1))
}

fn parse_named_fields(tokens: &[TokenTree]) -> Result<Vec<FieldDef>, String> {
    let mut fields = Vec::new();
    let mut i = 0;
    while i < tokens.len() {
        while i + 1 < tokens.len() && tokens[i].to_string() == "#" {
            i += 2;
        }
        if i >= tokens.len() {
            break;
        }
        if tokens[i].to_string() == "pub" {
            i += 1;
            if let Some(TokenTree::Group(g)) = tokens.get(i) {
                if g.delimiter() == Delimiter::Parenthesis {
                    i += 1;
                }
            }
        }
        let name = match tokens.get(i) {
            Some(TokenTree::Ident(id)) => id.to_string(),
            _ => return Err("expected field name".to_string()),
        };
        i += 1;
        if tokens.get(i).map(|t| t.to_string()).as_deref() != Some(":") {
            return Err(format!("expected `:` after field `{}`", name));
        }
        i += 1;
        let (ty, next_i) = parse_type(tokens, i)?;
        fields.push(FieldDef { name, ty });
        i = next_i;
        if tokens.get(i).map(|t| t.to_string()).as_deref() == Some(",") {
            i += 1;
        }
    }
    Ok(fields)
}

fn parse_enum(tokens: &[TokenTree], mut i: usize) -> Result<(EnumDef, usize), String> {
    let name = match tokens.get(i) {
        Some(TokenTree::Ident(id)) => id.to_string(),
        _ => return Err("expected enum name".to_string()),
    };
    i += 1;
    let group = match tokens.get(i) {
        Some(TokenTree::Group(g)) if g.delimiter() == Delimiter::Brace => g,
        _ => return Err(format!("expected `{{ ... }}` for enum `{}`", name)),
    };
    let body: Vec<TokenTree> = group.stream().into_iter().collect();
    let mut variants = Vec::new();
    let mut vi = 0;
    while vi < body.len() {
        while vi + 1 < body.len() && body[vi].to_string() == "#" {
            vi += 2;
        }
        if vi >= body.len() {
            break;
        }
        let vname = match body.get(vi) {
            Some(TokenTree::Ident(id)) => id.to_string(),
            _ => return Err(format!("expected variant name in enum `{}`", name)),
        };
        vi += 1;
        let kind = match body.get(vi) {
            Some(TokenTree::Group(g)) if g.delimiter() == Delimiter::Parenthesis => {
                vi += 1;
                let inner: Vec<TokenTree> = g.stream().into_iter().collect();
                let mut tys = Vec::new();
                let mut ti = 0;
                while ti < inner.len() {
                    let (ty, next_ti) = parse_type(&inner, ti)?;
                    tys.push(ty);
                    ti = next_ti;
                    if inner.get(ti).map(|t| t.to_string()).as_deref() == Some(",") {
                        ti += 1;
                    }
                }
                VariantKind::Tuple(tys)
            }
            Some(TokenTree::Group(g)) if g.delimiter() == Delimiter::Brace => {
                vi += 1;
                let inner: Vec<TokenTree> = g.stream().into_iter().collect();
                VariantKind::Struct(parse_named_fields(&inner)?)
            }
            _ => VariantKind::Unit,
        };
        variants.push(VariantDef { name: vname, kind });
        // Skip optional `= expr` discriminant and trailing `,`
        while vi < body.len() {
            let s = body[vi].to_string();
            vi += 1;
            if s == "," {
                break;
            }
        }
    }
    Ok((EnumDef { name, variants }, i + 1))
}

fn parse_method(tokens: &[TokenTree], mut i: usize) -> Result<(MethodDef, usize), String> {
    let name = match tokens.get(i) {
        Some(TokenTree::Ident(id)) => id.to_string(),
        _ => return Err("expected fn name".to_string()),
    };
    i += 1;
    let params_group = match tokens.get(i) {
        Some(TokenTree::Group(g)) if g.delimiter() == Delimiter::Parenthesis => g,
        _ => return Err(format!("expected parameter list for fn `{}`", name)),
    };
    i += 1;

    let param_tokens: Vec<TokenTree> = params_group.stream().into_iter().collect();
    let (takes_ctx, params) = parse_fn_params(&param_tokens)?;

    // Optional `-> RetType`
    let ret =
        if i + 1 < tokens.len() && tokens[i].to_string() == "-" && tokens[i + 1].to_string() == ">"
        {
            i += 2;
            let (ty, next_i) = parse_type(tokens, i)?;
            i = next_i;
            ty
        } else {
            TypeExpr::Unit
        };

    // Skip fn body `{ ... }`
    let next_i = skip_item(tokens, i);
    Ok((
        MethodDef {
            name,
            takes_ctx,
            params,
            ret,
        },
        next_i,
    ))
}

fn parse_fn_params(tokens: &[TokenTree]) -> Result<(bool, Vec<FieldDef>), String> {
    let mut takes_ctx = false;
    let mut params = Vec::new();
    let mut i = 0;
    let mut first = true;
    while i < tokens.len() {
        let mut pname = match tokens.get(i) {
            Some(TokenTree::Ident(id)) => id.to_string(),
            _ => return Err("expected parameter name".to_string()),
        };
        if pname == "mut" {
            i += 1;
            pname = match tokens.get(i) {
                Some(TokenTree::Ident(id)) => id.to_string(),
                _ => return Err("expected parameter name after `mut`".to_string()),
            };
        }
        i += 1;
        if tokens.get(i).map(|t| t.to_string()).as_deref() != Some(":") {
            return Err(format!("expected `:` after parameter `{}`", pname));
        }
        i += 1;

        // Check for `&JobContext` / `&gusset::JobContext` / `&gusset_core::JobContext` as first param
        if first && tokens.get(i).map(|t| t.to_string()).as_deref() == Some("&") {
            let mut j = i + 1;
            let mut last_ident = String::new();
            while j < tokens.len() && tokens[j].to_string() != "," {
                if let TokenTree::Ident(id) = &tokens[j] {
                    last_ident = id.to_string();
                }
                j += 1;
            }
            if last_ident == "JobContext" {
                takes_ctx = true;
                i = j;
                if tokens.get(i).map(|t| t.to_string()).as_deref() == Some(",") {
                    i += 1;
                }
                first = false;
                continue;
            }
        }
        first = false;

        let (ty, next_i) = parse_type(tokens, i)?;
        params.push(FieldDef { name: pname, ty });
        i = next_i;
        if tokens.get(i).map(|t| t.to_string()).as_deref() == Some(",") {
            i += 1;
        }
    }
    Ok((takes_ctx, params))
}

fn parse_type(tokens: &[TokenTree], mut i: usize) -> Result<(TypeExpr, usize), String> {
    match tokens.get(i) {
        Some(TokenTree::Group(g))
            if g.delimiter() == Delimiter::Parenthesis && g.stream().is_empty() =>
        {
            Ok((TypeExpr::Unit, i + 1))
        }
        Some(TokenTree::Ident(id)) => {
            let mut name = id.to_string();
            i += 1;
            // Handle path segments like `std::string::String`
            while i + 2 < tokens.len()
                && tokens[i].to_string() == ":"
                && tokens[i + 1].to_string() == ":"
            {
                if let TokenTree::Ident(seg) = &tokens[i + 2] {
                    name = seg.to_string();
                    i += 3;
                } else {
                    break;
                }
            }

            // Generic arguments `<...>`
            if tokens.get(i).map(|t| t.to_string()).as_deref() == Some("<") {
                i += 1;
                match name.as_str() {
                    "Vec" => {
                        let (inner, next_i) = parse_type(tokens, i)?;
                        i = expect_gt(tokens, next_i)?;
                        if matches!(&inner, TypeExpr::Prim(p) if p == "u8") {
                            Ok((TypeExpr::Bytes, i))
                        } else {
                            Ok((TypeExpr::Vec(Box::new(inner)), i))
                        }
                    }
                    "Option" => {
                        let (inner, next_i) = parse_type(tokens, i)?;
                        i = expect_gt(tokens, next_i)?;
                        Ok((TypeExpr::Option(Box::new(inner)), i))
                    }
                    "Result" => {
                        let (ok_ty, next_i) = parse_type(tokens, i)?;
                        i = next_i;
                        if tokens.get(i).map(|t| t.to_string()).as_deref() != Some(",") {
                            return Err("expected `,` in Result<T, E>".to_string());
                        }
                        i += 1;
                        let (err_ty, next_i) = parse_type(tokens, i)?;
                        i = expect_gt(tokens, next_i)?;
                        Ok((TypeExpr::Result(Box::new(ok_ty), Box::new(err_ty)), i))
                    }
                    other => Err(format!(
                        "#[gusset::service]: unsupported generic type `{}`",
                        other
                    )),
                }
            } else {
                let ty = match name.as_str() {
                    "bool" | "u8" | "i8" | "u16" | "i16" | "u32" | "i32" | "u64" | "i64"
                    | "f32" | "f64" => TypeExpr::Prim(name),
                    "String" => TypeExpr::String,
                    _ => TypeExpr::Named(name),
                };
                Ok((ty, i))
            }
        }
        other => Err(format!(
            "#[gusset::service]: expected type, found `{:?}`",
            other
        )),
    }
}

fn expect_gt(tokens: &[TokenTree], i: usize) -> Result<usize, String> {
    if tokens.get(i).map(|t| t.to_string()).as_deref() == Some(">") {
        Ok(i + 1)
    } else {
        Err(format!(
            "#[gusset::service]: expected `>`, found `{:?}`",
            tokens.get(i)
        ))
    }
}

fn generate_glue(
    crate_path: &str,
    mod_name: &str,
    init_fn_name: &str,
    structs: &[StructDef],
    enums: &[EnumDef],
    methods: &[MethodDef],
    custom_types: &BTreeSet<String>,
) -> Result<String, String> {
    let mut out = String::new();

    // Opcode constants
    for m in methods {
        let op = deterministic_opcode(mod_name, &m.name);
        let const_name = format!("OPCODE_{}", m.name.to_ascii_uppercase());
        out.push_str(&format!(
            "/// Deterministic nonzero Gusset opcode for `{mod_name}::{}`.\n\
             pub const {const_name}: u32 = {op:#010x};\n",
            m.name
        ));
    }

    // Internal bounded codec module (zero unwrap/expect, zero external deps)
    out.push_str(
        r#"
#[doc(hidden)]
mod __gusset_codec {
    pub const MAX_BYTES_LEN: usize = 16 * 1024 * 1024;
    pub const MAX_VEC_LEN: usize = 1_000_000;

    pub fn write_bool(out: &mut Vec<u8>, v: bool) {
        out.push(if v { 1 } else { 0 });
    }
    pub fn read_bool(inp: &mut &[u8]) -> Result<bool, String> {
        let b = read_u8(inp)?;
        match b {
            0 => Ok(false),
            1 => Ok(true),
            other => Err(format!("gusset codec: invalid bool byte {}", other)),
        }
    }
    pub fn write_u8(out: &mut Vec<u8>, v: u8) { out.push(v); }
    pub fn read_u8(inp: &mut &[u8]) -> Result<u8, String> {
        let (&b, rest) = inp.split_first().ok_or_else(|| "gusset codec: underflow reading u8".to_string())?;
        *inp = rest;
        Ok(b)
    }
    pub fn write_i8(out: &mut Vec<u8>, v: i8) { out.push(v as u8); }
    pub fn read_i8(inp: &mut &[u8]) -> Result<i8, String> { Ok(read_u8(inp)? as i8) }
    pub fn write_u16(out: &mut Vec<u8>, v: u16) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_u16(inp: &mut &[u8]) -> Result<u16, String> {
        if inp.len() < 2 { return Err("gusset codec: underflow reading u16".to_string()); }
        let v = u16::from_le_bytes([inp[0], inp[1]]);
        *inp = &inp[2..];
        Ok(v)
    }
    pub fn write_i16(out: &mut Vec<u8>, v: i16) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_i16(inp: &mut &[u8]) -> Result<i16, String> { Ok(read_u16(inp)? as i16) }
    pub fn write_u32(out: &mut Vec<u8>, v: u32) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_u32(inp: &mut &[u8]) -> Result<u32, String> {
        if inp.len() < 4 { return Err("gusset codec: underflow reading u32".to_string()); }
        let v = u32::from_le_bytes([inp[0], inp[1], inp[2], inp[3]]);
        *inp = &inp[4..];
        Ok(v)
    }
    pub fn write_i32(out: &mut Vec<u8>, v: i32) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_i32(inp: &mut &[u8]) -> Result<i32, String> { Ok(read_u32(inp)? as i32) }
    pub fn write_u64(out: &mut Vec<u8>, v: u64) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_u64(inp: &mut &[u8]) -> Result<u64, String> {
        if inp.len() < 8 { return Err("gusset codec: underflow reading u64".to_string()); }
        let v = u64::from_le_bytes([inp[0], inp[1], inp[2], inp[3], inp[4], inp[5], inp[6], inp[7]]);
        *inp = &inp[8..];
        Ok(v)
    }
    pub fn write_i64(out: &mut Vec<u8>, v: i64) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_i64(inp: &mut &[u8]) -> Result<i64, String> { Ok(read_u64(inp)? as i64) }
    pub fn write_f32(out: &mut Vec<u8>, v: f32) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_f32(inp: &mut &[u8]) -> Result<f32, String> { Ok(f32::from_bits(read_u32(inp)?)) }
    pub fn write_f64(out: &mut Vec<u8>, v: f64) { out.extend_from_slice(&v.to_le_bytes()); }
    pub fn read_f64(inp: &mut &[u8]) -> Result<f64, String> { Ok(f64::from_bits(read_u64(inp)?)) }
    pub fn write_string(out: &mut Vec<u8>, s: &str) {
        let bytes = s.as_bytes();
        write_u32(out, bytes.len() as u32);
        out.extend_from_slice(bytes);
    }
    pub fn read_string(inp: &mut &[u8]) -> Result<String, String> {
        let len = read_u32(inp)? as usize;
        if len > MAX_BYTES_LEN {
            return Err(format!("gusset codec: string length {} exceeds limit {}", len, MAX_BYTES_LEN));
        }
        if inp.len() < len {
            return Err("gusset codec: underflow reading string".to_string());
        }
        let s = std::str::from_utf8(&inp[..len])
            .map_err(|e| format!("gusset codec: invalid UTF-8 in string: {}", e))?
            .to_string();
        *inp = &inp[len..];
        Ok(s)
    }
    pub fn write_bytes(out: &mut Vec<u8>, b: &[u8]) {
        write_u32(out, b.len() as u32);
        out.extend_from_slice(b);
    }
    pub fn read_bytes(inp: &mut &[u8]) -> Result<Vec<u8>, String> {
        let len = read_u32(inp)? as usize;
        if len > MAX_BYTES_LEN {
            return Err(format!("gusset codec: byte slice length {} exceeds limit {}", len, MAX_BYTES_LEN));
        }
        if inp.len() < len {
            return Err("gusset codec: underflow reading bytes".to_string());
        }
        let v = inp[..len].to_vec();
        *inp = &inp[len..];
        Ok(v)
    }
}
"#,
    );

    // Struct codecs
    for s in structs {
        out.push_str(&format!(
            "#[allow(dead_code)]\nfn __gusset_encode_{}(__out: &mut Vec<u8>, v: &{}) {{\n",
            s.name, s.name
        ));
        for f in &s.fields {
            out.push_str(&emit_encode(
                &f.ty,
                &format!("(&v.{})", f.name),
                custom_types,
            )?);
            out.push('\n');
        }
        out.push_str("}\n");

        out.push_str(&format!(
            "#[allow(dead_code)]\nfn __gusset_decode_{}(__inp: &mut &[u8]) -> Result<{}, String> {{\n",
            s.name, s.name
        ));
        for f in &s.fields {
            let expr = emit_decode(&f.ty, custom_types)?;
            out.push_str(&format!("    let __f_{} = {};\n", f.name, expr));
        }
        out.push_str(&format!("    Ok({} {{\n", s.name));
        for f in &s.fields {
            out.push_str(&format!("        {}: __f_{},\n", f.name, f.name));
        }
        out.push_str("    })\n}\n");
    }

    // Enum codecs
    for e in enums {
        out.push_str(&format!(
            "#[allow(dead_code)]\nfn __gusset_encode_{}(__out: &mut Vec<u8>, v: &{}) {{\n    match v {{\n",
            e.name, e.name
        ));
        for (idx, v) in e.variants.iter().enumerate() {
            match &v.kind {
                VariantKind::Unit => {
                    out.push_str(&format!(
                        "        {}::{} => __gusset_codec::write_u32(__out, {}),\n",
                        e.name, v.name, idx
                    ));
                }
                VariantKind::Tuple(tys) => {
                    let bindings: Vec<String> =
                        (0..tys.len()).map(|k| format!("__t{}", k)).collect();
                    out.push_str(&format!(
                        "        {}::{}({}) => {{\n            __gusset_codec::write_u32(__out, {});\n",
                        e.name,
                        v.name,
                        bindings.join(", "),
                        idx
                    ));
                    for (k, ty) in tys.iter().enumerate() {
                        out.push_str("            ");
                        out.push_str(&emit_encode(ty, &format!("__t{}", k), custom_types)?);
                        out.push('\n');
                    }
                    out.push_str("        }\n");
                }
                VariantKind::Struct(fields) => {
                    let bindings: Vec<String> = fields.iter().map(|f| f.name.clone()).collect();
                    out.push_str(&format!(
                        "        {}::{} {{ {} }} => {{\n            __gusset_codec::write_u32(__out, {});\n",
                        e.name,
                        v.name,
                        bindings.join(", "),
                        idx
                    ));
                    for f in fields {
                        out.push_str("            ");
                        out.push_str(&emit_encode(&f.ty, &f.name, custom_types)?);
                        out.push('\n');
                    }
                    out.push_str("        }\n");
                }
            }
        }
        out.push_str("    }\n}\n");

        out.push_str(&format!(
            "#[allow(dead_code)]\nfn __gusset_decode_{}(__inp: &mut &[u8]) -> Result<{}, String> {{\n    match __gusset_codec::read_u32(__inp)? {{\n",
            e.name, e.name
        ));
        for (idx, v) in e.variants.iter().enumerate() {
            match &v.kind {
                VariantKind::Unit => {
                    out.push_str(&format!("        {} => Ok({}::{}),\n", idx, e.name, v.name));
                }
                VariantKind::Tuple(tys) => {
                    out.push_str(&format!("        {} => {{\n", idx));
                    for (k, ty) in tys.iter().enumerate() {
                        let expr = emit_decode(ty, custom_types)?;
                        out.push_str(&format!("            let __t{} = {};\n", k, expr));
                    }
                    let args: Vec<String> = (0..tys.len()).map(|k| format!("__t{}", k)).collect();
                    out.push_str(&format!(
                        "            Ok({}::{}({}))\n        }}\n",
                        e.name,
                        v.name,
                        args.join(", ")
                    ));
                }
                VariantKind::Struct(fields) => {
                    out.push_str(&format!("        {} => {{\n", idx));
                    for f in fields {
                        let expr = emit_decode(&f.ty, custom_types)?;
                        out.push_str(&format!("            let __f_{} = {};\n", f.name, expr));
                    }
                    out.push_str(&format!("            Ok({}::{} {{\n", e.name, v.name));
                    for f in fields {
                        out.push_str(&format!("                {}: __f_{},\n", f.name, f.name));
                    }
                    out.push_str("            })\n        }\n");
                }
            }
        }
        out.push_str(&format!(
            "        other => Err(format!(\"gusset codec: unknown {} variant {{}}\", other)),\n    }}\n}}\n",
            e.name
        ));
    }

    // Per-method dispatch wrappers
    for m in methods {
        out.push_str(&format!(
            "fn __gusset_dispatch_{}(__ctx: &{}::JobContext, mut __inp_val: &[u8]) -> Result<{}::JobOutput, String> {{\n    let __inp: &mut &[u8] = &mut __inp_val;\n",
            m.name, crate_path, crate_path
        ));
        if !m.takes_ctx {
            out.push_str("    let _ = __ctx;\n");
        }
        for p in &m.params {
            let dec = emit_decode(&p.ty, custom_types)?;
            out.push_str(&format!("    let __arg_{} = {};\n", p.name, dec));
        }
        if !m.params.is_empty() {
            out.push_str("    if !__inp.is_empty() { return Err(\"gusset codec: trailing bytes in request\".to_string()); }\n");
        } else {
            out.push_str("    let _ = __inp;\n");
        }
        let mut call_args = Vec::new();
        if m.takes_ctx {
            call_args.push("__ctx".to_string());
        }
        for p in &m.params {
            call_args.push(format!("__arg_{}", p.name));
        }
        out.push_str(&format!(
            "    let __res = {}({});\n    let mut __out_buf = Vec::new();\n    let __out: &mut Vec<u8> = &mut __out_buf;\n",
            m.name,
            call_args.join(", ")
        ));
        match &m.ret {
            TypeExpr::Result(ok_ty, err_ty) => {
                out.push_str("    match __res {\n        Ok(__ok) => {\n            __gusset_codec::write_u8(__out, 0);\n            ");
                out.push_str(&emit_encode(ok_ty, "(&__ok)", custom_types)?);
                out.push_str("\n        }\n        Err(__err) => {\n            __gusset_codec::write_u8(__out, 1);\n            ");
                out.push_str(&emit_encode(err_ty, "(&__err)", custom_types)?);
                out.push_str("\n        }\n    }\n");
            }
            other => {
                out.push_str("    __gusset_codec::write_u8(__out, 0);\n    ");
                out.push_str(&emit_encode(other, "(&__res)", custom_types)?);
                out.push('\n');
            }
        }
        out.push_str("    Ok(__out_buf.into())\n}\n");
    }

    // OnceLock-guarded extern "C" init hook
    out.push_str(&format!(
        "static __GUSSET_INIT_ONCE: std::sync::OnceLock<i32> = std::sync::OnceLock::new();\n\
         /// Registers all `#[gusset::service]` methods in `{mod_name}` with Gusset's opcode registry.\n\
         /// Idempotent via `OnceLock`: returns 0 on success, -1 on registration failure.\n\
         #[no_mangle]\n\
         pub extern \"C\" fn {init_fn_name}() -> i32 {{\n\
             *__GUSSET_INIT_ONCE.get_or_init(|| {{\n"
    ));
    for m in methods {
        let const_name = format!("OPCODE_{}", m.name.to_ascii_uppercase());
        out.push_str(&format!(
            "                 if {crate_path}::register_engine({const_name}, __gusset_dispatch_{}).is_err() {{ return -1; }}\n",
            m.name
        ));
    }
    out.push_str("                 0\n             })\n         }\n");

    Ok(out)
}

fn emit_encode(
    ty: &TypeExpr,
    val_ref: &str,
    custom_types: &BTreeSet<String>,
) -> Result<String, String> {
    match ty {
        TypeExpr::Unit => Ok(format!("let _ = {};", val_ref)),
        TypeExpr::Prim(p) => Ok(format!("__gusset_codec::write_{}(__out, *({}));", p, val_ref)),
        TypeExpr::String => Ok(format!("__gusset_codec::write_string(__out, {});", val_ref)),
        TypeExpr::Bytes => Ok(format!("__gusset_codec::write_bytes(__out, {});", val_ref)),
        TypeExpr::Option(inner) => {
            let inner_code = emit_encode(inner, "__some", custom_types)?;
            Ok(format!(
                "match {val_ref} {{ None => __gusset_codec::write_u8(__out, 0), Some(__some) => {{ __gusset_codec::write_u8(__out, 1); {inner_code} }} }}"
            ))
        }
        TypeExpr::Vec(inner) => {
            let inner_code = emit_encode(inner, "__item", custom_types)?;
            Ok(format!(
                "{{ __gusset_codec::write_u32(__out, ({val_ref}).len() as u32); for __item in ({val_ref}).iter() {{ {inner_code} }} }}"
            ))
        }
        TypeExpr::Named(name) if custom_types.contains(name) => {
            Ok(format!("__gusset_encode_{}(__out, {});", name, val_ref))
        }
        TypeExpr::Named(name) => Err(format!(
            "#[gusset::service]: unknown type `{}` (declare it as `pub struct` or `pub enum` in the service module)",
            name
        )),
        TypeExpr::Result(_, _) => Err("#[gusset::service]: nested Result<T, E> is not supported".to_string()),
    }
}

fn emit_decode(ty: &TypeExpr, custom_types: &BTreeSet<String>) -> Result<String, String> {
    match ty {
        TypeExpr::Unit => Ok("()".to_string()),
        TypeExpr::Prim(p) => Ok(format!("__gusset_codec::read_{}(__inp)?", p)),
        TypeExpr::String => Ok("__gusset_codec::read_string(__inp)?".to_string()),
        TypeExpr::Bytes => Ok("__gusset_codec::read_bytes(__inp)?".to_string()),
        TypeExpr::Option(inner) => {
            let inner_dec = emit_decode(inner, custom_types)?;
            Ok(format!(
                "match __gusset_codec::read_u8(__inp)? {{ 0 => None, 1 => Some({inner_dec}), t => return Err(format!(\"gusset codec: invalid Option tag {{}}\", t)) }}"
            ))
        }
        TypeExpr::Vec(inner) => {
            let inner_dec = emit_decode(inner, custom_types)?;
            Ok(format!(
                "{{ let __n = __gusset_codec::read_u32(__inp)? as usize; if __n > __gusset_codec::MAX_VEC_LEN {{ return Err(format!(\"gusset codec: vec length {{}} exceeds limit {{}}\", __n, __gusset_codec::MAX_VEC_LEN)); }} let mut __v = Vec::with_capacity(__n.min(1024)); for _ in 0..__n {{ __v.push({inner_dec}); }} __v }}"
            ))
        }
        TypeExpr::Named(name) if custom_types.contains(name) => {
            Ok(format!("__gusset_decode_{}(__inp)?", name))
        }
        TypeExpr::Named(name) => Err(format!(
            "#[gusset::service]: unknown type `{}` (declare it as `pub struct` or `pub enum` in the service module)",
            name
        )),
        TypeExpr::Result(_, _) => Err("#[gusset::service]: Result<T, E> is only supported as a method return type".to_string()),
    }
}
