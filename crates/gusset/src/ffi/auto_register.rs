//! Weak default symbol for `gusset::export_engines!` link-time registration.
//!
//! This lives in its own module so that in non-LTO debug builds (multiple CGUs)
//! it compiles into a separate object file from `ffi::mod` (which defines
//! `gusset_init`). When an adopter's umbrella staticlib invokes
//! `gusset::export_engines!`, its object file appears earlier in `libgusset.a`
//! and provides a strong definition of `__gusset_exported_engines_init`, which
//! overrides this weak null stub in both debug and fat-LTO release builds.
//!
//! When `gusset` is built standalone (with no umbrella crate), the linker
//! resolves `__gusset_exported_engines_init` to this weak zero word, and
//! `gusset_init` skips auto-registration cleanly.

#![allow(unsafe_code)]

#[cfg(all(not(miri), target_os = "linux"))]
core::arch::global_asm!(
    ".weak __gusset_exported_engines_init",
    ".section .data.rel.ro,\"aw\",@progbits",
    ".balign 8",
    "__gusset_exported_engines_init:",
    ".quad 0",
);

#[cfg(all(not(miri), target_os = "macos"))]
core::arch::global_asm!(
    ".weak_definition ___gusset_exported_engines_init",
    ".globl ___gusset_exported_engines_init",
    ".section __DATA,__const",
    ".balign 8",
    "___gusset_exported_engines_init:",
    ".quad 0",
);
