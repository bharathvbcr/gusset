//! FfiStatus and status code definitions for cross-boundary error handling.

use crate::pool::DomainError;
use static_assertions::{assert_eq_align, assert_eq_size};
use std::ptr;

/// FFI operation succeeded.
pub const FFI_OK: i32 = 0;
/// Generic error reported by engine or runtime.
pub const FFI_ERR: i32 = 1;
/// Rust panic caught by firewall (handle is poisoned).
pub const FFI_PANIC: i32 = 2;
/// Handle is poisoned due to a previous caught panic; all calls fail fast.
pub const FFI_POISONED: i32 = 3;
/// Invalid argument passed across boundary (e.g. invalid UTF-8, null pointer).
pub const FFI_BAD_ARG: i32 = 4;
/// Typed application domain error reported by engine (does not poison the handle).
///
/// Carried inside `FfiStatus.msg` / `FfiStatus.msg_len` as a NUL-safe
/// little-endian binary envelope:
/// `[domain_code: u32][kind_len: u32][msg_len: u32][kind_utf8][msg_utf8][detail_bytes]`.
pub const FFI_DOMAIN_ERR: i32 = 5;

/// Maximum byte length of an encoded `FFI_DOMAIN_ERR` binary envelope (32 KiB).
pub const MAX_DOMAIN_ENVELOPE_BYTES: usize = 32 * 1024;

/// Fixed header size (12 bytes) of an `FFI_DOMAIN_ERR` binary envelope:
/// three little-endian `u32` fields (`domain_code`, `kind_len`, `msg_len`).
const DOMAIN_ENVELOPE_HEADER_BYTES: usize = 12;

/// Truncates a UTF-8 string slice to at most `max_bytes` on a valid char boundary.
fn truncate_utf8_bytes(s: &str, max_bytes: usize) -> &[u8] {
    if s.len() <= max_bytes {
        return s.as_bytes();
    }
    let mut cutoff = max_bytes;
    while cutoff > 0 && !s.is_char_boundary(cutoff) {
        cutoff -= 1;
    }
    &s.as_bytes()[..cutoff]
}

/// Encodes a [`DomainError`] into the NUL-safe little-endian binary envelope for
/// `FFI_DOMAIN_ERR`, capped at [`MAX_DOMAIN_ENVELOPE_BYTES`] (32 KiB).
///
/// Layout:
/// `[domain_code: u32 LE][kind_len: u32 LE][msg_len: u32 LE][kind_utf8][msg_utf8][detail_bytes]`
///
/// `kind` and `message` are truncated on valid UTF-8 character boundaries when
/// needed so the total envelope never exceeds 32 KiB, and `detail` is truncated
/// to the remaining budget without panicking (R3).
pub(crate) fn encode_domain_error(dom: &DomainError) -> Vec<u8> {
    let mut remaining = MAX_DOMAIN_ENVELOPE_BYTES - DOMAIN_ENVELOPE_HEADER_BYTES;
    let kind_bytes = truncate_utf8_bytes(&dom.kind, remaining);
    remaining -= kind_bytes.len();
    let msg_bytes = truncate_utf8_bytes(&dom.message, remaining);
    remaining -= msg_bytes.len();
    let detail_len = dom.detail.len().min(remaining);
    let detail_bytes = &dom.detail[..detail_len];

    let total = DOMAIN_ENVELOPE_HEADER_BYTES + kind_bytes.len() + msg_bytes.len() + detail_len;
    let mut buf = Vec::with_capacity(total);
    buf.extend_from_slice(&dom.code.to_le_bytes());
    buf.extend_from_slice(&(kind_bytes.len() as u32).to_le_bytes());
    buf.extend_from_slice(&(msg_bytes.len() as u32).to_le_bytes());
    buf.extend_from_slice(kind_bytes);
    buf.extend_from_slice(msg_bytes);
    buf.extend_from_slice(detail_bytes);
    buf
}

/// ABI status struct returned across FFI (R3).
///
/// Strings and buffers cross as `(ptr, len)`. No CString and no NUL termination.
#[repr(C)]
pub struct FfiStatus {
    /// Return code: FFI_OK, FFI_ERR, FFI_PANIC, FFI_POISONED, FFI_BAD_ARG, or FFI_DOMAIN_ERR.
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
    use std::borrow::Cow;

    fn read_u32_le(bytes: &[u8], offset: usize) -> u32 {
        u32::from_le_bytes([
            bytes[offset],
            bytes[offset + 1],
            bytes[offset + 2],
            bytes[offset + 3],
        ])
    }

    #[test]
    fn encode_domain_error_round_trips_fields_and_nuls() {
        let dom = DomainError {
            code: 42,
            kind: Cow::Borrowed("bad\0kind"),
            message: "msg\0with\0nuls".to_string(),
            detail: vec![0, 1, 2, 0, 255],
        };
        let env = encode_domain_error(&dom);
        assert_eq!(read_u32_le(&env, 0), 42);
        let kind_len = read_u32_le(&env, 4) as usize;
        let msg_len = read_u32_le(&env, 8) as usize;
        assert_eq!(kind_len, dom.kind.len());
        assert_eq!(msg_len, dom.message.len());
        assert_eq!(&env[12..12 + kind_len], b"bad\0kind");
        assert_eq!(
            &env[12 + kind_len..12 + kind_len + msg_len],
            b"msg\0with\0nuls"
        );
        assert_eq!(&env[12 + kind_len + msg_len..], &[0, 1, 2, 0, 255]);
    }

    #[test]
    fn encode_domain_error_caps_at_32kib_on_utf8_boundaries() {
        // '€' is 3 bytes in UTF-8; repeating it 12_000 times yields 36_000 bytes (> 32 KiB).
        let big_msg = "€".repeat(12_000);
        let dom = DomainError {
            code: 7,
            kind: Cow::Borrowed("€€€"),
            message: big_msg,
            detail: vec![0xAA; 1024],
        };
        let env = encode_domain_error(&dom);
        assert!(
            env.len() <= MAX_DOMAIN_ENVELOPE_BYTES,
            "envelope exceeded 32 KiB: {}",
            env.len()
        );
        let kind_len = read_u32_le(&env, 4) as usize;
        let msg_len = read_u32_le(&env, 8) as usize;
        assert_eq!(kind_len, 9);
        let kind_slice = &env[12..12 + kind_len];
        let msg_slice = &env[12 + kind_len..12 + kind_len + msg_len];
        assert!(std::str::from_utf8(kind_slice).is_ok());
        assert!(std::str::from_utf8(msg_slice).is_ok());
        // Remainder budget is < 3 bytes because '€' is 3 bytes; detail fits whatever remains.
        let detail_slice = &env[12 + kind_len + msg_len..];
        assert_eq!(12 + kind_len + msg_len + detail_slice.len(), env.len());
        assert!(detail_slice.len() < 3);
    }

    #[test]
    fn encode_domain_error_truncates_oversized_kind_and_drops_msg_and_detail() {
        let big_kind = "€".repeat(12_000);
        let dom = DomainError {
            code: 9,
            kind: Cow::Owned(big_kind),
            message: "€dropped".to_string(),
            detail: vec![1, 2, 3, 4],
        };
        let env = encode_domain_error(&dom);
        assert!(env.len() <= MAX_DOMAIN_ENVELOPE_BYTES);
        let kind_len = read_u32_le(&env, 4) as usize;
        let msg_len = read_u32_le(&env, 8) as usize;
        assert!(std::str::from_utf8(&env[12..12 + kind_len]).is_ok());
        // '€' is 3 bytes; 32756 % 3 == 2 remaining bytes, which cannot fit the leading '€' in message.
        assert_eq!(msg_len, 0);
        // The remaining 2 bytes can hold the first 2 bytes of detail.
        assert_eq!(env.len() - 12 - kind_len - msg_len, 2);
    }

    #[test]
    fn domain_status_has_null_location_and_frees_cleanly() {
        let dom = DomainError::new(100, "example.err", "something failed");
        let env = encode_domain_error(&dom);
        let mut st = FfiStatus::new_err(FFI_DOMAIN_ERR, &env, ptr::null(), 0, 0);
        assert_eq!(st.code, FFI_DOMAIN_ERR);
        assert!(st.file.is_null());
        assert_eq!(st.file_len, 0);
        assert_eq!(st.line, 0);
        assert_eq!(st.msg_len, env.len());
        assert!(!st.msg.is_null());
        // SAFETY: `st` was created by `FfiStatus::new_err` above and has not been freed yet.
        unsafe {
            st.free_msg();
        }
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
    }
}
