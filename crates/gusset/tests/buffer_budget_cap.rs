//! Integration tests for Rust-side per-handle buffer budget enforcement.
//!
//! Verifies that `gusset_handle_open(..., buffer_budget, ...)` enforces the
//! configured cap on `gusset_buf_alloc` and worker `BufferAlloc` allocations,
//! while charging promoted `> 4 KiB` engine results unconditionally so
//! completed job results are never silently discarded.

use gusset::ffi::status::{FfiStatus, FFI_ERR, FFI_OK};
use gusset::ffi::{
    gusset_buf_alloc, gusset_buf_free, gusset_handle_close, gusset_handle_open, gusset_status_free,
    gusset_submit, gusset_take,
};
use gusset::header::CallHeader;
use gusset::pool::TAKE_OWNED_FLAG;
use gusset::{set_engine_handler, Handle};
use std::ptr;

#[path = "../../../tests/rust/common/mod.rs"]
mod common;
use common::{make_pipe, read_ticket};

fn status_message(st: &FfiStatus) -> String {
    if st.msg.is_null() || st.msg_len == 0 {
        return String::new();
    }
    let slice = unsafe { std::slice::from_raw_parts(st.msg as *const u8, st.msg_len) };
    String::from_utf8_lossy(slice).into_owned()
}

#[test]
fn gusset_buf_alloc_enforces_handle_buffer_budget_and_reclaims_on_free() {
    const BUDGET: u64 = 16 * 1024;
    let (r, w) = make_pipe();
    let mut handle: *mut Handle = ptr::null_mut();
    let mut st = FfiStatus::ok();
    let code = unsafe { gusset_handle_open(1, w, BUDGET, &mut handle, &mut st) };
    assert_eq!(code, FFI_OK, "open failed: {}", status_message(&st));
    unsafe { gusset_status_free(&mut st) };

    let mut id1 = 0u64;
    let mut p1: *mut u8 = ptr::null_mut();
    assert_eq!(
        unsafe { gusset_buf_alloc(handle, 12 * 1024, &mut id1, &mut p1, &mut st) },
        FFI_OK
    );
    assert!(!p1.is_null());

    // Requesting 8 KiB more exceeds the 16 KiB budget and must fail cleanly.
    let mut id2 = 0u64;
    let mut p2: *mut u8 = ptr::null_mut();
    let code = unsafe { gusset_buf_alloc(handle, 8 * 1024, &mut id2, &mut p2, &mut st) };
    assert_eq!(code, FFI_ERR);
    assert!(p2.is_null());
    let msg = status_message(&st);
    assert!(
        msg.contains("buffer budget"),
        "expected buffer budget error message, got: {msg}"
    );
    unsafe { gusset_status_free(&mut st) };

    // Freeing the first buffer returns its bytes to the handle budget.
    assert_eq!(
        unsafe { gusset_buf_free(handle, id1, ptr::null_mut()) },
        FFI_OK
    );

    // Full budget allocation now succeeds.
    let mut id3 = 0u64;
    let mut p3: *mut u8 = ptr::null_mut();
    assert_eq!(
        unsafe { gusset_buf_alloc(handle, BUDGET as usize, &mut id3, &mut p3, &mut st) },
        FFI_OK
    );
    assert!(!p3.is_null());
    unsafe { gusset_status_free(&mut st) };

    assert_eq!(
        unsafe { gusset_handle_close(handle, ptr::null_mut()) },
        FFI_OK
    );
    unsafe { libc::close(r) };
}

#[test]
fn promoted_result_over_budget_is_preserved_and_charged_until_freed() {
    // 8 KiB budget, 16 KiB promoted result (> 4 KiB inline threshold).
    const BUDGET: u64 = 8 * 1024;
    const RESULT_LEN: usize = 16 * 1024;

    set_engine_handler(|_ctx, _input: &[u8]| -> Result<Vec<u8>, String> {
        Ok(vec![0xABu8; RESULT_LEN])
    });

    let (r, w) = make_pipe();
    let mut handle: *mut Handle = ptr::null_mut();
    assert_eq!(
        unsafe { gusset_handle_open(1, w, BUDGET, &mut handle, ptr::null_mut()) },
        FFI_OK
    );

    let header = CallHeader::default();
    let input = [1u8; 8];
    let mut ticket = 0u64;
    assert_eq!(
        unsafe {
            gusset_submit(
                handle,
                &header,
                input.as_ptr(),
                input.len(),
                0,
                &mut ticket,
                ptr::null_mut(),
            )
        },
        FFI_OK
    );
    assert_eq!(read_ticket(r), ticket);

    // The completed result must NOT be discarded even though RESULT_LEN > BUDGET.
    let mut st = FfiStatus::ok();
    let mut res_id = 0u64;
    let mut res_ptr: *mut u8 = ptr::null_mut();
    let mut res_len = 0usize;
    let code = unsafe {
        gusset_take(
            handle,
            ticket,
            &mut res_id,
            &mut res_ptr,
            &mut res_len,
            &mut st,
        )
    };
    assert_eq!(
        code,
        FFI_OK,
        "result was discarded: {}",
        status_message(&st)
    );
    assert_ne!(res_id, 0);
    assert_eq!(res_len, RESULT_LEN);
    unsafe { gusset_status_free(&mut st) };

    // Because the result buffer is charged against the handle budget, a new
    // gusset_buf_alloc must be refused until the result is freed.
    let mut alloc_id = 0u64;
    let mut alloc_ptr: *mut u8 = ptr::null_mut();
    let code = unsafe { gusset_buf_alloc(handle, 1024, &mut alloc_id, &mut alloc_ptr, &mut st) };
    assert_eq!(code, FFI_ERR);
    assert!(status_message(&st).contains("buffer budget"));
    unsafe { gusset_status_free(&mut st) };

    // Freeing the result buffer releases the charge so allocations succeed again.
    let buf_id = res_id & !TAKE_OWNED_FLAG;
    assert_eq!(
        unsafe { gusset_buf_free(handle, buf_id, ptr::null_mut()) },
        FFI_OK
    );
    assert_eq!(
        unsafe { gusset_buf_alloc(handle, 4096, &mut alloc_id, &mut alloc_ptr, &mut st) },
        FFI_OK
    );
    assert_eq!(
        unsafe { gusset_buf_free(handle, alloc_id, ptr::null_mut()) },
        FFI_OK
    );

    assert_eq!(
        unsafe { gusset_handle_close(handle, ptr::null_mut()) },
        FFI_OK
    );
    unsafe { libc::close(r) };
}
