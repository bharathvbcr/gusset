/// Fixed-cost CPU work, byte-identical to `rs_spin` in `bench/seed/rs/src/lib.rs`
/// and diagnostic mode 11 in `gusset::pool::diagnostic_dispatch`.
///
/// Compiled both as a native `cdylib` (for `purego`) and as a
/// `wasm32-unknown-unknown` module (for `wazero`), so every transport baseline
/// runs the exact same loop.
#[unsafe(no_mangle)]
pub extern "C" fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}
