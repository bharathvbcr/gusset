//! Helpers shared by every Rust test binary in this workspace.
//!
//! Each integration test is its own crate, so a private helper cannot be
//! shared and each file grew its own copy: eight `make_pipe`s, four ticket
//! readers in three shapes, three `Must` traits and three repo-file readers.
//! A fix to one copy (a bounded wait, close-on-exec) silently missed the
//! rest. This is the one definition. It is a directory, so Cargo never builds
//! it as a test binary of its own, and every binary still runs in its own
//! process.
//!
//! The workspace-root `tests/` files reach it as `mod common;`. The others
//! name it with `#[path]`: `crates/gusset/tests/*.rs`,
//! `crates/gusset-example/tests/*.rs`, and the pool unit tests in
//! `crates/gusset/src/pool/tests/mod.rs`. A binary uses only some of these
//! helpers, hence `dead_code`. The lib's `deny(unsafe_code)` reaches the copy
//! the unit tests compile, hence `unsafe_code`. `procfs` holds the
//! `/proc/self` readers and the idle-thread baseline the resource-hygiene tests
//! share; it exists on Linux only.

#![allow(dead_code, unsafe_code)]

#[cfg(target_os = "linux")]
pub mod procfs;

use std::path::PathBuf;
#[cfg(not(unix))]
use std::time::Duration;
#[cfg(unix)]
use std::time::{Duration, Instant};

/// How long [`read_ticket`] waits for a completion before failing the test.
///
/// A regression that loses a ticket then fails with a message instead of
/// hanging the binary until CI's job timeout.
pub const TICKET_WAIT: Duration = Duration::from_secs(5);

/// `expect` without tripping the crate's R3 clippy ban on it.
pub trait Must<T> {
    /// The value, or a panic naming `msg` and the failure.
    fn must(self, msg: &str) -> T;
}

impl<T, E: std::fmt::Debug> Must<T> for Result<T, E> {
    fn must(self, msg: &str) -> T {
        match self {
            Ok(v) => v,
            Err(e) => panic!("{msg}: {e:?}"),
        }
    }
}

impl<T> Must<T> for Option<T> {
    fn must(self, msg: &str) -> T {
        match self {
            Some(v) => v,
            None => panic!("{msg}: None"),
        }
    }
}

/// A POSIX pipe for completion tickets, as `(read_fd, write_fd)`.
///
/// The write end is handed to `Handle::open`, which takes ownership of it and
/// closes it in `close()`. The read end stays with the caller, which must close
/// it itself.
#[cfg(unix)]
pub fn make_pipe() -> (i32, i32) {
    let mut fds = [0i32; 2];
    // SAFETY: `fds` is a valid two-element array for pipe(2) to fill.
    let rc = unsafe { libc::pipe(fds.as_mut_ptr()) };
    assert_eq!(rc, 0, "pipe() failed");
    (fds[0], fds[1])
}

/// True when `write_fd` is open *and still refers to the same pipe as
/// `read_fd`*.
///
/// `fcntl(F_GETFD)` alone is not enough: a descriptor number that Gusset closed
/// can be handed straight back out by a later `open` in another thread, and the
/// check would then pass against exactly the bug it exists to catch. Writing a
/// sentinel and reading it off the far end tests identity, not just liveness.
/// The pipe must hold no unread bytes, or the read returns those instead.
#[cfg(unix)]
pub fn still_the_same_pipe(write_fd: i32, read_fd: i32) -> bool {
    let out: [u8; 1] = [0xA5];
    // SAFETY: writing one byte from a valid stack buffer to a candidate fd.
    let n = unsafe { libc::write(write_fd, out.as_ptr() as *const libc::c_void, 1) };
    if n != 1 {
        return false;
    }
    let mut back = [0u8; 1];
    // SAFETY: reading one byte into a valid stack buffer.
    let n = unsafe { libc::read(read_fd, back.as_mut_ptr() as *mut libc::c_void, 1) };
    n == 1 && back[0] == 0xA5
}

/// True when every write end of the pipe behind `read_fd` is closed, which a
/// read reports as end of file once the unread bytes are drained.
///
/// This is the release check that survives descriptor-number reuse. Asking
/// whether the write end's *number* is still open fails spuriously when a
/// parallel test's `pipe()` is handed that number the moment it is freed; end
/// of file on the read end is a property of this pipe alone. It also fails if
/// any copy of the write end survives (a `dup` the code under test kept), which
/// the number check could not see. `read_fd` is left non-blocking.
#[cfg(unix)]
pub fn write_end_released(read_fd: i32) -> bool {
    // SAFETY: F_GETFL/F_SETFL on a descriptor the caller owns.
    let flags = unsafe { libc::fcntl(read_fd, libc::F_GETFL) };
    assert!(flags != -1, "F_GETFL on the read end failed");
    // SAFETY: as above; only O_NONBLOCK is added.
    let rc = unsafe { libc::fcntl(read_fd, libc::F_SETFL, flags | libc::O_NONBLOCK) };
    assert!(rc != -1, "F_SETFL O_NONBLOCK on the read end failed");
    let mut buf = [0u8; 256];
    loop {
        // SAFETY: reading into a valid stack buffer of the length passed.
        let n = unsafe { libc::read(read_fd, buf.as_mut_ptr() as *mut libc::c_void, buf.len()) };
        if n == 0 {
            return true;
        }
        if n > 0 {
            continue;
        }
        match std::io::Error::last_os_error().raw_os_error() {
            Some(libc::EINTR) => continue,
            Some(e) if e == libc::EAGAIN || e == libc::EWOULDBLOCK => return false,
            other => panic!("read on the pipe's read end failed: {other:?}"),
        }
    }
}

/// Reads one completion ticket, failing the test if none arrives within
/// [`TICKET_WAIT`] or the pipe closes first.
#[cfg(unix)]
pub fn read_ticket(fd: i32) -> u64 {
    match read_ticket_within(fd, TICKET_WAIT) {
        Some(t) => t,
        None => panic!("no completion ticket within {TICKET_WAIT:?}, or the pipe closed"),
    }
}

/// Reads one 8-byte completion ticket, or `None` once `limit` passes without
/// one or the pipe reports end-of-file or an error.
///
/// Loops rather than taking a single `read`: the 8 bytes are atomic under
/// `PIPE_BUF`, but a short read is still permitted by the interface and a test
/// that assumed otherwise would fail rarely and confusingly. A failed or
/// interrupted `poll` retries until the deadline rather than failing at once.
#[cfg(unix)]
pub fn read_ticket_within(fd: i32, limit: Duration) -> Option<u64> {
    let deadline = Instant::now() + limit;
    let mut buf = [0u8; 8];
    let mut got = 0usize;
    while got < buf.len() {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            return None;
        }
        let mut pfd = libc::pollfd {
            fd,
            events: libc::POLLIN,
            revents: 0,
        };
        let ms = left.as_millis().min(i32::MAX as u128) as i32;
        // SAFETY: `pfd` is one valid pollfd for the duration of the call.
        let rc = unsafe { libc::poll(&mut pfd, 1, ms.max(1)) };
        if rc <= 0 {
            continue;
        }
        // SAFETY: reading into a valid stack buffer from the pipe's read end.
        let n = unsafe {
            libc::read(
                fd,
                buf.as_mut_ptr().add(got) as *mut libc::c_void,
                buf.len() - got,
            )
        };
        if n <= 0 {
            return None;
        }
        got += n as usize;
    }
    Some(u64::from_ne_bytes(buf))
}

/// The workspace root.
///
/// Every binary that includes this module is a `[[test]]` of a crate two
/// levels down (`crates/<name>`), wherever its source file lives, so
/// `CARGO_MANIFEST_DIR` is that crate.
pub fn repo_root() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../..")
}

/// Reads a file named relative to the workspace root, failing the test with
/// the full path if it cannot.
pub fn read_repo_file(rel: &str) -> String {
    let full = repo_root().join(rel);
    match std::fs::read_to_string(&full) {
        Ok(s) => s,
        Err(e) => panic!("cannot read {}: {}", full.display(), e),
    }
}
