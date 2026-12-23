//! Internal `extern "C-unwind"` Rust panics inside an engine are contained by
//! the worker firewall (`execute_unit`), without aborting the process (R2, I2).
//!
//! Go-facing exports stay `extern "C"` (R1), because Go and cgo cannot unwind
//! Rust frames and Rust 1.81+ aborts on any uncaught Rust panic escaping
//! `extern "C"`. Inside a worker, however, an adopter engine may call internal
//! `extern "C-unwind"` helpers. A Rust panic unwinding across such an internal
//! `extern "C-unwind"` frame must be caught by `std::panic::catch_unwind`,
//! surface as `JobResult::Panic`, clear `in_flight`, poison the handle, and
//! leave subsequent handles healthy.
//!
//! Per RFC 2945, only Rust panics are tested here: letting a foreign exception
//! (such as an uncaught C++ exception) unwind into `catch_unwind` is undefined
//! behavior, so engines linking C++ must catch C++ exceptions on the C++ side
//! before entering Rust.
//!
//! Separate test binary because it registers a process-global engine handler.

use gusset::pool::{set_engine_handler, Handle, JobResult};
use std::hint::black_box;
use std::time::Duration;

mod common;
use common::{make_pipe, read_ticket_within};

const PANIC_MSG: &str = "rust panic crossing internal extern C-unwind boundary";

/// Line of the `panic!` below, which `JobResult::Panic` must preserve across
/// the `extern "C-unwind"` frame.
const THROW_LINE: u32 = line!() + 3;
#[inline(never)]
extern "C-unwind" fn panic_across_c_unwind() -> ! {
    panic!("{PANIC_MSG}");
}

fn engine(_ctx: &gusset::JobContext, input: &[u8]) -> Result<Vec<u8>, String> {
    match input.first().copied() {
        Some(1) => {
            // Invoke through a black-boxed `extern "C-unwind"` function pointer
            // so release optimizations cannot inline the ABI boundary away.
            let f: extern "C-unwind" fn() -> ! = black_box(panic_across_c_unwind);
            f();
        }
        _ => Ok(input.to_vec()),
    }
}

#[test]
fn c_unwind_rust_panic_is_contained_by_worker() {
    set_engine_handler(engine);

    let (r, w) = make_pipe();
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };

    let ticket = match handle.submit(Default::default(), &[1], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {}", e),
    };

    let Some(done) = read_ticket_within(r, Duration::from_secs(5)) else {
        panic!(
            "no completion for ticket {ticket} within 5s: the extern \"C-unwind\" \
             panic was not contained by execute_unit (I2, R2)"
        );
    };
    assert_eq!(done, ticket);

    match handle.take(ticket) {
        Ok(JobResult::Panic { msg, line, .. }) => {
            assert!(
                msg.contains(PANIC_MSG),
                "expected panic message containing {:?}, got {:?}",
                PANIC_MSG,
                msg
            );
            assert_eq!(
                line, THROW_LINE,
                "panic line across extern \"C-unwind\" must be preserved"
            );
        }
        other => panic!("expected JobResult::Panic, got {:?}", other),
    }

    // The worker clears the cancel flag right after publishing the completion;
    // wait up to a bounded deadline before asserting in_flight == 0.
    let deadline = std::time::Instant::now() + Duration::from_secs(5);
    while handle.in_flight() != 0 && std::time::Instant::now() < deadline {
        std::thread::yield_now();
    }
    assert_eq!(
        handle.in_flight(),
        0,
        "worker must clear handle.in_flight() after containing a C-unwind panic"
    );
    assert!(
        handle.is_poisoned(),
        "a caught C-unwind panic must poison the handle (I2, R10)"
    );

    assert!(handle.close().is_ok());
    // SAFETY: `r` is the read end created by `make_pipe` and owned solely by this test.
    unsafe {
        libc::close(r);
    }

    // A fresh handle in the same process remains healthy and serves work normally.
    let (r2, w2) = make_pipe();
    let fresh = match Handle::open(2, w2) {
        Ok(h) => h,
        Err(e) => panic!("fresh handle open failed: {}", e),
    };
    let ok_ticket = match fresh.submit(Default::default(), &[9, 8, 7], 0) {
        Ok(t) => t,
        Err(e) => panic!("fresh handle submit failed: {}", e),
    };
    assert_eq!(
        read_ticket_within(r2, Duration::from_secs(5)),
        Some(ok_ticket)
    );
    match fresh.take(ok_ticket) {
        Ok(JobResult::Ok(out)) => assert_eq!(out, vec![9, 8, 7]),
        other => panic!("expected JobResult::Ok on fresh handle, got {:?}", other),
    }
    assert!(!fresh.is_poisoned(), "fresh handle must not be poisoned");
    assert!(fresh.close().is_ok());
    // SAFETY: `r2` is the read end created by `make_pipe` and owned solely by this test.
    unsafe {
        libc::close(r2);
    }
}
