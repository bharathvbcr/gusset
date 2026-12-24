use std::ffi::CString;
use std::os::raw::c_char;
use std::panic::{catch_unwind, AssertUnwindSafe};

#[unsafe(no_mangle)]
pub extern "C" fn rs_noop(x: u64) -> u64 {
    std::hint::black_box(x).wrapping_add(1)
}

/// Fixed-cost CPU work, used as the *same* work unit on both sides of the
/// raw-cgo-versus-Gusset comparison.
///
/// The interesting question about Gusset is not what a noop costs — a noop is
/// where any coordination layer looks worst, and no adopter embeds Rust to do
/// nothing. It is the work duration at which the coordination stops mattering.
/// Answering that needs a dial, and it needs both transports to be turning the
/// identical dial: `gusset::pool::diagnostic_dispatch` mode 11 runs this exact
/// loop, so a difference between the two measurements is transport and nothing
/// else.
///
/// Keep this and mode 11 byte-identical if either changes.
#[unsafe(no_mangle)]
pub extern "C" fn rs_spin(iters: u64) -> u64 {
    let mut acc: u64 = 0;
    for i in 0..iters {
        acc = acc.wrapping_add(i.wrapping_mul(i) ^ acc.rotate_left(7));
    }
    std::hint::black_box(acc)
}

/// Batched: sum-and-square each element in place, returns count.
///
/// # Safety
/// `ptr` must be valid for reads and writes of `len` contiguous `u64` values.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_batch(ptr: *mut u64, len: usize) -> u64 {
    let s = unsafe { std::slice::from_raw_parts_mut(ptr, len) };
    let mut acc = 0u64;
    for v in s.iter_mut() {
        *v = v.wrapping_mul(*v).wrapping_add(1);
        acc = acc.wrapping_add(*v);
    }
    acc
}

#[repr(C)]
pub struct FfiStatus {
    pub code: i32,
    pub error_msg: *mut c_char,
}

/// The document's guard, verbatim in spirit (`unwrap` on `CString::new`).
///
/// # Safety
/// `out_status` must be a valid, aligned pointer to an `FfiStatus`.
#[unsafe(no_mangle)]
#[allow(clippy::disallowed_methods)]
pub unsafe extern "C" fn rs_guarded_doc(mode: i32, out_status: *mut FfiStatus) -> u64 {
    let mut out: u64 = 0;
    match catch_unwind(AssertUnwindSafe(|| {
        if mode == 1 {
            panic!("plain panic");
        }
        if mode == 2 {
            panic!("panic with embedded NUL \0 byte");
        }
        42u64
    })) {
        Ok(v) => {
            out = v;
            unsafe {
                (*out_status).code = 0;
                (*out_status).error_msg = std::ptr::null_mut();
            }
        }
        Err(err) => {
            let msg = if let Some(s) = err.downcast_ref::<&str>() {
                *s
            } else if let Some(s) = err.downcast_ref::<String>() {
                s.as_str()
            } else {
                "Unknown Rust panic"
            };
            let raw = CString::new(msg).unwrap().into_raw(); // <- doc's bug
            unsafe {
                (*out_status).code = -1;
                (*out_status).error_msg = raw;
            }
        }
    }
    out
}

/// Frees a C string allocated by `rs_guarded_doc`.
///
/// # Safety
/// `p` must be null or a pointer previously returned via `CString::into_raw`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_free_string(p: *mut c_char) {
    if !p.is_null() {
        drop(unsafe { CString::from_raw(p) });
    }
}

/// Blocking sleep in Rust, used as the raw-cgo twin of Gusset diagnostic mode 9
/// during open-loop deadline storm benchmarks.
#[unsafe(no_mangle)]
pub extern "C" fn rs_sleep_ms(ms: u64) -> u64 {
    std::thread::sleep(std::time::Duration::from_millis(ms));
    ms
}

/// Byte-for-byte echo copy across cgo, used as the raw-cgo baseline for
/// multi-MiB single-shot and chunked streaming pipelines.
///
/// # Safety
/// `src` must be valid for reads of `len` bytes, `dst` must be valid for writes
/// of `len` bytes, and the two regions must not overlap.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn rs_echo_copy(src: *const u8, len: usize, dst: *mut u8) -> usize {
    if len == 0 || src.is_null() || dst.is_null() {
        return 0;
    }
    // SAFETY: Caller upholds the `# Safety` contract that `src` and `dst` are
    // valid, non-overlapping regions of `len` bytes.
    unsafe {
        std::ptr::copy_nonoverlapping(src, dst, len);
    }
    len
}
