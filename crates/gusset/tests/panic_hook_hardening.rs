//! Proves that Gusset's global panic hook:
//! 1. Performs zero heap allocations when recording panic locations.
//! 2. Records the location and reports `FFI_PANIC` from `ffi_guard_code` even
//!    when fd 2 (stderr) is closed.
//! 3. Chains to `previous(info)` on every non-worker thread, guarded or not, so
//!    `libtest` continues to print assertion failures. Skipping it inside guarded
//!    frames needs per-call tracking, which doubled the cost of `Stats` in the
//!    R15 bench job.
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
fn panic_hook_is_zero_alloc_and_chains_previous_with_closed_stderr() {
    // 1. Install a counting `previous` hook BEFORE `install_panic_hook()`.
    set_hook(Box::new(|_info| {
        PREVIOUS_HOOK_CALLS.fetch_add(1, Ordering::SeqCst);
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
    //    - must invoke `previous(info)` once
    //    - must still record file and line in FfiStatus
    // SAFETY: `dup(2)` duplicates stderr without affecting other descriptors in this isolated test binary.
    let saved_stderr = unsafe { libc::dup(2) };
    assert!(saved_stderr >= 0, "dup(2) failed");
    // SAFETY: This isolated test binary has no concurrent threads opening fds or writing to stderr;
    // fd 2 is restored from `saved_stderr` immediately below.
    let close_stderr_rc = unsafe { libc::close(2) };
    assert_eq!(close_stderr_rc, 0, "close(2) failed");

    let mut st = FfiStatus::ok();
    // SAFETY: `&mut st` is a valid, aligned out-pointer for `ffi_guard_code`.
    let rc: Result<(), i32> = unsafe {
        ffi_guard_code(&mut st, || -> Result<(), FfiError> {
            panic!("guarded panic with closed stderr")
        })
    };

    // Restore stderr immediately before asserting so test failure output works.
    // SAFETY: `saved_stderr` is a valid duplicate of the original stderr fd owned by this test.
    let dup2_rc = unsafe { libc::dup2(saved_stderr, 2) };
    // SAFETY: `saved_stderr` was created by `dup(2)` above and is no longer needed after `dup2`.
    let close_rc = unsafe { libc::close(saved_stderr) };
    assert_eq!(dup2_rc, 2, "dup2(saved_stderr, 2) failed");
    assert_eq!(close_rc, 0, "close(saved_stderr) failed");

    assert_eq!(rc, Err(FFI_PANIC));
    assert_eq!(st.code, FFI_PANIC);
    assert!(!st.file.is_null(), "caught panic must still record file");
    assert!(st.line > 0, "caught panic must still record line");
    // SAFETY: `st.file` was verified non-null and points to `st.file_len` valid bytes owned by `st`
    // until `gusset_status_free` is called below.
    let file_bytes = unsafe { std::slice::from_raw_parts(st.file, st.file_len) };
    let file_str = String::from_utf8_lossy(file_bytes);
    assert!(
        file_str.ends_with("panic_hook_hardening.rs"),
        "unexpected recorded file: {file_str}"
    );
    // SAFETY: `st` was populated by `ffi_guard_code` above and is freed exactly once.
    unsafe { gusset_status_free(&mut st) };

    assert_eq!(
        PREVIOUS_HOOK_CALLS.load(Ordering::SeqCst),
        1,
        "previous hook must run once for a guarded panic"
    );
    assert_eq!(
        HOOK_HEAP_ALLOCS.load(Ordering::SeqCst),
        0,
        "Gusset panic hook must perform zero heap allocations on first panic"
    );

    // 4. Second guarded panic (including a panicking destructor payload) must
    //    also perform zero heap allocations; each of its two panics chains.
    struct Bomb;
    impl Drop for Bomb {
        fn drop(&mut self) {
            panic!("destructor panic inside guard");
        }
    }
    let mut st2 = FfiStatus::ok();
    // SAFETY: `&mut st2` is a valid, aligned out-pointer for `ffi_guard_code`.
    let rc2: Result<(), i32> = unsafe {
        ffi_guard_code(&mut st2, || -> Result<(), FfiError> {
            std::panic::panic_any(Bomb)
        })
    };
    assert_eq!(rc2, Err(FFI_PANIC));
    // SAFETY: `st2` was populated by `ffi_guard_code` above and is freed exactly once.
    unsafe { gusset_status_free(&mut st2) };
    assert_eq!(
        PREVIOUS_HOOK_CALLS.load(Ordering::SeqCst),
        3,
        "previous hook must run for the panic and for its payload's destructor panic"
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
        4,
        "previous hook must still run on unguarded threads"
    );
    assert_eq!(
        HOOK_HEAP_ALLOCS.load(Ordering::SeqCst),
        0,
        "Gusset panic hook must perform zero heap allocations on unguarded threads"
    );
}
