//! Completion-descriptor ownership, in its own test binary.
//!
//! The descriptor table is process-wide. This test frees a descriptor number and
//! then places a sentinel on that exact number with `dup2`, so a second close
//! would land on something it can see. In a binary with parallel tests that
//! `dup2` could replace another test's freshly opened descriptor, and any check
//! of a freed number can see another test's `pipe()` instead of this one's. It
//! ran in `rust_runtime.rs` until a parallel test's `pipe()` took the number
//! between `close` and `fcntl(F_GETFD)` and failed it on a correct close
//! (gusset #271, Forge runner, 2026-12-20).

use gusset::pool::{Handle, MAX_POOL_SIZE};

mod common;
use common::{make_pipe, still_the_same_pipe, write_end_released};

/// `Handle` used to take the write descriptor at construction, so an `open` that
/// failed after the `Arc` existed ran `Drop` -> `close` -> `close(fd)` on a
/// descriptor the caller still owned and would close itself. Double-closing an fd
/// number shuts whatever unrelated file has since been handed that number.
///
/// The descriptor is now published only once `open` has fully succeeded, and `close`
/// takes it back with a swap, so it is released exactly once and only by the owner.
///
/// Each check is about this pipe, not a descriptor number: release is end of file
/// on the read end, and "not closed twice" is a sentinel pipe parked on the freed
/// number that must still carry a byte after the second close and the `Drop`.
#[test]
fn descriptor_ownership_transfers_only_on_successful_open() {
    // A rejected open leaves the descriptor with the caller.
    let (r1, w1) = make_pipe();
    assert!(Handle::open((MAX_POOL_SIZE + 1) as u32, w1).is_err());
    assert!(
        still_the_same_pipe(w1, r1),
        "a handle that never opened must not close the caller's descriptor"
    );
    // SAFETY: closing the two descriptors this test opened and still owns.
    unsafe {
        libc::close(r1);
        libc::close(w1 as i32);
    }

    // A successful open takes ownership, and close releases it exactly once.
    let (r2, w2) = make_pipe();
    let w2_fd = w2 as i32;
    let handle = match Handle::open(2, w2) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    assert!(
        still_the_same_pipe(w2, r2),
        "an open handle owns a live descriptor"
    );

    assert!(handle.close().is_ok());
    assert!(
        write_end_released(r2),
        "close must release the completion pipe descriptor"
    );

    // Park a sentinel pipe's write end on the number close just freed. A second
    // close of the completion descriptor would now close the sentinel. pipe()
    // hands out the lowest free numbers, so one end of a fresh pipe usually
    // lands on w2 itself; move both above it first, or the dup2 below would
    // close the sentinel's own end and fail this check on a correct close.
    let (a, b) = make_pipe();
    // SAFETY: duplicating this test's own descriptors to numbers above w2, then
    // closing the originals, which frees w2 again if either sat on it.
    let (sr, sw) = unsafe {
        let sr = libc::fcntl(a, libc::F_DUPFD_CLOEXEC, w2_fd + 1);
        let sw = libc::fcntl(b as i32, libc::F_DUPFD_CLOEXEC, w2_fd + 1);
        libc::close(a);
        libc::close(b as i32);
        (sr, sw)
    };
    assert!(
        sr > w2_fd && sw > w2_fd,
        "moving the sentinel above w2 failed"
    );
    // SAFETY: w2 is free (released above) and no other test runs in this binary.
    let parked = unsafe { libc::dup2(sw, w2_fd) };
    assert_eq!(
        parked, w2_fd,
        "dup2 onto the freed descriptor number failed"
    );
    // SAFETY: sw is this test's; its pipe stays open through the copy at w2.
    unsafe {
        libc::close(sw);
    }

    // Second close, and the Drop that follows, must not close it again.
    assert!(handle.close().is_ok());
    drop(handle);
    assert!(
        still_the_same_pipe(w2, sr),
        "a second close or the Drop closed the completion descriptor again, \
         shutting the file that had been handed its number"
    );

    // SAFETY: closing the descriptors this test still owns: the sentinel's two
    // ends (one at w2's number) and the completion pipe's read end.
    unsafe {
        libc::close(w2_fd);
        libc::close(sr);
        libc::close(r2);
    }
}
