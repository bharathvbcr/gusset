/// Fixed-cost CPU work, byte-identical to `bench/seed/rs/src/lib.rs` (`rs_spin`)
/// and `gusset::pool::diagnostic_dispatch` mode 11, compiled to
/// `wasm32-unknown-unknown` for the wazero comparison benchmark.
#[unsafe(no_mangle)]
pub extern "C" fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}
