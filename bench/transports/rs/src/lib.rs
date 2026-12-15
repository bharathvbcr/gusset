//! Deterministic Rust workload shared across every Go-to-Rust transport arm:
//! raw cgo, purego (cdylib), Gusset (diagnostic mode 11), wazero (wasm32),
//! and persistent Unix-domain socket IPC.

/// Fixed-cost deterministic integer loop, byte-identical to `rs_spin` in
/// `bench/seed/rs` and `gusset::pool::diagnostic_dispatch` mode 11.
#[inline(never)]
pub fn spin_work(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}

/// C ABI / WebAssembly export used by raw cgo, purego, and wazero.
#[no_mangle]
pub extern "C" fn tb_spin(iters: u64) -> u64 {
    spin_work(iters)
}
