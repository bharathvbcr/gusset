use std::env;

include!("allocator_probe.rs");

fn main() {
    println!("cargo::rustc-check-cfg=cfg(kani)");

    // R2: Ensure panic strategy is "unwind". Abort silently disables the panic firewall.
    // Kani compiles harnesses with -C panic=abort for formal verification only.
    if env::var_os("CARGO_CFG_KANI").is_none() {
        if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
            if panic_strategy == "abort" {
                panic!(
                    "gusset requires panic = 'unwind'. Found panic = 'abort', which disables the panic firewall (R2)."
                );
            }
        }
    }

    probe_allocator_api();
}
