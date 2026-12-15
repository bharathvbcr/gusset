# gusset-build

Build-time code generation and post-build archive staging for [Gusset](https://github.com/bharathvbcr/gusset) adopter umbrella crates.

## Scope

`gusset-build` is strictly limited to engine registration shims and cache-busting metadata:

- **`build.rs` API (`gusset_build::Builder`)**:
  - Validates `panic = "unwind"` (R2) and `[lib] name = "gusset"` with `staticlib` (R14).
  - Generates `#[no_mangle] pub extern "C"` engine init and reset functions wrapped in `catch_unwind`.
  - Generates a matching Go cgo shim with `#cgo noescape` and `#cgo nocallback` (R5) that passes `gussetvet` with zero manual edits.
  - Generates `exports.txt` for `gussetvet`.
- **Companion CLI (`cargo-gusset-build`)**:
  - Wraps `cargo build --release` (because `build.rs` executes before `staticlib` linking completes).
  - Strips LLVM bitcode sections from `libgusset.a` (GO-2026-6853) and verifies every archive member and defined global symbol remains intact.
  - Stages the stripped `libgusset.a` into a clean local directory.
  - Updates `zz_gusset_archive_hash.go` so `go build` relinks automatically after any Rust change without `go build -a`.

It does **not** generate general type marshalling or RPC bindings, and never bypasses `gussetseal` for secondary Rust staticlibs (R14).
