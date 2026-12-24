use std::env;

fn main() {
    println!("cargo::rustc-check-cfg=cfg(kani)");
    println!("cargo::rustc-check-cfg=cfg(loom)");

    // Let unsupported targets (such as wasm32, which defaults to panic=abort)
    // reach lib.rs so rustc emits the declared platform compile_error! instead
    // of failing in build.rs with an R2 panic-strategy error.
    let target_os = env::var("CARGO_CFG_TARGET_OS").unwrap_or_default();
    if target_os != "linux" && target_os != "macos" {
        return;
    }

    // R2 (defense-in-depth): Reject target-level panic = "abort" early in build.rs.
    // Cargo does not propagate profile-level panic overrides (such as
    // CARGO_PROFILE_RELEASE_PANIC=abort or `[profile.release] panic = "abort"`) into
    // CARGO_CFG_PANIC; crates/gusset/src/lib.rs holds the authoritative
    // `#[cfg(not(panic = "unwind"))]` compile_error! gate.
    // Kani compiles harnesses with -C panic=abort for formal verification only.
    if env::var_os("CARGO_CFG_KANI").is_none() {
        if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
            if panic_strategy != "unwind" {
                panic!(
                    "gusset requires panic = 'unwind'. Found panic = '{panic_strategy}', which disables the panic firewall (R2)."
                );
            }
        }
    }

    // `std::alloc::Allocator` is always available under `rust-version = "1.100"`.
    // Keep publishing `DEP_GUSSET_ALLOCATOR_API=1` (via `links = "gusset"`) so
    // downstream crates that still check it keep building with it enabled.
    println!("cargo::metadata=allocator_api=1");
}
