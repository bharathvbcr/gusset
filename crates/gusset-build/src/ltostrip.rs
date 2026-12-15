//! Pure-Rust LLVM bitcode (LTO IR) scanner, stripper, and verifier for Unix `ar` archives.
//!
//! Mirrors `internal/ltostrip/ltostrip.go` so `cargo-gusset-build` works standalone
//! without requiring a Gusset source checkout or `go run`:
//!
//! - Scans every ELF or Mach-O member of a Unix `ar` archive for disallowed LTO IR
//!   sections (`.llvmbc`, `.llvmcmd`, `.llvm.lto*`, `.gnu.lto_*`, `.gnu.debuglto_*`,
//!   `SHT_LLVM_LTO`, Mach-O `__LLVM` / `__GNU_LTO`).
//! - Strips them with the host's `objcopy` (`$OBJCOPY`, `llvm-objcopy`, rustc sysroot
//!   `rust-objcopy`, or on Linux system `objcopy`).
//! - Re-reads the stripped archive and verifies identical member names/order, zero
//!   disallowed sections, and identical defined global symbols in every member before
//!   atomically moving the result into place.

use std::collections::BTreeSet;
use std::env;
use std::fs;
use std::io::Write;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{self, Command};
use std::sync::atomic::{AtomicU64, Ordering};

use crate::Error;

const SHT_SYMTAB: u32 = 2;
const SHT_LLVM_LTO: u32 = 0x6fff_4c0c;
const STB_GLOBAL: u8 = 1;
const STB_WEAK: u8 = 2;

const LC_SEGMENT: u32 = 0x1;
const LC_SYMTAB: u32 = 0x2;
const LC_SEGMENT_64: u32 = 0x19;
const N_STAB: u8 = 0xe0;
const N_TYPE: u8 = 0x0e;
const N_EXT: u8 = 0x01;
const N_ABS: u8 = 0x02;
const N_SECT: u8 = 0x0e;

static STRIP_TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

/// One disallowed LTO IR section found in an archive member.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Finding {
    /// Archive member name.
    pub member: String,
    /// Section name as `objcopy --remove-section=` expects it.
    pub section: String,
}

/// Summary of a [`strip`] operation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StripResult {
    /// Total object members in the archive.
    pub members: usize,
    /// Number of members that carried at least one disallowed section.
    pub stripped: usize,
    /// Distinct section names passed to `objcopy`.
    pub removed: Vec<String>,
    /// Path or name of the `objcopy` binary used, empty if no stripping was needed.
    pub tool: String,
}

struct Member<'a> {
    name: String,
    data: &'a [u8],
}

fn disallowed_name(name: &str) -> bool {
    name.starts_with(".gnu.lto_")
        || name.starts_with(".gnu.debuglto_")
        || name.starts_with(".llvm.lto")
        || name == ".llvmbc"
        || name == ".llvmcmd"
}

fn disallowed_segment(name: &str) -> bool {
    name == "__LLVM" || name == "__GNU_LTO"
}

/// Scans an archive (or standalone object) at `path` for disallowed LTO IR sections.
pub fn scan(path: &Path) -> Result<Vec<Finding>, Error> {
    let data = fs::read(path)
        .map_err(|e| Error::Strip(format!("failed to read {}: {e}", path.display())))?;
    if !data.starts_with(b"!<arch>\n") {
        let secs =
            object_sections(&data).map_err(|e| Error::Strip(format!("{}: {e}", path.display())))?;
        let member = path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("object")
            .to_string();
        return Ok(secs
            .into_iter()
            .map(|section| Finding {
                member: member.clone(),
                section,
            })
            .collect());
    }
    let members = parse_archive(path, &data)?;
    let mut out = Vec::new();
    for m in members {
        let secs = object_sections(m.data)
            .map_err(|e| Error::Strip(format!("{}({}): {e}", path.display(), m.name)))?;
        for section in secs {
            out.push(Finding {
                member: m.name.clone(),
                section,
            });
        }
    }
    Ok(out)
}

/// Copies `input` to `output` with all disallowed LTO IR sections removed.
///
/// Removes any pre-existing `output` before stripping (when `input != output`) so a
/// failed strip never leaves a stale archive behind. Verifies every member and
/// defined global symbol before atomically renaming into `output`.
pub fn strip(input: &Path, output: &Path) -> Result<StripResult, Error> {
    if let Some(parent) = output.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent).map_err(|e| {
                Error::Strip(format!(
                    "failed to create stage directory {}: {e}",
                    parent.display()
                ))
            })?;
        }
    }

    let same_path = match (fs::canonicalize(input), fs::canonicalize(output)) {
        (Ok(a), Ok(b)) => a == b,
        _ => input == output,
    };
    if !same_path {
        if let Err(e) = fs::remove_file(output) {
            if e.kind() != std::io::ErrorKind::NotFound {
                return Err(Error::Strip(format!(
                    "failed to remove previous {}: {e}",
                    output.display()
                )));
            }
        }
    }

    let data = fs::read(input)
        .map_err(|e| Error::Strip(format!("failed to read {}: {e}", input.display())))?;
    let members = parse_archive(input, &data)?;

    let mut before_names = Vec::with_capacity(members.len());
    let mut before_globals = Vec::with_capacity(members.len());
    let mut removed_set = BTreeSet::new();
    let mut stripped_count = 0usize;

    for m in &members {
        let secs = object_sections(m.data)
            .map_err(|e| Error::Strip(format!("{}({}): {e}", input.display(), m.name)))?;
        let globals = defined_globals(m.data)
            .map_err(|e| Error::Strip(format!("{}({}): {e}", input.display(), m.name)))?;
        if !secs.is_empty() {
            stripped_count += 1;
            for s in secs {
                removed_set.insert(s);
            }
        }
        before_names.push(m.name.clone());
        before_globals.push(globals);
    }

    let removed: Vec<String> = removed_set.into_iter().collect();

    let out_dir = output
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    let out_base = output
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("libgusset.a");
    let n = STRIP_TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
    let tmp_path = out_dir.join(format!(".{out_base}.{}.{n}.tmp", process::id()));

    let work = (|| -> Result<String, Error> {
        let mut f = fs::File::create(&tmp_path).map_err(|e| {
            Error::Strip(format!(
                "failed to create temp archive {}: {e}",
                tmp_path.display()
            ))
        })?;
        f.write_all(&data).map_err(|e| {
            Error::Strip(format!(
                "failed to write temp archive {}: {e}",
                tmp_path.display()
            ))
        })?;
        drop(f);

        let tool = if !removed.is_empty() {
            let tool = find_objcopy()?;
            let mut cmd = Command::new(&tool);
            for sec in &removed {
                cmd.arg(format!("--remove-section={sec}"));
            }
            cmd.arg(&tmp_path);
            let out = cmd
                .output()
                .map_err(|e| Error::Strip(format!("failed to execute {tool}: {e}")))?;
            if !out.status.success() {
                let stderr = String::from_utf8_lossy(&out.stderr);
                let stdout = String::from_utf8_lossy(&out.stdout);
                return Err(Error::Strip(format!(
                    "{tool} exited with {}: {stdout}{stderr}",
                    out.status
                )));
            }
            verify_stripped(&tmp_path, &before_names, &before_globals)?;
            tool
        } else {
            String::new()
        };

        fs::set_permissions(&tmp_path, fs::Permissions::from_mode(0o644))
            .map_err(|e| Error::Strip(format!("failed to chmod {}: {e}", tmp_path.display())))?;
        fs::rename(&tmp_path, output).map_err(|e| {
            Error::Strip(format!(
                "failed to rename {} to {}: {e}",
                tmp_path.display(),
                output.display()
            ))
        })?;
        Ok(tool)
    })();

    let tool = match work {
        Ok(t) => t,
        Err(e) => {
            let _ = fs::remove_file(&tmp_path);
            return Err(e);
        }
    };

    Ok(StripResult {
        members: before_names.len(),
        stripped: stripped_count,
        removed,
        tool,
    })
}

fn verify_stripped(
    path: &Path,
    want_names: &[String],
    want_globals: &[Vec<String>],
) -> Result<(), Error> {
    let data = fs::read(path)
        .map_err(|e| Error::Strip(format!("failed to re-read {}: {e}", path.display())))?;
    let now = parse_archive(path, &data)?;
    if now.len() != want_names.len() {
        return Err(Error::Strip(format!(
            "stripped archive has {} members, want {}",
            now.len(),
            want_names.len()
        )));
    }
    for (i, m) in now.iter().enumerate() {
        if m.name != want_names[i] {
            return Err(Error::Strip(format!(
                "member {i} is {:?}, want {:?}",
                m.name, want_names[i]
            )));
        }
        let secs =
            object_sections(m.data).map_err(|e| Error::Strip(format!("member {}: {e}", m.name)))?;
        if !secs.is_empty() {
            return Err(Error::Strip(format!(
                "member {} still carries disallowed LTO sections: {}",
                m.name,
                secs.join(", ")
            )));
        }
        let got =
            defined_globals(m.data).map_err(|e| Error::Strip(format!("member {}: {e}", m.name)))?;
        if got != want_globals[i] {
            return Err(Error::Strip(format!(
                "member {} changed its defined global symbols ({} before, {} after)",
                m.name,
                want_globals[i].len(),
                got.len()
            )));
        }
    }
    Ok(())
}

/// Finds an `objcopy` binary that runs on this host, matching `internal/ltostrip.FindTool`.
pub fn find_objcopy() -> Result<String, Error> {
    if let Ok(v) = env::var("OBJCOPY") {
        if !v.is_empty() {
            probe_tool(&v).map_err(|e| Error::Strip(format!("$OBJCOPY={v} does not run: {e}")))?;
            return Ok(v);
        }
    }

    let mut cands = vec![String::from("llvm-objcopy")];
    if let Some(p) = rust_objcopy() {
        cands.push(p);
    }
    if cfg!(not(target_os = "macos")) {
        cands.push(String::from("objcopy"));
    }

    let mut tried = Vec::new();
    for c in cands {
        match probe_tool(&c) {
            Ok(()) => return Ok(c),
            Err(e) => tried.push(format!("{c} ({e})")),
        }
    }
    Err(Error::Strip(format!(
        "no objcopy found to strip LTO sections; tried {}; install llvm-tools (`rustup component add llvm-tools`) or set OBJCOPY",
        tried.join(", ")
    )))
}

fn probe_tool(tool: &str) -> Result<(), String> {
    let out = Command::new(tool)
        .arg("--version")
        .output()
        .map_err(|e| e.to_string())?;
    if out.status.success() {
        return Ok(());
    }
    let combined = format!(
        "{}{}",
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr)
    );
    let first = combined.lines().next().unwrap_or("").trim();
    if first.is_empty() {
        Err(format!("exited with {}", out.status))
    } else {
        Err(format!("exited with {}: {first}", out.status))
    }
}

fn rust_objcopy() -> Option<String> {
    let rustc = env::var("RUSTC")
        .ok()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| String::from("rustc"));
    let sysroot_out = Command::new(&rustc)
        .args(["--print", "sysroot"])
        .output()
        .ok()?;
    if !sysroot_out.status.success() {
        return None;
    }
    let sysroot = String::from_utf8_lossy(&sysroot_out.stdout)
        .trim()
        .to_string();

    let vv_out = Command::new(&rustc).arg("-vV").output().ok()?;
    if !vv_out.status.success() {
        return None;
    }
    let vv = String::from_utf8_lossy(&vv_out.stdout);
    let host = vv
        .lines()
        .find_map(|line| line.strip_prefix("host: "))
        .map(str::trim)?;

    let p = PathBuf::from(sysroot)
        .join("lib")
        .join("rustlib")
        .join(host)
        .join("bin")
        .join("rust-objcopy");
    if p.is_file() {
        p.to_str().map(str::to_string)
    } else {
        None
    }
}

fn parse_archive<'a>(path: &Path, data: &'a [u8]) -> Result<Vec<Member<'a>>, Error> {
    if !data.starts_with(b"!<arch>\n") {
        return Err(Error::Strip(format!(
            "{} is not a Unix ar archive",
            path.display()
        )));
    }
    let mut off = 8usize;
    let mut gnu_names: Option<&'a [u8]> = None;
    let mut members = Vec::new();

    while off < data.len() {
        if off + 60 > data.len() {
            return Err(Error::Strip(format!(
                "{}: truncated ar member header at offset {off}",
                path.display()
            )));
        }
        let hdr = &data[off..off + 60];
        if &hdr[58..60] != b"`\n" {
            return Err(Error::Strip(format!(
                "{}: bad ar header magic at offset {off}",
                path.display()
            )));
        }
        let raw_name = std::str::from_utf8(&hdr[0..16])
            .map_err(|_| Error::Strip(format!("{}: non-UTF-8 ar member name", path.display())))?
            .trim_end_matches(' ');
        let size_str = std::str::from_utf8(&hdr[48..58])
            .map_err(|_| Error::Strip(format!("{}: non-UTF-8 ar member size", path.display())))?
            .trim();
        let size: usize = size_str.parse().map_err(|_| {
            Error::Strip(format!(
                "{}: invalid ar member size {size_str:?}",
                path.display()
            ))
        })?;
        let body_start = off + 60;
        let body_end = body_start
            .checked_add(size)
            .ok_or_else(|| Error::Strip(format!("{}: ar member size overflow", path.display())))?;
        if body_end > data.len() {
            return Err(Error::Strip(format!(
                "{}: truncated ar member {raw_name:?}",
                path.display()
            )));
        }
        let mut body = &data[body_start..body_end];
        off = body_end + (size & 1);

        if raw_name == "/" || raw_name == "/SYM64/" {
            continue;
        }
        if raw_name == "//" {
            gnu_names = Some(body);
            continue;
        }

        let name = if let Some(rest) = raw_name.strip_prefix("#1/") {
            let name_len: usize = rest.parse().map_err(|_| {
                Error::Strip(format!(
                    "{}: invalid BSD extended name length {raw_name:?}",
                    path.display()
                ))
            })?;
            if name_len > body.len() {
                return Err(Error::Strip(format!(
                    "{}: BSD extended name length exceeds member size",
                    path.display()
                )));
            }
            let name_bytes = &body[..name_len];
            body = &body[name_len..];
            let trimmed = match name_bytes.iter().position(|&b| b == 0) {
                Some(z) => &name_bytes[..z],
                None => name_bytes,
            };
            String::from_utf8_lossy(trimmed).into_owned()
        } else if let Some(rest) = raw_name.strip_prefix('/') {
            let idx: usize = rest.parse().map_err(|_| {
                Error::Strip(format!(
                    "{}: invalid GNU extended name offset {raw_name:?}",
                    path.display()
                ))
            })?;
            let table = gnu_names.ok_or_else(|| {
                Error::Strip(format!(
                    "{}: GNU extended name {raw_name:?} without // table",
                    path.display()
                ))
            })?;
            if idx >= table.len() {
                return Err(Error::Strip(format!(
                    "{}: GNU extended name offset {idx} out of range",
                    path.display()
                )));
            }
            let tail = &table[idx..];
            let end = tail
                .iter()
                .position(|&b| b == b'\n' || b == b'/')
                .unwrap_or(tail.len());
            String::from_utf8_lossy(&tail[..end]).into_owned()
        } else {
            raw_name.trim_end_matches('/').to_string()
        };

        if name == "__.SYMDEF"
            || name == "__.SYMDEF SORTED"
            || name == "__.SYMDEF_64"
            || name == "__.SYMDEF_64 SORTED"
        {
            continue;
        }
        members.push(Member { name, data: body });
    }

    Ok(members)
}

fn object_sections(data: &[u8]) -> Result<Vec<String>, String> {
    if data.starts_with(b"\x7fELF") {
        elf_disallowed_sections(data)
    } else if is_macho(data) {
        macho_disallowed_sections(data)
    } else if data.starts_with(b"BC\xc0\xde") || data.starts_with(&[0xde, 0xc0, 0x17, 0x0b]) {
        Err("raw LLVM bitcode member; it has no sections to remove (built with -C linker-plugin-lto?)".to_string())
    } else {
        Err("member is neither ELF nor Mach-O, so it cannot be inspected".to_string())
    }
}

fn defined_globals(data: &[u8]) -> Result<Vec<String>, String> {
    let mut syms = if data.starts_with(b"\x7fELF") {
        elf_defined_globals(data)?
    } else if is_macho(data) {
        macho_defined_globals(data)?
    } else {
        return Err("member is neither ELF nor Mach-O".to_string());
    };
    syms.sort();
    Ok(syms)
}

fn is_macho(data: &[u8]) -> bool {
    if data.len() < 4 {
        return false;
    }
    matches!(
        [data[0], data[1], data[2], data[3]],
        [0xcf, 0xfa, 0xed, 0xfe]
            | [0xce, 0xfa, 0xed, 0xfe]
            | [0xfe, 0xed, 0xfa, 0xcf]
            | [0xfe, 0xed, 0xfa, 0xce]
    )
}

#[derive(Clone, Copy)]
enum Endian {
    Little,
    Big,
}

impl Endian {
    fn u16(self, b: &[u8], off: usize) -> Result<u16, String> {
        let s = b
            .get(off..off + 2)
            .ok_or_else(|| "truncated u16".to_string())?;
        let arr = [s[0], s[1]];
        Ok(match self {
            Self::Little => u16::from_le_bytes(arr),
            Self::Big => u16::from_be_bytes(arr),
        })
    }

    fn u32(self, b: &[u8], off: usize) -> Result<u32, String> {
        let s = b
            .get(off..off + 4)
            .ok_or_else(|| "truncated u32".to_string())?;
        let arr = [s[0], s[1], s[2], s[3]];
        Ok(match self {
            Self::Little => u32::from_le_bytes(arr),
            Self::Big => u32::from_be_bytes(arr),
        })
    }

    fn u64(self, b: &[u8], off: usize) -> Result<u64, String> {
        let s = b
            .get(off..off + 8)
            .ok_or_else(|| "truncated u64".to_string())?;
        let arr = [s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7]];
        Ok(match self {
            Self::Little => u64::from_le_bytes(arr),
            Self::Big => u64::from_be_bytes(arr),
        })
    }
}

struct ElfSection {
    sh_name: u32,
    sh_type: u32,
    sh_offset: usize,
    sh_size: usize,
    sh_link: u32,
    sh_entsize: usize,
}

struct ElfInfo {
    is_64: bool,
    endian: Endian,
    shstrndx: usize,
    sections: Vec<ElfSection>,
}

fn parse_elf(data: &[u8]) -> Result<ElfInfo, String> {
    if data.len() < 52 {
        return Err("truncated ELF header".to_string());
    }
    let is_64 = match data[4] {
        1 => false,
        2 => true,
        c => return Err(format!("unknown ELF class {c}")),
    };
    let endian = match data[5] {
        1 => Endian::Little,
        2 => Endian::Big,
        d => return Err(format!("unknown ELF data encoding {d}")),
    };

    let (shoff, shentsize, shnum_raw, shstrndx_raw) = if is_64 {
        if data.len() < 64 {
            return Err("truncated ELF64 header".to_string());
        }
        (
            endian.u64(data, 40)? as usize,
            endian.u16(data, 58)? as usize,
            endian.u16(data, 60)? as usize,
            endian.u16(data, 62)? as usize,
        )
    } else {
        (
            endian.u32(data, 32)? as usize,
            endian.u16(data, 46)? as usize,
            endian.u16(data, 48)? as usize,
            endian.u16(data, 50)? as usize,
        )
    };

    if shoff == 0 {
        return Ok(ElfInfo {
            is_64,
            endian,
            shstrndx: 0,
            sections: Vec::new(),
        });
    }

    let min_entsize = if is_64 { 64 } else { 40 };
    if shentsize < min_entsize {
        return Err(format!("invalid ELF section header size {shentsize}"));
    }

    let first_sec = parse_elf_section(data, shoff, is_64, endian)?;
    let shnum = if shnum_raw == 0 {
        first_sec.sh_size
    } else {
        shnum_raw
    };
    let shstrndx = if shstrndx_raw == 0xffff {
        first_sec.sh_link as usize
    } else {
        shstrndx_raw
    };

    let mut sections = Vec::with_capacity(shnum);
    for i in 0..shnum {
        let off = shoff
            .checked_add(
                i.checked_mul(shentsize)
                    .ok_or("ELF section offset overflow")?,
            )
            .ok_or("ELF section offset overflow")?;
        sections.push(parse_elf_section(data, off, is_64, endian)?);
    }

    Ok(ElfInfo {
        is_64,
        endian,
        shstrndx,
        sections,
    })
}

fn parse_elf_section(
    data: &[u8],
    off: usize,
    is_64: bool,
    endian: Endian,
) -> Result<ElfSection, String> {
    if is_64 {
        Ok(ElfSection {
            sh_name: endian.u32(data, off)?,
            sh_type: endian.u32(data, off + 4)?,
            sh_offset: endian.u64(data, off + 24)? as usize,
            sh_size: endian.u64(data, off + 32)? as usize,
            sh_link: endian.u32(data, off + 40)?,
            sh_entsize: endian.u64(data, off + 56)? as usize,
        })
    } else {
        Ok(ElfSection {
            sh_name: endian.u32(data, off)?,
            sh_type: endian.u32(data, off + 4)?,
            sh_offset: endian.u32(data, off + 16)? as usize,
            sh_size: endian.u32(data, off + 20)? as usize,
            sh_link: endian.u32(data, off + 24)?,
            sh_entsize: endian.u32(data, off + 36)? as usize,
        })
    }
}

fn read_cstr(table: &[u8], off: usize) -> String {
    if off >= table.len() {
        return String::new();
    }
    let tail = &table[off..];
    let end = tail.iter().position(|&b| b == 0).unwrap_or(tail.len());
    String::from_utf8_lossy(&tail[..end]).into_owned()
}

fn elf_disallowed_sections(data: &[u8]) -> Result<Vec<String>, String> {
    let info = parse_elf(data)?;
    let shstrtab = info
        .sections
        .get(info.shstrndx)
        .and_then(|s| data.get(s.sh_offset..s.sh_offset.saturating_add(s.sh_size)))
        .unwrap_or(&[]);

    let mut out = Vec::new();
    for s in &info.sections {
        let name = read_cstr(shstrtab, s.sh_name as usize);
        if disallowed_name(&name) || s.sh_type == SHT_LLVM_LTO {
            out.push(name);
        }
    }
    Ok(out)
}

fn elf_defined_globals(data: &[u8]) -> Result<Vec<String>, String> {
    let info = parse_elf(data)?;
    let mut out = Vec::new();
    for s in &info.sections {
        if s.sh_type != SHT_SYMTAB {
            continue;
        }
        let entsize = if s.sh_entsize > 0 {
            s.sh_entsize
        } else if info.is_64 {
            24
        } else {
            16
        };
        let min_ent = if info.is_64 { 24 } else { 16 };
        if entsize < min_ent {
            return Err(format!("invalid ELF symtab entry size {entsize}"));
        }
        let symtab = data
            .get(s.sh_offset..s.sh_offset.saturating_add(s.sh_size))
            .ok_or_else(|| "truncated ELF symtab".to_string())?;
        let strtab_sec = info
            .sections
            .get(s.sh_link as usize)
            .ok_or_else(|| "invalid ELF symtab sh_link".to_string())?;
        let strtab = data
            .get(strtab_sec.sh_offset..strtab_sec.sh_offset.saturating_add(strtab_sec.sh_size))
            .ok_or_else(|| "truncated ELF strtab".to_string())?;

        let count = symtab.len() / entsize;
        for i in 0..count {
            let e = &symtab[i * entsize..(i + 1) * entsize];
            let (st_name, st_info, st_shndx) = if info.is_64 {
                (info.endian.u32(e, 0)?, e[4], info.endian.u16(e, 6)?)
            } else {
                (info.endian.u32(e, 0)?, e[12], info.endian.u16(e, 14)?)
            };
            let bind = st_info >> 4;
            if (bind == STB_GLOBAL || bind == STB_WEAK) && st_shndx != 0 {
                let name = read_cstr(strtab, st_name as usize);
                if !name.is_empty() {
                    out.push(name);
                }
            }
        }
    }
    Ok(out)
}

fn parse_macho_header(data: &[u8]) -> Result<(bool, Endian, u32, usize), String> {
    if data.len() < 28 {
        return Err("truncated Mach-O header".to_string());
    }
    let magic = [data[0], data[1], data[2], data[3]];
    let (is_64, endian) = match magic {
        [0xcf, 0xfa, 0xed, 0xfe] => (true, Endian::Little),
        [0xce, 0xfa, 0xed, 0xfe] => (false, Endian::Little),
        [0xfe, 0xed, 0xfa, 0xcf] => (true, Endian::Big),
        [0xfe, 0xed, 0xfa, 0xce] => (false, Endian::Big),
        _ => return Err("not a thin Mach-O object".to_string()),
    };
    let hdr_size = if is_64 { 32 } else { 28 };
    if data.len() < hdr_size {
        return Err("truncated Mach-O header".to_string());
    }
    let ncmds = endian.u32(data, 16)?;
    Ok((is_64, endian, ncmds, hdr_size))
}

fn read_fixed_cstr(bytes: &[u8]) -> String {
    let end = bytes.iter().position(|&b| b == 0).unwrap_or(bytes.len());
    String::from_utf8_lossy(&bytes[..end]).into_owned()
}

fn macho_disallowed_sections(data: &[u8]) -> Result<Vec<String>, String> {
    let (_, endian, ncmds, mut off) = parse_macho_header(data)?;
    let mut out = Vec::new();
    for _ in 0..ncmds {
        let cmd = endian.u32(data, off)?;
        let cmdsize = endian.u32(data, off + 4)? as usize;
        if cmdsize < 8 || off + cmdsize > data.len() {
            return Err("truncated Mach-O load command".to_string());
        }
        if cmd == LC_SEGMENT_64 {
            if cmdsize < 72 {
                return Err("truncated LC_SEGMENT_64".to_string());
            }
            let segname = read_fixed_cstr(&data[off + 8..off + 24]);
            let nsects = endian.u32(data, off + 64)? as usize;
            if disallowed_segment(&segname) && nsects == 0 {
                return Err(format!("empty LTO segment {segname}"));
            }
            let mut sec_off = off + 72;
            for _ in 0..nsects {
                if sec_off + 80 > off + cmdsize {
                    return Err("truncated Mach-O 64-bit section".to_string());
                }
                let sectname = read_fixed_cstr(&data[sec_off..sec_off + 16]);
                let seg = read_fixed_cstr(&data[sec_off + 16..sec_off + 32]);
                if disallowed_segment(&seg) || disallowed_name(&sectname) {
                    out.push(format!("{seg},{sectname}"));
                }
                sec_off += 80;
            }
        } else if cmd == LC_SEGMENT {
            if cmdsize < 56 {
                return Err("truncated LC_SEGMENT".to_string());
            }
            let segname = read_fixed_cstr(&data[off + 8..off + 24]);
            let nsects = endian.u32(data, off + 48)? as usize;
            if disallowed_segment(&segname) && nsects == 0 {
                return Err(format!("empty LTO segment {segname}"));
            }
            let mut sec_off = off + 56;
            for _ in 0..nsects {
                if sec_off + 68 > off + cmdsize {
                    return Err("truncated Mach-O 32-bit section".to_string());
                }
                let sectname = read_fixed_cstr(&data[sec_off..sec_off + 16]);
                let seg = read_fixed_cstr(&data[sec_off + 16..sec_off + 32]);
                if disallowed_segment(&seg) || disallowed_name(&sectname) {
                    out.push(format!("{seg},{sectname}"));
                }
                sec_off += 68;
            }
        }
        off += cmdsize;
    }
    Ok(out)
}

fn macho_defined_globals(data: &[u8]) -> Result<Vec<String>, String> {
    let (is_64, endian, ncmds, mut off) = parse_macho_header(data)?;
    let mut out = Vec::new();
    for _ in 0..ncmds {
        let cmd = endian.u32(data, off)?;
        let cmdsize = endian.u32(data, off + 4)? as usize;
        if cmdsize < 8 || off + cmdsize > data.len() {
            return Err("truncated Mach-O load command".to_string());
        }
        if cmd == LC_SYMTAB {
            if cmdsize < 24 {
                return Err("truncated LC_SYMTAB".to_string());
            }
            let symoff = endian.u32(data, off + 8)? as usize;
            let nsyms = endian.u32(data, off + 12)? as usize;
            let stroff = endian.u32(data, off + 16)? as usize;
            let strsize = endian.u32(data, off + 20)? as usize;
            let strtab = data
                .get(stroff..stroff.saturating_add(strsize))
                .ok_or_else(|| "truncated Mach-O string table".to_string())?;
            let nlist_size = if is_64 { 16 } else { 12 };
            for i in 0..nsyms {
                let pos = symoff
                    .checked_add(i * nlist_size)
                    .ok_or("Mach-O symtab overflow")?;
                let e = data
                    .get(pos..pos + nlist_size)
                    .ok_or_else(|| "truncated Mach-O nlist".to_string())?;
                let n_strx = endian.u32(e, 0)? as usize;
                let n_type = e[4];
                if (n_type & N_STAB) != 0 {
                    continue;
                }
                let kind = n_type & N_TYPE;
                if (n_type & N_EXT) != 0 && (kind == N_SECT || kind == N_ABS) {
                    let name = read_cstr(strtab, n_strx);
                    if !name.is_empty() {
                        out.push(name);
                    }
                }
            }
        }
        off += cmdsize;
    }
    Ok(out)
}
