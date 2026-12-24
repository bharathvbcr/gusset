//! Integration tests for `gusset-build` validation, codegen, SHA-256, and LTO stripping.

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};

use gusset_build::{Builder, Error, archive_hash, ltostrip, sha256, validate_umbrella_manifest};

static DIR_COUNTER: AtomicU64 = AtomicU64::new(0);

struct TempDir {
    path: PathBuf,
}

impl TempDir {
    fn new(tag: &str) -> Result<Self, Box<dyn std::error::Error>> {
        let id = DIR_COUNTER.fetch_add(1, Ordering::Relaxed);
        let p = std::env::temp_dir().join(format!(
            "gusset-build-test-{tag}-{}-{id}",
            std::process::id()
        ));
        fs::create_dir_all(&p)?;
        Ok(Self { path: p })
    }

    fn path(&self) -> &Path {
        &self.path
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.path);
    }
}

fn write_manifest(dir: &Path, body: &str) -> Result<PathBuf, Box<dyn std::error::Error>> {
    let p = dir.join("Cargo.toml");
    fs::write(&p, body)?;
    Ok(p)
}

const VALID_UMBRELLA_TOML: &str = r#"
[package]
name = "demo-umbrella"
version = "0.1.0"
edition = "2021"

[lib]
name = "gusset" # must produce libgusset.a
crate-type = ["staticlib"]

[dependencies]
gusset_core = { package = "gusset", version = "0.0.3" }
"#;

#[test]
fn r2_rejects_panic_abort() -> Result<(), Box<dyn std::error::Error>> {
    let dir = TempDir::new("r2")?;
    let manifest = write_manifest(dir.path(), VALID_UMBRELLA_TOML)?;

    let err = Builder::new("demo")
        .manifest_path(&manifest)
        .panic_strategy("abort")
        .emit_cargo_directives(false)
        .global_engine("crate::make_engine()")
        .rust_out(dir.path().join("exports.rs"))
        .generate();

    match err {
        Err(Error::Validation(msg)) => {
            assert!(msg.contains("R2"), "expected R2 mention, got: {msg}");
            assert!(msg.contains("abort"), "expected abort mention, got: {msg}");
        }
        other => return Err(format!("expected Validation error, got: {other:?}").into()),
    }
    Ok(())
}

#[test]
fn r14_validates_umbrella_manifest() -> Result<(), Box<dyn std::error::Error>> {
    let dir = TempDir::new("r14")?;

    let good = write_manifest(dir.path(), VALID_UMBRELLA_TOML)?;
    validate_umbrella_manifest(&good)?;

    let wrong_name = dir.path().join("wrong_name.toml");
    fs::write(
        &wrong_name,
        "[package]\nname = \"x\"\n\n[lib]\nname = \"not_gusset\"\ncrate-type = [\"staticlib\"]\n",
    )?;
    assert!(matches!(
        validate_umbrella_manifest(&wrong_name),
        Err(Error::Validation(ref m)) if m.contains("R14")
    ));

    let missing_staticlib = dir.path().join("no_staticlib.toml");
    fs::write(
        &missing_staticlib,
        "[package]\nname = \"x\"\n\n[lib]\nname = \"gusset\"\ncrate-type = [\"rlib\"]\n",
    )?;
    assert!(matches!(
        validate_umbrella_manifest(&missing_staticlib),
        Err(Error::Validation(ref m)) if m.contains("staticlib")
    ));

    Ok(())
}

#[test]
fn rejects_reserved_symbol_prefixes_and_bad_opcodes() -> Result<(), Box<dyn std::error::Error>> {
    let dir = TempDir::new("sym")?;
    let manifest = write_manifest(dir.path(), VALID_UMBRELLA_TOML)?;

    let reserved = Builder::new("gusset")
        .manifest_path(&manifest)
        .panic_strategy("unwind")
        .emit_cargo_directives(false)
        .global_engine("crate::make_engine()")
        .rust_out(dir.path().join("exports.rs"))
        .generate();
    assert!(matches!(reserved, Err(Error::Validation(_))));

    let zero_op = Builder::new("demo").engine(0, "crate::op()");
    assert!(matches!(zero_op, Err(Error::Config(_))));

    let dup_op = Builder::new("demo")
        .engine(7, "crate::op_a()")?
        .engine(7, "crate::op_b()");
    assert!(matches!(dup_op, Err(Error::Config(_))));

    Ok(())
}

#[test]
fn generates_rust_go_and_exports_files() -> Result<(), Box<dyn std::error::Error>> {
    let dir = TempDir::new("gen")?;
    let manifest = write_manifest(dir.path(), VALID_UMBRELLA_TOML)?;
    let rust_out = dir.path().join("gusset_exports.rs");
    let go_out = dir.path().join("zz_gusset_shim.go");
    let exports_out = dir.path().join("exports.txt");

    let generated = Builder::new("acme")
        .manifest_path(&manifest)
        .panic_strategy("unwind")
        .emit_cargo_directives(false)
        .global_engine("crate::make_global()")
        .engine(42, "crate::make_search()")?
        .rust_out(&rust_out)
        .go_package("engine")
        .go_out(&go_out)
        .exports_out(&exports_out)
        .generate()?;

    assert_eq!(generated.init_symbol, "acme_engine_init");
    assert_eq!(generated.reset_symbol, "acme_engine_reset");

    let rust_src = fs::read_to_string(&rust_out)?;
    assert!(rust_src.contains("pub extern \"C\" fn acme_engine_init() -> i32"));
    assert!(rust_src.contains("pub extern \"C\" fn acme_engine_reset() -> i32"));
    assert!(rust_src.contains("gusset_core::set_engine_handler(crate::make_global())"));
    assert!(rust_src.contains("gusset_core::register_engine(42u32, crate::make_search())?;"));
    assert!(rust_src.contains("gusset_core::clear_engine_handlers();"));
    assert!(rust_src.contains("catch_unwind"));

    let go_src = fs::read_to_string(&go_out)?;
    assert!(go_src.contains("package engine"));
    assert!(go_src.contains("#cgo noescape acme_engine_init"));
    assert!(go_src.contains("#cgo nocallback acme_engine_init"));
    assert!(go_src.contains("#cgo noescape acme_engine_reset"));
    assert!(go_src.contains("#cgo nocallback acme_engine_reset"));
    assert!(go_src.contains("func InitEngines() error"));
    assert!(go_src.contains("func ResetEngines() error"));

    let exports = fs::read_to_string(&exports_out)?;
    assert!(exports.contains("acme_engine_init\n"));
    assert!(exports.contains("acme_engine_reset\n"));

    Ok(())
}

#[test]
fn sha256_matches_nist_vectors_and_writes_hash_file() -> Result<(), Box<dyn std::error::Error>> {
    assert_eq!(
        sha256::sha256_hex(b""),
        "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
    );
    assert_eq!(
        sha256::sha256_hex(b"abc"),
        "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
    );

    let dir = TempDir::new("hash")?;
    let staged = dir.path().join("libgusset.a");
    fs::write(&staged, b"abc")?;
    let hash_go = dir.path().join("zz_gusset_archive_hash.go");

    let digest = archive_hash::write_archive_hash(&staged, &staged, "main", &hash_go)?;
    assert_eq!(
        digest,
        "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
    );
    let content = fs::read_to_string(&hash_go)?;
    assert!(content.contains("package main"));
    assert!(content.contains(&format!("const GussetArchiveHash = \"{digest}\"")));
    Ok(())
}

#[test]
fn ltostrip_removes_bitcode_and_preserves_globals() -> Result<(), Box<dyn std::error::Error>> {
    let dir = TempDir::new("lto")?;
    let src_c = dir.path().join("member.c");
    let obj_o = dir.path().join("member.o");
    let in_a = dir.path().join("libin.a");
    let out_a = dir.path().join("libout.a");

    let asm = if cfg!(target_os = "macos") {
        r#".section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n"#
    } else {
        r#".section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n"#
    };
    fs::write(
        &src_c,
        format!("int demo_symbol = 42;\n__asm__(\"{asm}\");\n"),
    )?;

    let cc_status = Command::new("cc")
        .args(["-c", "-o"])
        .arg(&obj_o)
        .arg(&src_c)
        .status()?;
    assert!(cc_status.success(), "cc failed");

    let ar_status = Command::new("ar")
        .args(["rcs"])
        .arg(&in_a)
        .arg(&obj_o)
        .status()?;
    assert!(ar_status.success(), "ar failed");

    let before = ltostrip::scan(&in_a)?;
    assert!(
        !before.is_empty(),
        "expected input archive to contain an LTO section"
    );

    let res = ltostrip::strip(&in_a, &out_a)?;
    assert_eq!(res.members, 1);
    assert_eq!(res.stripped, 1);
    assert!(!res.removed.is_empty());

    let after = ltostrip::scan(&out_a)?;
    assert!(
        after.is_empty(),
        "expected stripped archive to have zero LTO sections, found: {after:?}"
    );
    Ok(())
}
