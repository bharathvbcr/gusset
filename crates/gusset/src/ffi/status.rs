//! FfiStatus and status code definitions for cross-boundary error handling.

use static_assertions::{assert_eq_align, assert_eq_size};
use std::ptr;

/// FFI operation succeeded.
pub const FFI_OK: i32 = 0;
/// Generic error reported by engine.
pub const FFI_ERR: i32 = 1;
/// Rust panic caught by firewall (handle is poisoned).
pub const FFI_PANIC: i32 = 2;
/// Handle is poisoned due to a previous caught panic; all calls fail fast.
pub const FFI_POISONED: i32 = 3;
/// Invalid argument passed across boundary (e.g. invalid UTF-8, null pointer).
pub const FFI_BAD_ARG: i32 = 4;

/// ABI status struct returned across FFI (R3).
///
/// Strings and buffers cross as `(ptr, len)`. No CString and no NUL termination.
#[repr(C)]
pub struct FfiStatus {
    /// Return code: FFI_OK, FFI_ERR, FFI_PANIC, FFI_POISONED, or FFI_BAD_ARG.
    pub code: i32,
    /// Pointer to UTF-8 error or panic message allocated by Rust.
    pub msg: *mut u8,
    /// Byte length of message.
    pub msg_len: usize,
    /// Static string pointer to source file where error or panic occurred.
    pub file: *const u8,
    /// Byte length of file name.
    pub file_len: usize,
    /// Source line number where error or panic occurred.
    pub line: u32,
}

#[cfg(target_pointer_width = "64")]
assert_eq_size!(FfiStatus, [u8; 48]);
assert_eq_align!(FfiStatus, usize);

impl FfiStatus {
    /// Constructs an empty OK status.
    pub fn ok() -> Self {
        Self {
            code: FFI_OK,
            msg: ptr::null_mut(),
            msg_len: 0,
            file: ptr::null(),
            file_len: 0,
            line: 0,
        }
    }

    /// Constructs an error status with an allocated message buffer.
    pub fn new_err(code: i32, msg: &[u8], file: *const u8, file_len: usize, line: u32) -> Self {
        if msg.is_empty() {
            Self {
                code,
                msg: ptr::null_mut(),
                msg_len: 0,
                file,
                file_len,
                line,
            }
        } else {
            let boxed = msg.to_vec().into_boxed_slice();
            let msg_len = boxed.len();
            let msg = Box::into_raw(boxed) as *mut u8;
            Self {
                code,
                msg,
                msg_len,
                file,
                file_len,
                line,
            }
        }
    }

    /// Constructs a BAD_ARG error status, with no source location.
    ///
    /// Only a caught panic carries a location. This and [`FfiStatus::poisoned`]
    /// used to name `ffi.rs` and `handle.rs` — files the crate does not have —
    /// at this module's own line, and Go printed that to users.
    pub fn bad_arg(msg: &str) -> Self {
        Self::new_err(FFI_BAD_ARG, msg.as_bytes(), ptr::null(), 0, 0)
    }

    /// Constructs a POISONED error status, with no source location.
    pub fn poisoned(msg: &str) -> Self {
        Self::new_err(FFI_POISONED, msg.as_bytes(), ptr::null(), 0, 0)
    }

    /// Replaces an initialised status, releasing the message it still owns.
    ///
    /// `ffi_guard_code` has always initialised the status by the time an export
    /// decides to report something else instead (poison discovered after the
    /// guarded call failed). A plain `ptr::write` over it leaked the boxed
    /// message the guard had just allocated.
    ///
    /// # Safety
    ///
    /// `status` must be non-null and point to a valid, initialised `FfiStatus`
    /// whose message, if any, was allocated by [`FfiStatus::new_err`].
    pub unsafe fn overwrite(status: *mut FfiStatus, new: FfiStatus) {
        unsafe {
            (*status).free_msg();
            ptr::write(status, new);
        }
    }

    /// Cleans up any message allocation owned by this status (R4).
    ///
    /// # Safety
    ///
    /// `msg`/`msg_len` are public fields, so safe code can point them anywhere.
    /// They must be null/0 or exactly the allocation [`FfiStatus::new_err`] made,
    /// not yet freed. This used to be a safe fn, which let safe code free a
    /// stack pointer.
    pub unsafe fn free_msg(&mut self) {
        if !self.msg.is_null() && self.msg_len > 0 {
            unsafe {
                let slice_ptr = ptr::slice_from_raw_parts_mut(self.msg, self.msg_len);
                drop(Box::from_raw(slice_ptr));
            }
            self.msg = ptr::null_mut();
            self.msg_len = 0;
        }
    }
}

#[cfg(kani)]
mod kani_proofs {
    use super::*;

    /// Proves `FfiStatus::free_msg` is a safe no-op on null/empty messages and
    /// cleanly frees + zeroes a valid `new_err` allocation without OOB or double-free.
    #[kani::proof]
    #[kani::unwind(18)]
    fn free_msg_is_safe_and_idempotent() {
        let code: i32 = kani::any();
        let len: usize = kani::any();
        kani::assume(len <= 16);
        let buf: [u8; 16] = kani::any();

        let mut st = FfiStatus::new_err(code, &buf[..len], ptr::null(), 0, 0);
        assert_eq!(st.code, code);
        assert_eq!(st.msg_len, len);
        assert_eq!(st.msg.is_null(), len == 0);

        // SAFETY: `st` was constructed by `FfiStatus::new_err`.
        unsafe {
            st.free_msg();
            assert!(st.msg.is_null());
            assert_eq!(st.msg_len, 0);
            // Second free is a guaranteed no-op.
            st.free_msg();
            assert!(st.msg.is_null());
            assert_eq!(st.msg_len, 0);
        }
    }

    /// Proves `FfiStatus::free_msg` ignores arbitrary `msg_len` when `msg` is null.
    #[kani::proof]
    #[kani::unwind(2)]
    fn free_msg_null_ptr_never_dereferences() {
        let mut st = FfiStatus {
            code: kani::any(),
            msg: ptr::null_mut(),
            msg_len: kani::any(),
            file: ptr::null(),
            file_len: 0,
            line: 0,
        };
        // SAFETY: `msg` is null, so `free_msg` never dereferences or frees it.
        unsafe {
            st.free_msg();
        }
        assert!(st.msg.is_null());
    }

    /// Proves `FfiStatus::overwrite` releases the previous message and installs
    /// the replacement cleanly for any combination of empty and non-empty messages.
    #[kani::proof]
    #[kani::unwind(12)]
    fn overwrite_frees_previous_and_replaces_without_oob() {
        let code1: i32 = kani::any();
        let code2: i32 = kani::any();
        let len1: usize = kani::any();
        let len2: usize = kani::any();
        kani::assume(len1 <= 8 && len2 <= 8);
        let b1: [u8; 8] = kani::any();
        let b2: [u8; 8] = kani::any();

        let mut st = FfiStatus::new_err(code1, &b1[..len1], ptr::null(), 0, 0);
        let next = FfiStatus::new_err(code2, &b2[..len2], ptr::null(), 0, 0);

        // SAFETY: `st` is initialized and owned by this frame; `next` is freshly allocated.
        unsafe {
            FfiStatus::overwrite(&mut st, next);
            assert_eq!(st.code, code2);
            assert_eq!(st.msg_len, len2);
            assert_eq!(st.msg.is_null(), len2 == 0);
            if len2 > 0 {
                let slice = std::slice::from_raw_parts(st.msg, st.msg_len);
                assert_eq!(slice[0], b2[0]);
                assert_eq!(slice[len2 - 1], b2[len2 - 1]);
            }
            FfiStatus::overwrite(&mut st, FfiStatus::ok());
            assert_eq!(st.code, FFI_OK);
            assert!(st.msg.is_null());
            assert_eq!(st.msg_len, 0);
        }
    }
}
