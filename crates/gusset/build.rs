use std::env;

include!("allocator_probe.rs");

fn main() {
    // R2 (defense-in-depth): Reject target-level panic = "abort" early in build.rs.
    // Cargo does not propagate profile-level panic overrides (such as
    // CARGO_PROFILE_RELEASE_PANIC=abort or `[profile.release] panic = "abort"`) into
    // CARGO_CFG_PANIC; crates/gusset/src/lib.rs holds the authoritative
    // `#[cfg(not(panic = "unwind"))]` compile_error! gate.
    if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
        if panic_strategy == "abort" {
            panic!(
                "gusset requires panic = 'unwind'. Found panic = 'abort', which disables the panic firewall (R2)."
            );
        }
    }

    probe_allocator_api();
}
