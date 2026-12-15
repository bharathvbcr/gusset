//! ThreadSanitizer negative-control test (I4).
//!
//! Proves that the nightly `-Zsanitizer=thread` job is actively instrumenting
//! and detecting data races. Without a planted violation that TSan must catch,
//! a green TSan run only shows the code did not happen to trip the sanitizer.
//!
//! - When `GUSSET_TSAN_EXPECT_RACE=1` (set by the nightly `tsan` job), this
//!   test re-executes itself with `GUSSET_TSAN_PLANT_RACE=1` and asserts that
//!   the child exits non-zero and prints a ThreadSanitizer data-race report.
//! - Without `GUSSET_TSAN_EXPECT_RACE=1` (plain `cargo test --workspace`), the
//!   test returns without executing undefined behavior.

#![allow(unsafe_code)]

use std::cell::UnsafeCell;
use std::process::Command;
use std::sync::{Arc, Barrier};
use std::thread;

const EXPECT_ENV: &str = "GUSSET_TSAN_EXPECT_RACE";
const PLANT_ENV: &str = "GUSSET_TSAN_PLANT_RACE";

struct SharedCell(UnsafeCell<usize>);
// SAFETY: intentionally unsynchronized for the TSan negative-control child
// process; only executed when `GUSSET_TSAN_PLANT_RACE=1` under `-Zsanitizer=thread`.
unsafe impl Sync for SharedCell {}

fn plant_data_race() {
    let cell = Arc::new(SharedCell(UnsafeCell::new(0)));
    let barrier = Arc::new(Barrier::new(2));

    let c1 = Arc::clone(&cell);
    let b1 = Arc::clone(&barrier);
    let t1 = thread::spawn(move || {
        b1.wait();
        for i in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized write to trigger ThreadSanitizer.
            unsafe {
                std::ptr::write_volatile(c1.0.get(), i);
            }
        }
    });

    let c2 = Arc::clone(&cell);
    let b2 = Arc::clone(&barrier);
    let t2 = thread::spawn(move || {
        b2.wait();
        let mut acc = 0usize;
        for _ in 1..=10_000usize {
            // SAFETY: deliberate unsynchronized read racing `t1`'s write.
            let v = unsafe { std::ptr::read_volatile(c2.0.get()) };
            acc = acc.wrapping_add(v);
        }
        std::hint::black_box(acc);
    });

    let _ = t1.join();
    let _ = t2.join();
}

#[test]
fn tsan_detects_planted_data_race() {
    if std::env::var(PLANT_ENV).as_deref() == Ok("1") {
        plant_data_race();
        return;
    }

    if std::env::var(EXPECT_ENV).as_deref() != Ok("1") {
        return;
    }

    let exe = match std::env::current_exe() {
        Ok(p) => p,
        Err(e) => panic!("failed to locate current test executable: {e}"),
    };

    let output = match Command::new(&exe)
        .arg("--exact")
        .arg("tsan_detects_planted_data_race")
        .arg("--nocapture")
        .env(PLANT_ENV, "1")
        .env_remove(EXPECT_ENV)
        .output()
    {
        Ok(o) => o,
        Err(e) => panic!("failed to spawn TSan negative-control child: {e}"),
    };

    let combined = format!(
        "{}\n{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );

    assert!(
        !output.status.success(),
        "planted data race exited successfully under TSan; sanitizer is not active.\noutput:\n{combined}"
    );
    assert!(
        combined.contains("ThreadSanitizer: data race"),
        "child exited non-zero ({:?}) but did not emit a ThreadSanitizer data race report.\noutput:\n{combined}",
        output.status
    );
}
