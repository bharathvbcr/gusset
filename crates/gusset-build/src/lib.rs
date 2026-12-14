//! Build-time code generation and post-build LTO-stripping utilities for Gusset
//! adopter umbrella crates.
//!
//! # Scope
//!
//! `gusset-build` is strictly limited to engine registration shims and
//! cache-busting metadata:
//!
//! - [`Builder`] validates `panic = "unwind"` (R2) and `[lib] name = "gusset"`
//!   with `crate-type = ["staticlib"]` (R14), then generates:
//!   - `#[no_mangle] pub extern "C"` engine init and reset functions wrapped in
//!     `catch_unwind`,
//!   - a matching Go cgo shim with `#cgo noescape` and `#cgo nocallback` (R5)
//!     that passes `gussetvet` with zero manual edits, and
//!   - `exports.txt` for `gussetvet`.
//! - [`ltostrip`] scans, strips, and verifies LLVM bitcode sections in
//!   `libgusset.a` (GO-2026-6853).
//! - [`archive_hash`] writes `zz_gusset_archive_hash.go` so `go build` relinks
//!   automatically after any Rust change without `go build -a`.
//!
//! It does **not** generate general type marshalling or RPC bindings, and never
//! bypasses `gussetseal` for secondary Rust staticlibs (R14).

#![deny(unsafe_code, missing_docs)]

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
compile_error!(
    "gusset-build supports Linux and macOS only (linux-gnu, linux-musl, macos); \
     other targets are refused to match gusset."
);

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod archive_hash;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod ltostrip;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod sha256;

#[cfg(any(target_os = "linux", target_os = "macos"))]
mod codegen {
    use std::collections::BTreeMap;
    use std::env;
    use std::fmt;
    use std::fs;
    use std::io::Write;
    use std::path::{Path, PathBuf};
    use std::process;
    use std::sync::atomic::{AtomicU64, Ordering};

    static TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    /// Error returned by `gusset-build` validation, code generation, or archive operations.
    #[derive(Debug, Clone, PartialEq, Eq)]
    pub enum Error {
        /// Invalid configuration or identifier supplied to [`Builder`].
        Config(String),
        /// Boundary rule validation failed (R2 `panic = "unwind"`, R14 umbrella manifest).
        Validation(String),
        /// Filesystem or subprocess I/O failure.
        Io(String),
        /// Archive parsing, LTO stripping, or post-strip verification failed.
        Strip(String),
    }

    impl fmt::Display for Error {
        fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            match self {
                Self::Config(msg) => write!(f, "gusset-build config error: {msg}"),
                Self::Validation(msg) => write!(f, "gusset-build validation error: {msg}"),
                Self::Io(msg) => write!(f, "gusset-build I/O error: {msg}"),
                Self::Strip(msg) => write!(f, "gusset-build strip error: {msg}"),
            }
        }
    }

    impl std::error::Error for Error {}

    /// Paths written by [`Builder::generate`].
    #[derive(Debug, Clone, PartialEq, Eq)]
    pub struct GeneratedFiles {
        /// Path to the generated Rust exports file (typically `$OUT_DIR/gusset_exports.rs`).
        pub rust_exports: PathBuf,
        /// Path to the generated Go cgo shim, if requested.
        pub go_shim: Option<PathBuf>,
        /// Path to the generated `exports.txt` for `gussetvet`, if requested.
        pub exports_list: Option<PathBuf>,
        /// Exported C symbol name for engine initialization.
        pub init_symbol: String,
        /// Exported C symbol name for engine reset (clear + reinstall).
        pub reset_symbol: String,
    }

    /// Code generator for a Gusset adopter umbrella crate's `build.rs`.
    ///
    /// # Example
    ///
    /// ```no_run
    /// if let Err(err) = gusset_build::Builder::new("myservice")
    ///     .global_engine("crate::make_engine()")
    ///     .go_package("main")
    ///     .go_out("../app/zz_gusset_shim.go")
    ///     .exports_out("../app/exports.txt")
    ///     .generate()
    /// {
    ///     eprintln!("{err}");
    ///     std::process::exit(1);
    /// }
    /// ```
    #[derive(Debug, Clone)]
    pub struct Builder {
        init_symbol: String,
        reset_symbol: String,
        gusset_crate: String,
        global_engine: Option<String>,
        engines: BTreeMap<u32, String>,
        rust_out: Option<PathBuf>,
        go_package: Option<String>,
        go_out: Option<PathBuf>,
        exports_out: Option<PathBuf>,
        manifest_path: Option<PathBuf>,
        panic_strategy: Option<String>,
        emit_cargo_directives: bool,
    }

    impl Builder {
        /// Creates a new builder whose default exported C symbols are
        /// `<prefix>_engine_init` and `<prefix>_engine_reset`.
        pub fn new(prefix: impl Into<String>) -> Self {
            let p = prefix.into();
            Self {
                init_symbol: format!("{p}_engine_init"),
                reset_symbol: format!("{p}_engine_reset"),
                gusset_crate: String::from("gusset_core"),
                global_engine: None,
                engines: BTreeMap::new(),
                rust_out: None,
                go_package: None,
                go_out: None,
                exports_out: None,
                manifest_path: None,
                panic_strategy: None,
                emit_cargo_directives: true,
            }
        }

        /// Overrides the generated C symbol name for engine initialization.
        pub fn init_symbol(mut self, sym: impl Into<String>) -> Self {
            self.init_symbol = sym.into();
            self
        }

        /// Overrides the generated C symbol name for engine reset.
        pub fn reset_symbol(mut self, sym: impl Into<String>) -> Self {
            self.reset_symbol = sym.into();
            self
        }

        /// Sets the Rust identifier used to import the `gusset` crate inside the
        /// umbrella crate. Defaults to `"gusset_core"`, matching `docs/adoption.md`.
        pub fn gusset_crate(mut self, ident: impl Into<String>) -> Self {
            self.gusset_crate = ident.into();
            self
        }

        /// Registers the opcode-0 global engine handler expression passed to
        /// `<gusset_crate>::set_engine_handler(...)`.
        pub fn global_engine(mut self, expr: impl Into<String>) -> Self {
            self.global_engine = Some(expr.into());
            self
        }

        /// Registers a nonzero opcode engine handler expression passed to
        /// `<gusset_crate>::register_engine(opcode, ...)?`.
        ///
        /// Returns an error at [`Builder::generate`] time if `opcode == 0` or if
        /// the same opcode is registered more than once.
        pub fn engine(mut self, opcode: u32, expr: impl Into<String>) -> Result<Self, Error> {
            if opcode == 0 {
                return Err(Error::Config(
                    "opcode 0 is reserved for the global engine; use Builder::global_engine"
                        .to_string(),
                ));
            }
            if self.engines.contains_key(&opcode) {
                return Err(Error::Config(format!(
                    "duplicate engine registration for opcode {opcode}"
                )));
            }
            let e = expr.into();
            if e.trim().is_empty() {
                return Err(Error::Config(format!(
                    "engine expression for opcode {opcode} must not be empty"
                )));
            }
            self.engines.insert(opcode, e);
            Ok(self)
        }

        /// Overrides the output path for the generated Rust exports file.
        /// Defaults to `$OUT_DIR/gusset_exports.rs`.
        pub fn rust_out(mut self, path: impl Into<PathBuf>) -> Self {
            self.rust_out = Some(path.into());
            self
        }

        /// Sets the Go package name for the generated cgo shim.
        pub fn go_package(mut self, pkg: impl Into<String>) -> Self {
            self.go_package = Some(pkg.into());
            self
        }

        /// Sets the output path for the generated Go cgo shim (e.g. `../app/zz_gusset_shim.go`).
        pub fn go_out(mut self, path: impl Into<PathBuf>) -> Self {
            self.go_out = Some(path.into());
            self
        }

        /// Sets the output path for the generated `exports.txt` consumed by `gussetvet`.
        pub fn exports_out(mut self, path: impl Into<PathBuf>) -> Self {
            self.exports_out = Some(path.into());
            self
        }

        /// Overrides the path to the umbrella crate's `Cargo.toml` used for R14 validation.
        /// Defaults to `$CARGO_MANIFEST_DIR/Cargo.toml`.
        pub fn manifest_path(mut self, path: impl Into<PathBuf>) -> Self {
            self.manifest_path = Some(path.into());
            self
        }

        /// Overrides the panic strategy inspected for R2 validation (defaults to `CARGO_CFG_PANIC`).
        pub fn panic_strategy(mut self, strategy: impl Into<String>) -> Self {
            self.panic_strategy = Some(strategy.into());
            self
        }

        /// Disables printing `cargo:rerun-if-*` directives (useful in tests).
        pub fn emit_cargo_directives(mut self, emit: bool) -> Self {
            self.emit_cargo_directives = emit;
            self
        }

        /// Validates R2 and R14 constraints and writes the generated Rust exports,
        /// optional Go cgo shim, and optional `exports.txt`.
        pub fn generate(&self) -> Result<GeneratedFiles, Error> {
            self.validate_r2()?;

            let manifest = match &self.manifest_path {
                Some(p) => p.clone(),
                None => {
                    let dir = env::var("CARGO_MANIFEST_DIR").map_err(|_| {
                        Error::Validation(
                            "CARGO_MANIFEST_DIR is not set; call Builder::manifest_path outside build.rs"
                                .to_string(),
                        )
                    })?;
                    PathBuf::from(dir).join("Cargo.toml")
                }
            };
            validate_umbrella_manifest(&manifest)?;

            if self.emit_cargo_directives {
                println!("cargo:rerun-if-env-changed=CARGO_CFG_PANIC");
                println!("cargo:rerun-if-changed={}", manifest.display());
            }

            validate_c_export_symbol(&self.init_symbol, "init_symbol")?;
            validate_c_export_symbol(&self.reset_symbol, "reset_symbol")?;
            if self.init_symbol == self.reset_symbol {
                return Err(Error::Config(format!(
                    "init_symbol and reset_symbol must be distinct (both are {:?})",
                    self.init_symbol
                )));
            }
            validate_rust_ident(&self.gusset_crate, "gusset_crate")?;

            if let Some(g) = &self.global_engine {
                if g.trim().is_empty() {
                    return Err(Error::Config(
                        "global_engine expression must not be empty".to_string(),
                    ));
                }
            }
            if self.global_engine.is_none() && self.engines.is_empty() {
                return Err(Error::Config(
                    "at least one engine must be registered via global_engine or engine(opcode, expr)"
                        .to_string(),
                ));
            }

            let rust_out = match &self.rust_out {
                Some(p) => p.clone(),
                None => {
                    let out_dir = env::var("OUT_DIR").map_err(|_| {
                        Error::Config(
                            "OUT_DIR is not set; call Builder::rust_out outside build.rs"
                                .to_string(),
                        )
                    })?;
                    PathBuf::from(out_dir).join("gusset_exports.rs")
                }
            };

            let rust_code = self.render_rust_exports();
            write_if_changed(&rust_out, rust_code.as_bytes())?;

            let go_shim = if let Some(go_path) = &self.go_out {
                let pkg = self.go_package.as_deref().ok_or_else(|| {
                    Error::Config("go_package must be set when go_out is configured".to_string())
                })?;
                validate_go_package(pkg)?;
                let go_code = self.render_go_shim(pkg);
                write_if_changed(go_path, go_code.as_bytes())?;
                Some(go_path.clone())
            } else {
                None
            };

            let exports_list = if let Some(exp_path) = &self.exports_out {
                let exports_txt = self.render_exports_txt();
                write_if_changed(exp_path, exports_txt.as_bytes())?;
                Some(exp_path.clone())
            } else {
                None
            };

            Ok(GeneratedFiles {
                rust_exports: rust_out,
                go_shim,
                exports_list,
                init_symbol: self.init_symbol.clone(),
                reset_symbol: self.reset_symbol.clone(),
            })
        }

        fn validate_r2(&self) -> Result<(), Error> {
            let strategy = match &self.panic_strategy {
                Some(s) => Some(s.clone()),
                None => env::var("CARGO_CFG_PANIC").ok(),
            };
            if let Some(s) = strategy {
                if s != "unwind" {
                    return Err(Error::Validation(format!(
                        "R2 violation: gusset requires panic = \"unwind\", found panic = \"{s}\" (which disables the panic firewall)"
                    )));
                }
            }
            Ok(())
        }

        fn render_rust_exports(&self) -> String {
            let mut out = String::new();
            out.push_str("// Code generated by gusset-build; DO NOT EDIT.\n\n");
            out.push_str("fn __gusset_build_install_engines() -> ::std::result::Result<(), ::std::string::String> {\n");
            if let Some(expr) = &self.global_engine {
                out.push_str(&format!(
                    "    {}::set_engine_handler({expr});\n",
                    self.gusset_crate
                ));
            }
            for (opcode, expr) in &self.engines {
                out.push_str(&format!(
                    "    {}::register_engine({opcode}u32, {expr})?;\n",
                    self.gusset_crate
                ));
            }
            out.push_str("    ::std::result::Result::Ok(())\n");
            out.push_str("}\n\n");

            out.push_str(
                "/// Registers the umbrella crate's engine handlers with Gusset.\n\
                 ///\n\
                 /// # Safety\n\
                 /// Call once before submitting work. Safe to call across FFI.\n\
                 #[no_mangle]\n",
            );
            out.push_str(&format!(
                "pub extern \"C\" fn {}() -> i32 {{\n\
                 \x20   let res = ::std::panic::catch_unwind(::std::panic::AssertUnwindSafe(\n\
                 \x20       __gusset_build_install_engines,\n\
                 \x20   ));\n\
                 \x20   match res {{\n\
                 \x20       ::std::result::Result::Ok(::std::result::Result::Ok(())) => 0,\n\
                 \x20       ::std::result::Result::Ok(::std::result::Result::Err(_))\n\
                 \x20       | ::std::result::Result::Err(_) => 1,\n\
                 \x20   }}\n\
                 }}\n\n",
                self.init_symbol
            ));

            out.push_str(
                "/// Clears all registered engine handlers and reinstalls fresh instances.\n\
                 ///\n\
                 /// # Safety\n\
                 /// Call after `Close` on a poisoned handle and before reopening.\n\
                 #[no_mangle]\n",
            );
            out.push_str(&format!(
                "pub extern \"C\" fn {}() -> i32 {{\n\
                 \x20   let res = ::std::panic::catch_unwind(::std::panic::AssertUnwindSafe(|| {{\n\
                 \x20       {}::clear_engine_handlers();\n\
                 \x20       __gusset_build_install_engines()\n\
                 \x20   }}));\n\
                 \x20   match res {{\n\
                 \x20       ::std::result::Result::Ok(::std::result::Result::Ok(())) => 0,\n\
                 \x20       ::std::result::Result::Ok(::std::result::Result::Err(_))\n\
                 \x20       | ::std::result::Result::Err(_) => 1,\n\
                 \x20   }}\n\
                 }}\n",
                self.reset_symbol, self.gusset_crate
            ));
            out
        }

        fn render_go_shim(&self, pkg: &str) -> String {
            format!(
                "// Code generated by gusset-build; DO NOT EDIT.\n\n\
                 package {pkg}\n\n\
                 /*\n\
                 #cgo noescape {init}\n\
                 #cgo nocallback {init}\n\
                 #cgo noescape {reset}\n\
                 #cgo nocallback {reset}\n\
                 int {init}(void);\n\
                 int {reset}(void);\n\
                 */\n\
                 import \"C\"\n\n\
                 import \"errors\"\n\n\
                 // InitEngines registers the Rust engine handlers with Gusset.\n\
                 func InitEngines() error {{\n\
                 \tif C.{init}() != 0 {{\n\
                 \t\treturn errors.New(\"gusset-build: {init} failed\")\n\
                 \t}}\n\
                 \treturn nil\n\
                 }}\n\n\
                 // ResetEngines clears and reinstalls all Rust engine handlers after a poisoned handle.\n\
                 func ResetEngines() error {{\n\
                 \tif C.{reset}() != 0 {{\n\
                 \t\treturn errors.New(\"gusset-build: {reset} failed\")\n\
                 \t}}\n\
                 \treturn nil\n\
                 }}\n",
                init = self.init_symbol,
                reset = self.reset_symbol,
            )
        }

        fn render_exports_txt(&self) -> String {
            format!(
                "# Code generated by gusset-build; DO NOT EDIT.\n\
                 {init}\n\
                 {reset}\n",
                init = self.init_symbol,
                reset = self.reset_symbol,
            )
        }
    }

    /// Validates that `manifest_path` declares `[lib]` with `name = "gusset"` and
    /// `crate-type` containing `"staticlib"` (R14).
    pub fn validate_umbrella_manifest(manifest_path: &Path) -> Result<(), Error> {
        let raw = fs::read_to_string(manifest_path).map_err(|e| {
            Error::Io(format!(
                "failed to read manifest {}: {e}",
                manifest_path.display()
            ))
        })?;

        let mut in_lib = false;
        let mut lib_name: Option<String> = None;
        let mut has_staticlib = false;

        for line in raw.lines() {
            let trimmed = strip_toml_comment(line).trim();
            if trimmed.is_empty() {
                continue;
            }
            if trimmed.starts_with('[') && trimmed.ends_with(']') {
                in_lib = trimmed == "[lib]";
                continue;
            }
            if !in_lib {
                continue;
            }
            if let Some((key, val)) = trimmed.split_once('=') {
                let key = key.trim();
                let val = val.trim();
                if key == "name" {
                    if let Some(parsed) = parse_toml_string(val) {
                        lib_name = Some(parsed);
                    }
                } else if key == "crate-type" || key == "crate_type" {
                    for item in parse_toml_string_array(val) {
                        if item == "staticlib" {
                            has_staticlib = true;
                        }
                    }
                }
            }
        }

        match lib_name.as_deref() {
            Some("gusset") => {}
            Some(other) => {
                return Err(Error::Validation(format!(
                    "R14 violation in {}: [lib] name must be \"gusset\" so Cargo emits libgusset.a, found \"{other}\"",
                    manifest_path.display()
                )));
            }
            None => {
                return Err(Error::Validation(format!(
                    "R14 violation in {}: missing [lib] name = \"gusset\" (cgo links -lgusset against one umbrella libgusset.a)",
                    manifest_path.display()
                )));
            }
        }

        if !has_staticlib {
            return Err(Error::Validation(format!(
                "R14 violation in {}: [lib] crate-type must include \"staticlib\"",
                manifest_path.display()
            )));
        }

        Ok(())
    }

    fn strip_toml_comment(line: &str) -> &str {
        let mut in_double = false;
        let mut in_single = false;
        let mut escaped = false;
        for (idx, ch) in line.char_indices() {
            if escaped {
                escaped = false;
                continue;
            }
            match ch {
                '\\' if in_double => escaped = true,
                '"' if !in_single => in_double = !in_double,
                '\'' if !in_double => in_single = !in_single,
                '#' if !in_double && !in_single => return &line[..idx],
                _ => {}
            }
        }
        line
    }

    fn parse_toml_string(val: &str) -> Option<String> {
        let s = val.trim();
        if s.len() >= 2 && s.starts_with('"') && s.ends_with('"') {
            return Some(s[1..s.len() - 1].to_string());
        }
        if s.len() >= 2 && s.starts_with('\'') && s.ends_with('\'') {
            return Some(s[1..s.len() - 1].to_string());
        }
        None
    }

    fn parse_toml_string_array(val: &str) -> Vec<String> {
        let s = val.trim();
        let inner = match s.strip_prefix('[').and_then(|rest| rest.strip_suffix(']')) {
            Some(i) => i,
            None => return Vec::new(),
        };
        inner.split(',').filter_map(parse_toml_string).collect()
    }

    pub(crate) fn validate_c_export_symbol(sym: &str, label: &str) -> Result<(), Error> {
        if !is_c_ident(sym) {
            return Err(Error::Config(format!(
                "{label} {sym:?} is not a valid C identifier"
            )));
        }
        if sym.starts_with("gusset_") || sym == "gusset" {
            return Err(Error::Validation(format!(
                "R1/R14 violation: {label} {sym:?} must not use the reserved \"gusset_\" prefix"
            )));
        }
        if sym.starts_with("rust_") || sym.starts_with("__") {
            return Err(Error::Validation(format!(
                "R14 violation: {label} {sym:?} must not use a reserved Rust/toolchain prefix"
            )));
        }
        Ok(())
    }

    pub(crate) fn validate_rust_ident(ident: &str, label: &str) -> Result<(), Error> {
        if !is_c_ident(ident) {
            return Err(Error::Config(format!(
                "{label} {ident:?} is not a valid Rust identifier"
            )));
        }
        Ok(())
    }

    pub(crate) fn validate_go_package(pkg: &str) -> Result<(), Error> {
        if !is_c_ident(pkg) {
            return Err(Error::Config(format!(
                "go_package {pkg:?} is not a valid Go package identifier"
            )));
        }
        Ok(())
    }

    fn is_c_ident(s: &str) -> bool {
        let mut chars = s.chars();
        let first = match chars.next() {
            Some(c) => c,
            None => return false,
        };
        if !(first.is_ascii_alphabetic() || first == '_') {
            return false;
        }
        chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
    }

    /// Writes `data` to `path` atomically (temp file + rename), skipping the write
    /// if `path` already has identical bytes.
    pub(crate) fn write_if_changed(path: &Path, data: &[u8]) -> Result<(), Error> {
        if let Ok(existing) = fs::read(path) {
            if existing == data {
                return Ok(());
            }
        }
        if let Some(parent) = path.parent() {
            if !parent.as_os_str().is_empty() {
                fs::create_dir_all(parent).map_err(|e| {
                    Error::Io(format!(
                        "failed to create parent directory {}: {e}",
                        parent.display()
                    ))
                })?;
            }
        }
        let dir = path
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .unwrap_or_else(|| Path::new("."));
        let base = path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("gusset_build");
        let n = TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
        let tmp_path = dir.join(format!(".{base}.{}.{n}.tmp", process::id()));

        let write_result = (|| -> Result<(), Error> {
            let mut file = fs::File::create(&tmp_path).map_err(|e| {
                Error::Io(format!(
                    "failed to create temp file {}: {e}",
                    tmp_path.display()
                ))
            })?;
            file.write_all(data).map_err(|e| {
                Error::Io(format!(
                    "failed to write temp file {}: {e}",
                    tmp_path.display()
                ))
            })?;
            file.sync_all().map_err(|e| {
                Error::Io(format!(
                    "failed to sync temp file {}: {e}",
                    tmp_path.display()
                ))
            })?;
            drop(file);
            fs::rename(&tmp_path, path).map_err(|e| {
                Error::Io(format!(
                    "failed to rename {} to {}: {e}",
                    tmp_path.display(),
                    path.display()
                ))
            })?;
            Ok(())
        })();

        if write_result.is_err() {
            let _ = fs::remove_file(&tmp_path);
        }
        write_result
    }
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub use codegen::{validate_umbrella_manifest, Builder, Error, GeneratedFiles};

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub(crate) use codegen::{validate_go_package, write_if_changed};
