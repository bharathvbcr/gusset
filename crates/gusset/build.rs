use std::env;

fn main() {
    // R2: Ensure panic strategy is "unwind". Anything else silently disables the panic firewall.
    if let Ok(panic_strategy) = env::var("CARGO_CFG_PANIC") {
        if panic_strategy != "unwind" {
            panic!(
                "gusset requires panic = 'unwind'. Found panic = '{panic_strategy}', which disables the panic firewall (R2)."
            );
        }
    }

    // `std::alloc::Allocator` is always available under `rust-version = "1.100"`.
    // Keep publishing `DEP_GUSSET_ALLOCATOR_API=1` (via `links = "gusset"`) so
    // downstream crates that still check it keep building with it enabled.
    println!("cargo::metadata=allocator_api=1");
}
