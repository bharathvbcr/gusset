//! Fixed-cost CPU spin loop compiled as both a native `cdylib` (for `purego`
//! dynamic FFI) and a `wasm32-unknown-unknown` module (for `wazero`).
//!
//! Keep this loop byte-identical to `bench/seed/rs/src/lib.rs` (`rs_spin`) and
//! `crates/gusset/src/pool/mod.rs` (diagnostic mode 11) so measured differences
//! reflect transport and runtime overhead only.

#[no_mangle]
pub extern "C" fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}
