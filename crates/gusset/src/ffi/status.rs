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

/// Error originated from an untrusted engine or general failure (default).
pub const FFI_KIND_ENGINE: u32 = 0;
/// Runtime-originated explicit cancellation (`CancelReason::Explicit`).
pub const FFI_KIND_CANCELED: u32 = 1;
/// Runtime-originated deadline expiration (`CancelReason::DeadlineExceeded`).
pub const FFI_KIND_DEADLINE_EXCEEDED: u32 = 2;
/// Runtime-originated shutdown cancellation or refusal.
pub const FFI_KIND_SHUTDOWN: u32 = 3;
/// Runtime-originated shutdown drain budget expiration.
pub const FFI_KIND_SHUTDOWN_INCOMPLETE: u32 = 4;

/// ABI status struct returned across FFI (R3).
///
/// Strings and buffers cross as `(ptr, len)`. No CString and no NUL termination.
#[repr(C)]
pub struct FfiStatus {
    /// Return code: FFI_OK, FFI_ERR, FFI_PANIC, FFI_POISONED, or FFI_BAD_ARG.
    pub code: i32,
    /// Runtime error kind discriminator (FFI_KIND_*), occupying the 4-byte padding after `code`.
    pub kind: u32,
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
    /// Engine-defined error code, or 0 when the engine set none. It takes the
    /// 4 bytes of tail padding after `line`.
    pub domain_code: u32,
}

#[cfg(target_pointer_width = "64")]
assert_eq_size!(FfiStatus, [u8; 48]);
assert_eq_align!(FfiStatus, usize);

impl FfiStatus {
    /// Constructs an empty OK status.
    pub fn ok() -> Self {
        Self::null_msg(FFI_OK, FFI_KIND_ENGINE, ptr::null(), 0, 0)
    }

    /// Constructs a status with a null message pointer, preserving `code`, `kind`
    /// and source location without allocating on the heap.
    pub(crate) fn null_msg(
        code: i32,
        kind: u32,
        file: *const u8,
        file_len: usize,
        line: u32,
    ) -> Self {
        Self {
            code,
            kind,
            msg: ptr::null_mut(),
            msg_len: 0,
            file,
            file_len,
            line,
            domain_code: 0,
        }
    }

    /// Constructs an error status with an allocated message buffer and `FFI_KIND_ENGINE`.
    pub fn new_err(code: i32, msg: &[u8], file: *const u8, file_len: usize, line: u32) -> Self {
        Self::new_err_with_kind(code, FFI_KIND_ENGINE, msg, file, file_len, line)
    }

    /// Constructs an error status with an explicit runtime kind and allocated message buffer.
    pub fn new_err_with_kind(
        code: i32,
        kind: u32,
        msg: &[u8],
        file: *const u8,
        file_len: usize,
        line: u32,
    ) -> Self {
        if msg.is_empty() {
            Self::null_msg(code, kind, file, file_len, line)
        } else {
            let boxed = msg.to_vec().into_boxed_slice();
            let msg_len = boxed.len();
            let msg = Box::into_raw(boxed) as *mut u8;
            Self {
                code,
                kind,
                msg,
                msg_len,
                file,
                file_len,
                line,
                domain_code: 0,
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
        // SAFETY: Caller guarantees `status` is non-null and points to a valid,
        // initialized `FfiStatus` whose message (if any) was allocated by
        // `FfiStatus::new_err`, so releasing the existing message and overwriting
        // the slot with `new` is sound.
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
            // SAFETY: `self.msg` is non-null with `self.msg_len > 0`, and the
            // caller guarantees this allocation was created via
            // `Box::into_raw(boxed_slice)` in `FfiStatus::new_err` and has not
            // yet been freed.
            unsafe {
                let slice_ptr = ptr::slice_from_raw_parts_mut(self.msg, self.msg_len);
                drop(Box::from_raw(slice_ptr));
            }
            self.msg = ptr::null_mut();
            self.msg_len = 0;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn status_msg(st: &FfiStatus) -> &[u8] {
        if st.msg.is_null() || st.msg_len == 0 {
            &[]
        } else {
            // SAFETY: non-null `msg` with nonzero `msg_len` was allocated by `FfiStatus::new_err`.
            unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) }
        }
    }

    #[test]
    fn overwrite_replaces_initialized_error_status_without_leaking() {
        let file = b"engine.rs";
        let mut st = FfiStatus::new_err(
            FFI_ERR,
            b"first error message",
            file.as_ptr(),
            file.len(),
            42,
        );
        assert_eq!(st.code, FFI_ERR);
        assert_eq!(status_msg(&st), b"first error message");
        assert_eq!(st.line, 42);

        // Overwrite an initialized error status with another allocated message.
        // SAFETY: `st` is initialized and owns a boxed message from `new_err`.
        unsafe {
            FfiStatus::overwrite(&mut st, FfiStatus::poisoned("handle is poisoned"));
        }
        assert_eq!(st.code, FFI_POISONED);
        assert_eq!(status_msg(&st), b"handle is poisoned");
        assert!(st.file.is_null());
        assert_eq!(st.file_len, 0);
        assert_eq!(st.line, 0);

        // Repeated overwrites must free each previous boxed message without leaking.
        for i in 0..8 {
            let msg = format!("replacement status #{i}");
            // SAFETY: `st` is initialized from the previous overwrite.
            unsafe {
                FfiStatus::overwrite(&mut st, FfiStatus::bad_arg(&msg));
            }
            assert_eq!(st.code, FFI_BAD_ARG);
            assert_eq!(status_msg(&st), msg.as_bytes());
        }

        // Overwrite with an empty OK status frees the last boxed message.
        // SAFETY: `st` is initialized from the loop above.
        unsafe {
            FfiStatus::overwrite(&mut st, FfiStatus::ok());
        }
        assert_eq!(st.code, FFI_OK);
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
    }

    #[test]
    fn overwrite_on_empty_status_sets_new_status_and_frees_cleanly() {
        let mut st = FfiStatus::ok();
        // SAFETY: `st` is initialized with null `msg` and zero `msg_len`.
        unsafe {
            FfiStatus::overwrite(&mut st, FfiStatus::bad_arg("bad argument"));
        }
        assert_eq!(st.code, FFI_BAD_ARG);
        assert_eq!(status_msg(&st), b"bad argument");

        // Overwrite with an error status that has an empty message slice.
        // SAFETY: `st` owns the boxed message from `bad_arg`.
        unsafe {
            FfiStatus::overwrite(&mut st, FfiStatus::new_err(FFI_ERR, b"", ptr::null(), 0, 0));
        }
        assert_eq!(st.code, FFI_ERR);
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);

        // Overwrite the empty-message error status with a non-empty message, then free.
        // SAFETY: `st` is initialized with null `msg`.
        unsafe {
            FfiStatus::overwrite(&mut st, FfiStatus::poisoned("poisoned after empty"));
        }
        assert_eq!(st.code, FFI_POISONED);
        assert_eq!(status_msg(&st), b"poisoned after empty");

        // SAFETY: `st` owns the boxed message allocated above.
        unsafe {
            st.free_msg();
        }
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
    }
}
