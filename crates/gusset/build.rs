use std::env;

include!("allocator_probe.rs");

fn main() {
    // R2: Ensure panic strategy is strictly "unwind". Any non-unwinding strategy
    // (such as "abort" or "abort,immediate-abort") disables the panic firewall.
    if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
        if panic_strategy != "unwind" {
            panic!(
                "gusset requires panic = 'unwind'. Found panic = '{panic_strategy}', which disables the panic firewall (R2)."
            );
        }
    }

    probe_allocator_api();
}
