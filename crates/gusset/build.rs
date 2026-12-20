use std::env;

include!("allocator_probe.rs");

fn main() {
    // R2: Ensure panic strategy is "unwind". Abort silently disables the panic firewall.
    // Kani compiles with panic = "abort" to model panics as verification failures.
    if env::var("CARGO_CFG_KANI").is_err() {
        if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
            if panic_strategy == "abort" {
                panic!(
                    "gusset requires panic = 'unwind'. Found panic = 'abort', which disables the panic firewall (R2)."
                );
            }
        }
    }

    println!("cargo::rustc-check-cfg=cfg(kani)");
    probe_allocator_api();
}
