//! Proves that Gusset's global panic hook:
//! 1. Performs zero heap allocations when recording panic locations.
//! 2. Skips chaining to `previous(info)` inside `ffi_guard_code`, even when
//!    fd 2 (stderr) is closed (Rust 1.102+ `EBADF` hazard).
//! 3. Preserves `previous(info)` chaining on unguarded threads so `libtest`
//!    continues to print assertion failures.
//!
//! Runs in its own integration test binary because it installs `Counting<System>`
//! as the `#[global_allocator]`, wraps the process-global panic hook before
//! `install_panic_hook`, and temporarily closes fd 2 without concurrent threads
//! opening pipes or writing to stderr.

use std::alloc::System;
use std::panic::{catch_unwind, set_hook, take_hook, AssertUnwindSafe};
use std::sync::atomic::{AtomicUsize, Ordering};

use gusset::ffi::guard::{ffi_guard_code, install_panic_hook, FfiError};
use gusset::ffi::gusset_status_free;
use gusset::{get_alloc_stats, Counting, FfiStatus, FFI_PANIC};

#[global_allocator]
static ALLOCATOR: Counting<System> = Counting::new(System);

static PREVIOUS_HOOK_CALLS: AtomicUsize = AtomicUsize::new(0);
static HOOK_HEAP_ALLOCS: AtomicUsize = AtomicUsize::new(0);

#[test]
fn panic_hook_is_zero_alloc_skips_previous_when_guarded_with_closed_stderr_and_chains_unguarded() {
    // 1. Install a sentinel `previous` hook BEFORE `install_panic_hook()`.
    //    If invoked while fd 2 is closed, it aborts the test via panic (modeling
    //    Rust 1.102's EBADF stderr failure in a chained hook).
    set_hook(Box::new(|_info| {
        PREVIOUS_HOOK_CALLS.fetch_add(1, Ordering::SeqCst);
        let fd_ok = unsafe { libc::fcntl(2, libc::F_GETFD) } != -1;
        assert!(
            fd_ok,
            "previous panic hook must not be called while fd 2 is closed"
        );
    }));

    // 2. Install Gusset's panic hook, then wrap it to count heap allocations
    //    performed strictly inside Gusset's hook body.
    install_panic_hook();
    let gusset_hook = take_hook();
    set_hook(Box::new(move |info| {
        let before = get_alloc_stats().alloc_count;
        gusset_hook(info);
        let after = get_alloc_stats().alloc_count;
        HOOK_HEAP_ALLOCS.fetch_add(after.saturating_sub(before), Ordering::SeqCst);
    }));

    // 3. Guarded FFI panic with fd 2 closed:
    //    - must perform zero heap allocations in Gusset's panic hook
    //    - must NOT invoke `previous(info)`
    //    - must still record file and line in FfiStatus
    let saved_stderr = unsafe { libc::dup(2) };
    assert!(saved_stderr >= 0, "dup(2) failed");
    assert_eq!(unsafe { libc::close(2) }, 0, "close(2) failed");

    let mut st = FfiStatus::ok();
    let rc: Result<(), i32> = unsafe {
        ffi_guard_code(&mut st, || -> Result<(), FfiError> {
            panic!("guarded panic with closed stderr")
        })
    };

    // Restore stderr immediately before asserting so test failure output works.
    let dup2_rc = unsafe { libc::dup2(saved_stderr, 2) };
    let close_rc = unsafe { libc::close(saved_stderr) };
    assert_eq!(dup2_rc, 2, "dup2(saved_stderr, 2) failed");
    assert_eq!(close_rc, 0, "close(saved_stderr) failed");

    assert_eq!(rc, Err(FFI_PANIC));
    assert_eq!(st.code, FFI_PANIC);
    assert!(!st.file.is_null(), "caught panic must still record file");
    assert!(st.line > 0, "caught panic must still record line");
    let file_bytes = unsafe { std::slice::from_raw_parts(st.file, st.file_len) };
    let file_str = String::from_utf8_lossy(file_bytes);
    assert!(
        file_str.ends_with("panic_hook_hardening.rs"),
        "unexpected recorded file: {file_str}"
    );
    unsafe { gusset_status_free(&mut st) };

    assert_eq!(
        PREVIOUS_HOOK_CALLS.load(Ordering::SeqCst),
        0,
        "previous hook must be skipped inside ffi_guard_code"
    );
    assert_eq!(
        HOOK_HEAP_ALLOCS.load(Ordering::SeqCst),
        0,
        "Gusset panic hook must perform zero heap allocations on first panic"
    );

    // 4. Second guarded panic (including a panicking destructor payload) must
    //    also perform zero heap allocations and skip `previous(info)`.
    struct Bomb;
    impl Drop for Bomb {
        fn drop(&mut self) {
            panic!("destructor panic inside guard");
        }
    }
    let mut st2 = FfiStatus::ok();
    let rc2: Result<(), i32> = unsafe {
        ffi_guard_code(&mut st2, || -> Result<(), FfiError> {
            std::panic::panic_any(Bomb)
        })
    };
    assert_eq!(rc2, Err(FFI_PANIC));
    unsafe { gusset_status_free(&mut st2) };
    assert_eq!(
        PREVIOUS_HOOK_CALLS.load(Ordering::SeqCst),
        0,
        "previous hook must be skipped during payload destructor panic inside ffi_guard_code"
    );
    assert_eq!(
        HOOK_HEAP_ALLOCS.load(Ordering::SeqCst),
        0,
        "Gusset panic hook must perform zero heap allocations on repeated/destructor panics"
    );

    // 5. Unguarded panic MUST chain to `previous(info)` so libtest continues to
    //    print assertion failures on normal test threads.
    let unguarded = catch_unwind(AssertUnwindSafe(|| {
        panic!("unguarded test panic");
    }));
    assert!(unguarded.is_err());
    assert_eq!(
        PREVIOUS_HOOK_CALLS.load(Ordering::SeqCst),
        1,
        "previous hook must still run on unguarded threads"
    );
    assert_eq!(
        HOOK_HEAP_ALLOCS.load(Ordering::SeqCst),
        0,
        "Gusset panic hook must perform zero heap allocations on unguarded threads"
    );
}
