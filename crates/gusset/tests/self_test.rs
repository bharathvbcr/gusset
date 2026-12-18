//! Integration tests for the 18th C ABI export `gusset_self_test` (I2, I5).
//!
//! Separate binary so it can test `gusset_self_test` both before and after
//! registering process-global engines (`set_engine_handler` and
//! `register_engine`) without affecting other test binaries.

#![allow(unsafe_code)]

use gusset::ffi::status::{FfiStatus, FFI_OK};
use gusset::ffi::{gusset_self_test, gusset_status_free};
use gusset::header::CallHeader;
use gusset::pool::WORKER_STACK_SIZE;
use gusset::{register_engine, set_engine_handler, Handle, JobOutput};
use std::ptr;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread;

#[path = "../../../tests/rust/common/mod.rs"]
mod common;
use common::{make_pipe, read_ticket};

#[test]
fn self_test_passes_before_and_after_engine_registration_and_with_concurrent_handle() {
    // 1. Before any engine handler is registered (also exercises NULL out_worker_stack_bytes & NULL status).
    let mut stack_bytes = 0u64;
    let mut st = FfiStatus::ok();
    let code = unsafe { gusset_self_test(&mut stack_bytes, &mut st) };
    unsafe { gusset_status_free(&mut st) };
    assert_eq!(
        code, FFI_OK,
        "gusset_self_test failed without registered engines"
    );
    assert!(
        stack_bytes >= WORKER_STACK_SIZE as u64,
        "expected worker stack >= {}, got {}",
        WORKER_STACK_SIZE,
        stack_bytes
    );

    let code_null = unsafe { gusset_self_test(ptr::null_mut(), ptr::null_mut()) };
    assert_eq!(
        code_null, FFI_OK,
        "gusset_self_test with NULL out_worker_stack_bytes and NULL status must succeed"
    );

    // 2. Register both a global engine (opcode 0) and an opcode engine (opcode 42).
    let global_calls = Arc::new(AtomicUsize::new(0));
    let global_calls_clone = Arc::clone(&global_calls);
    set_engine_handler(move |_ctx, input| {
        global_calls_clone.fetch_add(1, Ordering::SeqCst);
        Ok(JobOutput::Bytes(input.to_vec()))
    });

    let opcode_calls = Arc::new(AtomicUsize::new(0));
    let opcode_calls_clone = Arc::clone(&opcode_calls);
    register_engine(42, move |_ctx, input| {
        opcode_calls_clone.fetch_add(1, Ordering::SeqCst);
        let mut out = b"op42:".to_vec();
        out.extend_from_slice(input);
        Ok(JobOutput::Bytes(out))
    })
    .unwrap_or_else(|e| panic!("register_engine(42) failed: {e}"));

    // Run gusset_self_test after both registrations. It must succeed without
    // invoking either registered engine.
    let mut stack_after = 0u64;
    let mut st2 = FfiStatus::ok();
    let code_after = unsafe { gusset_self_test(&mut stack_after, &mut st2) };
    unsafe { gusset_status_free(&mut st2) };
    assert_eq!(
        code_after, FFI_OK,
        "gusset_self_test must pass after set_engine_handler and register_engine"
    );
    assert!(stack_after >= WORKER_STACK_SIZE as u64);
    assert_eq!(
        global_calls.load(Ordering::SeqCst),
        0,
        "gusset_self_test must not invoke GLOBAL_ENGINE"
    );
    assert_eq!(
        opcode_calls.load(Ordering::SeqCst),
        0,
        "gusset_self_test must not invoke ENGINE_REGISTRY"
    );

    // 3. Run gusset_self_test concurrently while a live adopter handle executes
    // jobs on both opcode 0 and opcode 42. Neither the live handle nor the
    // registered engines may be disturbed or poisoned.
    let (r_fd, w_fd) = make_pipe();
    let live = Handle::open(2, w_fd).unwrap_or_else(|e| panic!("Handle::open failed: {e}"));
    let stop = Arc::new(AtomicBool::new(false));
    let stop_worker = Arc::clone(&stop);

    let self_test_thread = thread::spawn(move || {
        for _ in 0..4 {
            let mut sb = 0u64;
            let mut status = FfiStatus::ok();
            let c = unsafe { gusset_self_test(&mut sb, &mut status) };
            unsafe { gusset_status_free(&mut status) };
            assert_eq!(c, FFI_OK, "concurrent gusset_self_test failed");
            assert!(sb >= WORKER_STACK_SIZE as u64);
        }
        stop_worker.store(true, Ordering::Release);
    });

    let mut completed = 0usize;
    while !stop.load(Ordering::Acquire) || completed < 8 {
        let header = CallHeader {
            reserved: if completed.is_multiple_of(2) { 0 } else { 42 },
            ..Default::default()
        };
        let ticket = live
            .submit(header, b"ping", 0)
            .unwrap_or_else(|e| panic!("live submit failed: {e}"));
        let got = read_ticket(r_fd);
        assert_eq!(got, ticket);
        let res = live
            .take(ticket)
            .unwrap_or_else(|e| panic!("live take failed: {e}"));
        match res {
            gusset::pool::JobResult::Ok(bytes) => {
                if completed.is_multiple_of(2) {
                    assert_eq!(bytes, b"ping");
                } else {
                    assert_eq!(bytes, b"op42:ping");
                }
            }
            other => panic!("unexpected live handle result: {other:?}"),
        }
        assert!(
            !live.is_poisoned(),
            "live handle must not be poisoned by concurrent gusset_self_test"
        );
        completed += 1;
    }

    self_test_thread
        .join()
        .unwrap_or_else(|_| panic!("self_test_thread panicked"));
    live.close()
        .unwrap_or_else(|e| panic!("live close failed: {e}"));
    unsafe { libc::close(r_fd) };
    assert!(global_calls.load(Ordering::SeqCst) > 0);
    assert!(opcode_calls.load(Ordering::SeqCst) > 0);
}
