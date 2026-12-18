//! Low-level system interfaces: stack protection, completion wake handles, and buffer allocation (R8, R16).
#![allow(unsafe_code)]

use crate::alloc::BufferAlloc;
use crate::alloc::{count_buffer_alloc, count_buffer_dealloc, BUFFER_ALIGN};
use std::alloc::{GlobalAlloc, Layout, System};

#[cfg(unix)]
mod unix;
#[cfg(unix)]
pub use unix::*;

#[cfg(windows)]
mod windows;
#[cfg(windows)]
pub use windows::*;

/// OS wake handle passed across ABI v3 (`uintptr_t` in C).
///
/// On Unix this carries a non-negative file descriptor (`0..=i32::MAX`) for the
/// write end of a pipe. On Windows it carries a Win32 `HANDLE` for the write
/// end of a named pipe.
pub type WakeHandle = usize;

/// Sentinel value indicating no wake handle is owned by a `Handle`.
///
/// Equals `usize::MAX`, which is invalid on both Unix (outside `0..=i32::MAX`)
/// and Windows (`INVALID_HANDLE_VALUE`).
pub const INVALID_WAKE_HANDLE: WakeHandle = usize::MAX;

/// Hard ceiling on a single Rust-owned buffer.
///
/// `NewBuffer` and take-side promotion feed a caller-controlled length into the
/// allocator. An unbounded length is an unbounded address-space request. 1 GiB
/// is well above the 200 MiB memlimit assertion and the 64 KiB egress benches;
/// anything larger belongs in Phase 4 isolation, not in-process.
pub const MAX_BUFFER_BYTES: usize = 1 << 30;

/// Refuses a zero or oversized buffer length without touching the allocator.
pub fn check_buffer_len(len: usize) -> std::result::Result<(), String> {
    if len == 0 {
        return Err("buffer length must be greater than zero".to_string());
    }
    if len > MAX_BUFFER_BYTES {
        return Err(format!(
            "buffer length {} exceeds maximum {} bytes",
            len, MAX_BUFFER_BYTES
        ));
    }
    Ok(())
}

/// Raw buffer allocated in Rust memory with 64-byte alignment (R16).
///
/// `len` is what Go sees; `layout.size()` is what was allocated. They differ only
/// for an adopted `BufferAlloc` vector, whose spare capacity is kept rather
/// than paid for with a shrinking realloc.
#[derive(Debug)]
pub struct RawBuffer {
    ptr: *mut u8,
    len: usize,
    layout: Layout,
}

unsafe impl Send for RawBuffer {}
unsafe impl Sync for RawBuffer {}

impl RawBuffer {
    /// Allocates 64-byte aligned memory.
    ///
    /// Zero-filled. `NewBuffer` hands this memory to Go, and an engine may
    /// return a buffer it allocated without writing every byte; uninitialized
    /// memory there exposed whatever the process last freed at that address
    /// (a previous request's payload, a key) to a caller that never wrote it.
    /// Go's own `make` zeroes, so callers reasonably assumed this did too.
    pub fn allocate(len: usize) -> std::result::Result<Self, String> {
        Self::allocate_with(len, true)
    }

    fn allocate_with(len: usize, zeroed: bool) -> std::result::Result<Self, String> {
        check_buffer_len(len)?;
        let layout = Layout::from_size_align(len, BUFFER_ALIGN)
            .map_err(|e| format!("invalid layout: {}", e))?;
        // System, not the global allocator: buffer memory is counted by Gusset
        // alone (see count_buffer_alloc), so it must not also pass through an
        // installed Counting.
        let ptr = unsafe {
            if zeroed {
                System.alloc_zeroed(layout)
            } else {
                System.alloc(layout)
            }
        };
        if ptr.is_null() {
            return Err("allocation failed".to_string());
        }
        count_buffer_alloc(len);
        Ok(Self { ptr, len, layout })
    }

    /// Copies `src` into a newly allocated buffer.
    ///
    /// Used to promote a large `JobResult::Ok` onto a `Buffer` on the worker
    /// thread so `gusset_take` is a pointer return rather than a memcpy on the
    /// cgo thread (R16 egress).
    pub fn from_bytes(src: &[u8]) -> std::result::Result<Self, String> {
        // Every byte is overwritten below, so zeroing first would be waste.
        let buf = Self::allocate_with(src.len(), false)?;
        unsafe {
            std::ptr::copy_nonoverlapping(src.as_ptr(), buf.ptr, src.len());
        }
        Ok(buf)
    }

    /// Takes ownership of a `Vec<u8, BufferAlloc>` without copying its bytes.
    ///
    /// The vector's memory was allocated by `BufferAlloc` as
    /// `(capacity, BUFFER_ALIGN)` from `System` and counted once — exactly what
    /// [`RawBuffer::allocate`] does — so `Drop` below frees and uncounts it with
    /// the same layout and the accounting stays balanced.
    ///
    /// Hands the vector back when it cannot be adopted as-is: empty (possibly a
    /// dangling pointer), over [`MAX_BUFFER_BYTES`], or not 64-byte aligned.
    /// The last can only happen if unsafe engine code built the vector with
    /// `Vec::from_raw_parts_in` over foreign memory; refusing it keeps Go's
    /// alignment guarantee and keeps a mismatched layout away from `dealloc`.
    pub fn adopt(v: Vec<u8, BufferAlloc>) -> std::result::Result<Self, Vec<u8, BufferAlloc>> {
        // Capacity is capped as well as length: a 1-byte result in a 4 GiB
        // allocation would otherwise pin 4 GiB for as long as Go holds it.
        // Refused here, the caller copies the bytes out and frees the rest.
        if v.is_empty() || v.len() > MAX_BUFFER_BYTES || v.capacity() > MAX_BUFFER_BYTES {
            return Err(v);
        }
        if !(v.as_ptr() as usize).is_multiple_of(BUFFER_ALIGN) {
            return Err(v);
        }
        let layout = match Layout::from_size_align(v.capacity(), BUFFER_ALIGN) {
            Ok(l) => l,
            Err(_) => return Err(v),
        };
        // BufferAlloc is a zero-sized Copy type, so forgetting the vector forgets
        // nothing but the allocation this RawBuffer now owns.
        let mut v = std::mem::ManuallyDrop::new(v);
        Ok(Self {
            ptr: v.as_mut_ptr(),
            len: v.len(),
            layout,
        })
    }

    /// Returns the raw pointer.
    pub fn as_mut_ptr(&self) -> *mut u8 {
        self.ptr
    }

    /// Returns a slice view of the buffer memory.
    pub fn as_slice(&self) -> &[u8] {
        unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
    }

    /// Returns the byte length.
    pub fn len(&self) -> usize {
        self.len
    }

    /// Checks if the buffer is empty.
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }
}

impl Drop for RawBuffer {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe {
                System.dealloc(self.ptr, self.layout);
            }
            count_buffer_dealloc(self.layout.size());
        }
    }
}

/// How long a stalled completion write waits before `write_completion`
/// (pool/completion.rs) logs that the reader is stuck.
///
/// It is a log threshold, not a give-up: `write_completion` retries until the
/// write lands, the handle closes, or the pipe reports a hard error.
pub(crate) const WRITE_TICKET_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(10);

/// Upper bound on the backoff sleep between retries on a full pipe.
pub(crate) const WRITE_TICKET_MAX_BACKOFF: std::time::Duration =
    std::time::Duration::from_millis(8);

/// How long a short write may stay stuck, with no further byte accepted, before
/// the record is reported torn. Generous on purpose: it only decides when to
/// give up on a reader that has stopped, and a slow one must never qualify.
///
/// On a real pipe this is unreachable: records are at most 64 bytes, under
/// `PIPE_BUF`, so the kernel writes them whole or not at all, and `open` now
/// refuses any descriptor that is not a pipe. It stays for a descriptor that
/// is not (tests hand in a socketpair) so a stuck one cannot hang a worker.
pub(crate) const TORN_WRITE_DEADLINE: std::time::Duration = std::time::Duration::from_secs(2);

/// Sum of the squares of up to 4096 bytes, which fits in a `u32`
/// (4096 * 255^2 < 2^32), on the widest vector unit this CPU has.
///
/// Function multiversioning. The crate is built for the baseline target
/// (x86-64 means SSE2, 128-bit vectors), so LLVM vectorizes the plain loop
/// only that far, while Go's `simd` package picks AVX2 or AVX-512 at run
/// time. The same loop compiled under `#[target_feature]` and chosen by
/// `is_x86_feature_detected!` (one cached load per call) ran the diagnostic
/// kernel's 1 MiB case in 57 us instead of 148 us on an AVX-512 host: the
/// speed of a `-C target-cpu=native` build without giving up portability.
/// `docs/adoption.md` shows the pattern for an engine's own kernels.
pub fn sum_squares_chunk(chunk: &[u8]) -> u32 {
    debug_assert!(chunk.len() <= 4096);
    #[cfg(target_arch = "x86_64")]
    {
        if std::is_x86_feature_detected!("avx512bw") {
            // SAFETY: the CPU reports AVX-512BW (and so AVX-512F).
            return unsafe { sum_squares_avx512(chunk) };
        }
        if std::is_x86_feature_detected!("avx2") {
            // SAFETY: the CPU reports AVX2.
            return unsafe { sum_squares_avx2(chunk) };
        }
    }
    sum_squares_portable(chunk)
}

#[inline(always)]
fn sum_squares_portable(chunk: &[u8]) -> u32 {
    chunk.iter().map(|&b| (b as u32) * (b as u32)).sum()
}

#[cfg(target_arch = "x86_64")]
#[target_feature(enable = "avx2")]
fn sum_squares_avx2(chunk: &[u8]) -> u32 {
    sum_squares_portable(chunk)
}

#[cfg(target_arch = "x86_64")]
#[target_feature(enable = "avx512f,avx512bw")]
fn sum_squares_avx512(chunk: &[u8]) -> u32 {
    sum_squares_portable(chunk)
}

#[cfg(test)]
mod kernel_tests {
    use super::*;

    #[test]
    fn every_variant_matches_the_portable_loop() {
        let mut state = 0x9E37_79B9_7F4A_7C15u64;
        for len in [0usize, 1, 15, 16, 31, 32, 63, 64, 65, 127, 1000, 4095, 4096] {
            let data: Vec<u8> = (0..len)
                .map(|_| {
                    state ^= state << 13;
                    state ^= state >> 7;
                    state ^= state << 17;
                    state as u8
                })
                .collect();
            let want = sum_squares_portable(&data);
            assert_eq!(sum_squares_chunk(&data), want, "dispatch len={len}");
            #[cfg(target_arch = "x86_64")]
            {
                if std::is_x86_feature_detected!("avx2") {
                    assert_eq!(unsafe { sum_squares_avx2(&data) }, want, "avx2 len={len}");
                }
                if std::is_x86_feature_detected!("avx512bw") {
                    assert_eq!(
                        unsafe { sum_squares_avx512(&data) },
                        want,
                        "avx512 len={len}"
                    );
                }
            }
        }
    }
}
