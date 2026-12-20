//! Integration tests for `gusset_handle_close_timeout` (I1, I4).

#![allow(unsafe_code)]

use gusset::ffi::status::{FfiStatus, FFI_BAD_ARG, FFI_ERR, FFI_OK};
use gusset::ffi::{
    gusset_handle_close_timeout, gusset_handle_open, gusset_status_free, gusset_submit,
};
use gusset::header::{CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE};
use gusset::Handle;
use std::ptr;
use std::thread;
use std::time::{Duration, Instant};

#[path = "../../../tests/rust/common/mod.rs"]
mod common;
use common::{make_pipe, read_ticket};

fn open_handle(pool: u32) -> (*mut Handle, i32) {
    let (r, w) = make_pipe();
    let mut handle: *mut Handle = ptr::null_mut();
    let mut st = FfiStatus::ok();
    let code = unsafe { gusset_handle_open(pool, w, &mut handle, &mut st) };
    assert_eq!(code, FFI_OK, "gusset_handle_open failed");
    (handle, r)
}

fn status_msg(st: &FfiStatus) -> String {
    if st.msg.is_null() || st.msg_len == 0 {
        return String::new();
    }
    let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
    String::from_utf8_lossy(bytes).into_owned()
}

#[test]
fn close_timeout_rejects_null_handle() {
    let mut st = FfiStatus::ok();
    let code_with = unsafe { gusset_handle_close_timeout(ptr::null_mut(), 50, &mut st) };
    unsafe { gusset_status_free(&mut st) };
    let code_without = unsafe { gusset_handle_close_timeout(ptr::null_mut(), 50, ptr::null_mut()) };
    assert_eq!(code_with, FFI_BAD_ARG);
    assert_eq!(code_without, FFI_BAD_ARG);
}

#[test]
fn close_timeout_succeeds_on_idle_handle() {
    let (handle, read_fd) = open_handle(2);
    let mut st = FfiStatus::ok();
    let code = unsafe { gusset_handle_close_timeout(handle, 50, &mut st) };
    assert_eq!(code, FFI_OK, "idle handle should close cleanly");
    unsafe {
        gusset_status_free(&mut st);
        libc::close(read_fd);
    }
}

#[test]
fn close_timeout_bounds_wait_on_non_cooperative_job_and_retains_pool_memory() {
    let (handle, read_fd) = open_handle(1);

    // Warm up the worker thread so it is spawned and polling.
    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE,
        ..Default::default()
    };
    let mut ticket = 0u64;
    let noop = [0u8, 1];
    let code = unsafe {
        gusset_submit(
            handle,
            &header,
            noop.as_ptr(),
            noop.len(),
            0,
            &mut ticket,
            ptr::null_mut(),
        )
    };
    assert_eq!(code, FFI_OK);
    let _ = read_ticket(read_fd);

    // Submit a 300 ms non-cooperative mode 9 job and let the worker enter it.
    let job = [9u8, 30];
    let code = unsafe {
        gusset_submit(
            handle,
            &header,
            job.as_ptr(),
            job.len(),
            0,
            &mut ticket,
            ptr::null_mut(),
        )
    };
    assert_eq!(code, FFI_OK);
    thread::sleep(Duration::from_millis(25));

    let start = Instant::now();
    let mut st = FfiStatus::ok();
    let code = unsafe { gusset_handle_close_timeout(handle, 50, &mut st) };
    let elapsed = start.elapsed();
    let msg = status_msg(&st);
    unsafe {
        gusset_status_free(&mut st);
        libc::close(read_fd);
    }

    assert_eq!(
        code, FFI_ERR,
        "expected FFI_ERR on 50 ms timeout over 300 ms mode 9 job, got {code} ({msg})"
    );
    assert!(
        msg.contains("workers still running"),
        "expected timeout message mentioning workers still running, got: {msg}"
    );
    assert!(
        elapsed < Duration::from_millis(120),
        "gusset_handle_close_timeout took {elapsed:?}, expected ~50 ms (well under 300 ms)"
    );

    // Let the detached worker and gusset-close thread finish and drop the Arc
    // cleanly without corrupting memory.
    thread::sleep(Duration::from_millis(350));
}
