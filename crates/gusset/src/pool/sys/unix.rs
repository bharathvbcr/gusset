//! Unix-specific worker hardening and POSIX pipe completion wake paths (R8, I4, I5).
#![allow(unsafe_code)]

use super::{
    WakeHandle, INVALID_WAKE_HANDLE, SIGALTSTACK_MIN, TORN_WRITE_DEADLINE, WRITE_TICKET_MAX_BACKOFF,
};
use std::io::{Error, ErrorKind, Result};

/// Converts a `WakeHandle` to a validated non-negative POSIX file descriptor.
fn handle_to_fd(handle: WakeHandle) -> Result<i32> {
    if handle == INVALID_WAKE_HANDLE {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "wake_handle must be a non-negative file descriptor",
        ));
    }
    i32::try_from(handle).map_err(|_| {
        Error::new(
            ErrorKind::InvalidInput,
            "wake_handle must be a non-negative file descriptor",
        )
    })
}

/// Blocks SIGPIPE in the calling thread's signal mask. Returns false on failure.
///
/// Thread-scoped on purpose: the process-wide disposition belongs to the host
/// (Go's runtime owns it), and only writes from Gusset's own workers need the
/// EPIPE-instead-of-signal behaviour.
pub fn block_sigpipe_on_this_thread() -> bool {
    unsafe {
        let mut set: libc::sigset_t = std::mem::zeroed();
        libc::sigemptyset(&mut set);
        libc::sigaddset(&mut set, libc::SIGPIPE);
        libc::pthread_sigmask(libc::SIG_BLOCK, &set, std::ptr::null_mut()) == 0
    }
}

/// RAII guard that disables sigaltstack and frees the allocated stack memory on thread exit (R8).
pub struct SigAltStackGuard {
    /// Base of the mapping, guard page included.
    map_base: *mut libc::c_void,
    /// Length of the mapping, guard page included.
    map_len: usize,
}

impl Drop for SigAltStackGuard {
    fn drop(&mut self) {
        if !self.map_base.is_null() {
            unsafe {
                // Read before touching anything: disabling first would clobber
                // an alternate stack something else installed over ours (an
                // adopter engine's stack-overflow handler), and a late signal
                // on this thread would then run on the normal stack. Disable
                // and unmap only a stack that is ours and still installed.
                // SS_DISABLE fails with EPERM while running on the alternate
                // stack, and unmapping then would leave the next signal on
                // unmapped memory. In every other case leaking is the safe side.
                let mut cur: libc::stack_t = std::mem::zeroed();
                if libc::sigaltstack(std::ptr::null(), &mut cur) != 0 {
                    return;
                }
                let base = self.map_base as usize;
                let sp = cur.ss_sp as usize;
                let ours = sp >= base && sp < base + self.map_len;
                if !ours || (cur.ss_flags & libc::SS_DISABLE) != 0 {
                    return;
                }
                // Keep ss_size: Darwin refuses SS_DISABLE (ENOMEM) when the
                // size is below MINSIGSTKSZ, even though it is unused.
                let mut off: libc::stack_t = std::mem::zeroed();
                off.ss_flags = libc::SS_DISABLE;
                off.ss_size = cur.ss_size;
                if libc::sigaltstack(&off, std::ptr::null_mut()) == 0 {
                    let _rc = libc::munmap(self.map_base, self.map_len);
                    #[cfg(test)]
                    if _rc == 0 {
                        unmapped_record::note(self.map_base as usize, self.map_len);
                    }
                }
            }
        }
    }
}

/// Test-only record of every `(base, len)` the guard's drop unmapped
/// successfully. A test takes its verdict from the guard's own `munmap`, not
/// from probing the freed address range afterwards, which a parallel test's
/// `mmap` can reuse.
#[cfg(test)]
mod unmapped_record {
    use std::sync::Mutex;

    static UNMAPPED: Mutex<Vec<(usize, usize)>> = Mutex::new(Vec::new());

    fn lock() -> std::sync::MutexGuard<'static, Vec<(usize, usize)>> {
        // A panicking test thread poisons the lock; the record stays valid.
        UNMAPPED.lock().unwrap_or_else(|e| e.into_inner())
    }

    pub(super) fn note(base: usize, len: usize) {
        lock().push((base, len));
    }

    /// Removes one matching entry and reports whether there was one.
    pub(super) fn take(base: usize, len: usize) -> bool {
        let mut v = lock();
        match v.iter().position(|&e| e == (base, len)) {
            Some(i) => {
                v.swap_remove(i);
                true
            }
            None => false,
        }
    }
}

/// Reports the calling OS thread's stack size, or `None` where the platform
/// cannot be asked.
pub fn current_thread_stack_size() -> Option<usize> {
    #[cfg(target_vendor = "apple")]
    unsafe {
        // Darwin has no pthread_getattr_np; this is the documented equivalent and
        // returns the usable stack size for the calling thread.
        let size = libc::pthread_get_stacksize_np(libc::pthread_self());
        if size == 0 {
            None
        } else {
            Some(size)
        }
    }

    #[cfg(all(unix, not(target_vendor = "apple")))]
    unsafe {
        // glibc and musl both provide pthread_getattr_np. The attr owns a cpuset
        // allocation on glibc, so it must be destroyed even on the success path.
        let mut attr: libc::pthread_attr_t = std::mem::zeroed();
        if libc::pthread_getattr_np(libc::pthread_self(), &mut attr) != 0 {
            return None;
        }
        let mut size: libc::size_t = 0;
        let rc = libc::pthread_attr_getstacksize(&attr, &mut size);
        libc::pthread_attr_destroy(&mut attr);
        if rc != 0 || size == 0 {
            None
        } else {
            Some(size)
        }
    }
}

/// Size of each worker's alternate signal stack.
pub fn sigaltstack_size() -> usize {
    #[cfg(target_os = "linux")]
    {
        let min = unsafe { libc::getauxval(libc::AT_MINSIGSTKSZ) } as usize;
        // The frame plus room for Go's handler, which needs ~32 KiB below it
        // (needm on a thread Go did not create).
        SIGALTSTACK_MIN
            .max(min.saturating_mul(4))
            .max(min.saturating_add(32 * 1024))
    }
    #[cfg(not(target_os = "linux"))]
    {
        SIGALTSTACK_MIN.max(libc::SIGSTKSZ)
    }
}

/// Installs an alternate signal stack (at least 64 KiB) on the current OS thread.
///
/// Go requires SA_ONSTACK handlers to have an alternate stack on threads it did
/// not create; see [`sigaltstack_size`] for what that does and does not buy.
pub fn install_sigaltstack() -> Option<SigAltStackGuard> {
    unsafe {
        let page = match libc::sysconf(libc::_SC_PAGESIZE) {
            p if p > 0 => p as usize,
            _ => 4096,
        };
        let stack_size = sigaltstack_size().div_ceil(page) * page;
        // One PROT_NONE page below the stack: a signal frame that overruns it
        // faults instead of silently corrupting whatever malloc put there.
        let map_len = stack_size + page;
        let map_base = libc::mmap(
            std::ptr::null_mut(),
            map_len,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE | libc::MAP_ANON,
            -1,
            0,
        );
        if map_base == libc::MAP_FAILED {
            return None;
        }
        if libc::mprotect(map_base, page, libc::PROT_NONE) != 0 {
            libc::munmap(map_base, map_len);
            return None;
        }

        let mut ss: libc::stack_t = std::mem::zeroed();
        ss.ss_sp = (map_base as *mut u8).add(page) as *mut libc::c_void;
        ss.ss_size = stack_size;
        ss.ss_flags = 0;

        if libc::sigaltstack(&ss, std::ptr::null_mut()) != 0 {
            libc::munmap(map_base, map_len);
            None
        } else {
            Some(SigAltStackGuard { map_base, map_len })
        }
    }
}

/// One non-blocking attempt to write a whole completion record (a bare ticket,
/// or an inline-result record of at most 64 bytes).
pub fn write_record_attempt(handle: WakeHandle, bytes: &[u8]) -> Result<()> {
    let fd = handle_to_fd(handle)?;

    let mut remaining = bytes;
    let mut committed = false;
    let mut stalled_since: Option<std::time::Instant> = None;
    let mut backoff = std::time::Duration::ZERO;

    while !remaining.is_empty() {
        let n = unsafe {
            libc::write(
                fd,
                remaining.as_ptr() as *const libc::c_void,
                remaining.len(),
            )
        };

        if n < 0 {
            let err = Error::last_os_error();
            match err.raw_os_error() {
                Some(libc::EINTR) => continue,
                Some(code) if code == libc::EAGAIN || code == libc::EWOULDBLOCK => {
                    if !committed {
                        return Err(Error::new(ErrorKind::WouldBlock, "completion pipe full"));
                    }
                    let stalled_since = *stalled_since.get_or_insert_with(std::time::Instant::now);
                    if stalled_since.elapsed() >= TORN_WRITE_DEADLINE {
                        return Err(Error::new(
                            ErrorKind::TimedOut,
                            "torn completion write; pipe stayed full after a short write",
                        ));
                    }
                    if backoff.is_zero() {
                        std::thread::yield_now();
                        backoff = std::time::Duration::from_micros(50);
                    } else {
                        std::thread::sleep(backoff);
                        backoff = (backoff * 2).min(WRITE_TICKET_MAX_BACKOFF);
                    }
                    continue;
                }
                _ => return Err(err),
            }
        } else if n == 0 {
            return Err(Error::new(ErrorKind::WriteZero, "pipe write zero bytes"));
        } else {
            committed = true;
            stalled_since = None;
            backoff = std::time::Duration::ZERO;
            remaining = &remaining[n as usize..];
        }
    }

    Ok(())
}

/// Makes sure the pipe behind `handle` can hold `bytes` unread bytes.
pub fn ensure_pipe_capacity(handle: WakeHandle, bytes: usize) -> std::result::Result<(), String> {
    #[cfg(target_os = "linux")]
    unsafe {
        let fd = handle_to_fd(handle).map_err(|e| e.to_string())?;
        let cur = libc::fcntl(fd, libc::F_GETPIPE_SZ);
        if cur < 0 || cur as usize >= bytes {
            return Ok(());
        }
        let want = match libc::c_int::try_from(bytes) {
            Ok(w) => w,
            Err(_) => {
                return Err(format!(
                    "completion pipe capacity {} is not representable",
                    bytes
                ))
            }
        };
        if libc::fcntl(fd, libc::F_SETPIPE_SZ, want) < 0 {
            return Err(format!(
                "completion pipe holds {} bytes but this pool needs {} for its unread tickets, \
                 and growing it failed: {} (lower the pool size or raise \
                 /proc/sys/fs/pipe-user-pages-soft)",
                cur,
                bytes,
                Error::last_os_error()
            ));
        }
    }
    #[cfg(not(target_os = "linux"))]
    let _ = (handle, bytes);
    Ok(())
}

/// Checks that `handle` is the write end of a pipe, without changing anything about it.
pub fn check_pipe_write_end(handle: WakeHandle) -> Result<()> {
    let fd = handle_to_fd(handle)?;
    // SAFETY: F_GETFL only reads the descriptor's status flags.
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
    if flags < 0 {
        return Err(Error::last_os_error());
    }
    // SAFETY: `st` is a valid out-pointer and fstat only reads the descriptor.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    if unsafe { libc::fstat(fd, &mut st) } != 0 {
        return Err(Error::last_os_error());
    }
    if st.st_mode & libc::S_IFMT != libc::S_IFIFO {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "descriptor is not a pipe",
        ));
    }
    let access = flags & libc::O_ACCMODE;
    if access != libc::O_WRONLY && access != libc::O_RDWR {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "descriptor is not open for writing",
        ));
    }
    Ok(())
}

/// Sets the given file descriptor to non-blocking mode (`O_NONBLOCK`).
///
/// On Apple it then sets `F_SETNOSIGPIPE`.
pub fn set_nonblocking(handle: WakeHandle) -> Result<()> {
    let fd = handle_to_fd(handle)?;
    set_nonblocking_with(fd, libc_fcntl)
}

fn libc_fcntl(fd: i32, cmd: libc::c_int, arg: libc::c_int) -> libc::c_int {
    // SAFETY: the caller owns `fd` for this call. `F_GETFL` only reads;
    // `F_SETFL` and `F_SETNOSIGPIPE` only change that descriptor's flags.
    unsafe { libc::fcntl(fd, cmd, arg) }
}

/// [`set_nonblocking`] with the `fcntl` supplied, so a test can fail the call
/// after `O_NONBLOCK` is set without closing the descriptor.
pub(crate) fn set_nonblocking_with(
    fd: i32,
    mut fcntl: impl FnMut(i32, libc::c_int, libc::c_int) -> libc::c_int,
) -> Result<()> {
    if fd < 0 {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "invalid file descriptor",
        ));
    }
    let flags = fcntl(fd, libc::F_GETFL, 0);
    if flags < 0 {
        return Err(Error::last_os_error());
    }
    if fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) < 0 {
        return Err(Error::last_os_error());
    }
    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "watchos",
        target_os = "tvos"
    ))]
    {
        if fcntl(fd, libc::F_SETNOSIGPIPE, 1) < 0 {
            let err = Error::last_os_error();
            if fcntl(fd, libc::F_SETFL, flags) < 0 {
                return Err(Error::other(format!(
                    "F_SETNOSIGPIPE failed ({err}) and restoring status flags failed: {}",
                    Error::last_os_error()
                )));
            }
            return Err(err);
        }
    }
    Ok(())
}

/// Closes a wake handle (POSIX file descriptor) once, never retried.
pub fn close_wake_handle(handle: WakeHandle) {
    if let Ok(fd) = handle_to_fd(handle) {
        close_fd_with(fd, |fd| {
            // SAFETY: closing a descriptor number the caller owns; never retried on EINTR.
            unsafe { libc::close(fd) }
        });
    }
}

/// Closes a file descriptor (alias for [`close_wake_handle`]).
pub fn close_fd(handle: WakeHandle) {
    close_wake_handle(handle);
}

/// [`close_fd`] with the close itself supplied, so a test can count the closes
/// a call makes.
pub(crate) fn close_fd_with(fd: i32, close: impl FnOnce(i32) -> i32) {
    if fd >= 0 {
        close(fd);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn install_or_panic() -> SigAltStackGuard {
        match install_sigaltstack() {
            Some(g) => g,
            None => panic!("could not install our sigaltstack"),
        }
    }

    fn current_altstack() -> libc::stack_t {
        // SAFETY: a null new stack only reads the thread's current one.
        unsafe {
            let mut cur: libc::stack_t = std::mem::zeroed();
            assert_eq!(libc::sigaltstack(std::ptr::null(), &mut cur), 0);
            cur
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)] // sigaltstack(2) and mmap: not Miri-runnable
    fn guard_drop_leaves_a_foreign_sigaltstack_installed() {
        let outcome = std::thread::spawn(|| {
            let guard = install_or_panic();
            let mut foreign_mem = vec![0u8; SIGALTSTACK_MIN].into_boxed_slice();
            // SAFETY: `foreign_mem` outlives its installation, removed below.
            unsafe {
                let ss = libc::stack_t {
                    ss_sp: foreign_mem.as_mut_ptr().cast(),
                    ss_flags: 0,
                    ss_size: foreign_mem.len(),
                };
                assert_eq!(libc::sigaltstack(&ss, std::ptr::null_mut()), 0);
            }
            drop(guard);
            let cur = current_altstack();
            let kept = std::ptr::eq(cur.ss_sp.cast::<u8>(), foreign_mem.as_ptr())
                && cur.ss_flags & libc::SS_DISABLE == 0;
            // SAFETY: not running on it.
            unsafe {
                let mut off: libc::stack_t = std::mem::zeroed();
                off.ss_flags = libc::SS_DISABLE;
                off.ss_size = foreign_mem.len();
                let _ = libc::sigaltstack(&off, std::ptr::null_mut());
            }
            kept
        })
        .join();
        let Ok(outcome) = outcome else {
            panic!("the sigaltstack thread panicked");
        };
        assert!(outcome, "the guard's drop clobbered a foreign sigaltstack");
    }

    #[test]
    #[cfg_attr(miri, ignore)] // sigaltstack(2) and mmap: not Miri-runnable
    fn guard_drop_disables_and_unmaps_its_own_sigaltstack() {
        let result = std::thread::spawn(|| {
            let guard = install_or_panic();
            let (base, len) = (guard.map_base as usize, guard.map_len);
            while unmapped_record::take(base, len) {}
            drop(guard);
            let cur = current_altstack();
            (
                base,
                len,
                cur.ss_flags & libc::SS_DISABLE != 0,
                unmapped_record::take(base, len),
            )
        })
        .join();
        let Ok((base, len, disabled, unmapped)) = result else {
            panic!("the sigaltstack thread panicked");
        };
        assert!(disabled, "our stack was left installed");
        assert!(
            unmapped,
            "the guard's drop did not munmap exactly {len} bytes at {base:#x} on the normal path"
        );
    }

    fn pipe_ends() -> (i32, i32) {
        let mut fds = [0i32; 2];
        // SAFETY: fds is a valid two-element out array.
        let rc = unsafe { libc::pipe(fds.as_mut_ptr()) };
        assert_eq!(rc, 0, "pipe: {}", Error::last_os_error());
        (fds[0], fds[1])
    }

    fn status_flags(fd: i32) -> i32 {
        // SAFETY: F_GETFL on a descriptor this test owns reads its status flags.
        let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
        assert!(flags >= 0, "F_GETFL: {}", Error::last_os_error());
        flags
    }

    fn close_pair(r: i32, w: i32) {
        // SAFETY: both ends belong to this test.
        unsafe {
            libc::close(r);
            libc::close(w);
        }
    }

    fn is_failing_second_call(cmd: libc::c_int) -> bool {
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        {
            cmd == libc::F_SETNOSIGPIPE
        }
        #[cfg(not(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        )))]
        {
            cmd == libc::F_SETFL
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_sets_nonblock_and_on_apple_nosigpipe() {
        let (r, w) = pipe_ends();
        let before = status_flags(w);
        assert_eq!(before & libc::O_NONBLOCK, 0, "a fresh pipe is blocking");
        match set_nonblocking(w as WakeHandle) {
            Ok(()) => {}
            Err(e) => panic!("set_nonblocking: {e}"),
        }
        let after = status_flags(w);
        assert_eq!(
            after & libc::O_NONBLOCK,
            libc::O_NONBLOCK,
            "O_NONBLOCK must be set: before {before:#x}, after {after:#x}"
        );
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        {
            let nosig = unsafe { libc::fcntl(w, libc::F_GETNOSIGPIPE) };
            assert_eq!(nosig, 1, "NOSIGPIPE must be set");
        }
        close_pair(r, w);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_leaves_flags_unchanged_when_the_second_call_fails() {
        let (r, w) = pipe_ends();
        let before = status_flags(w);
        assert_eq!(before & libc::O_NONBLOCK, 0, "a fresh pipe is blocking");
        let mut failed_second = false;
        let mut applied_nonblock = false;
        let result = set_nonblocking_with(w, |fd, cmd, arg| {
            if is_failing_second_call(cmd) {
                failed_second = true;
                return -1;
            }
            if cmd == libc::F_SETFL && (arg & libc::O_NONBLOCK) != 0 {
                applied_nonblock = true;
            }
            unsafe { libc::fcntl(fd, cmd, arg) }
        });
        assert!(
            failed_second,
            "the seam never issued the second call, so this test checked nothing"
        );
        if let Ok(()) = result {
            panic!("a failed second fcntl was reported as success");
        }
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        {
            assert!(
                applied_nonblock,
                "O_NONBLOCK was never applied before the failing call"
            );
            let nosig = unsafe { libc::fcntl(w, libc::F_GETNOSIGPIPE) };
            assert_eq!(nosig, 0, "a failed F_SETNOSIGPIPE left NOSIGPIPE set");
        }
        #[cfg(not(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        )))]
        {
            assert!(
                !applied_nonblock,
                "on this target the failing call is F_SETFL, so O_NONBLOCK must not be applied"
            );
        }
        assert_eq!(
            status_flags(w),
            before,
            "second-call failure must leave status flags as they were"
        );
        close_pair(r, w);
    }

    fn write_errno(value: i32) {
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        unsafe {
            *libc::__error() = value;
        }
        #[cfg(target_os = "linux")]
        unsafe {
            *libc::__errno_location() = value;
        }
        #[cfg(not(any(
            target_os = "linux",
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        )))]
        {
            let _ = value;
        }
    }

    fn set_status(fd: i32, flags: i32) {
        let rc = unsafe { libc::fcntl(fd, libc::F_SETFL, flags) };
        assert_eq!(rc, 0, "F_SETFL: {}", Error::last_os_error());
    }

    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "watchos",
        target_os = "tvos"
    ))]
    fn nosigpipe(fd: i32) -> i32 {
        unsafe { libc::fcntl(fd, libc::F_GETNOSIGPIPE) }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "watchos",
        target_os = "tvos"
    ))]
    fn set_nonblocking_restores_preexisting_nonblock_and_append() {
        let (r, w) = pipe_ends();
        let base = status_flags(w);
        set_status(w, base | libc::O_NONBLOCK | libc::O_APPEND);
        let before = status_flags(w);
        assert_ne!(before & libc::O_NONBLOCK, 0, "O_NONBLOCK did not stick");
        assert_ne!(before & libc::O_APPEND, 0, "O_APPEND did not stick");
        assert_eq!(nosigpipe(w), 0, "a fresh pipe must not have NOSIGPIPE");
        let mut nosig_calls = 0;
        let result = set_nonblocking_with(w, |fd, cmd, arg| {
            if cmd == libc::F_SETNOSIGPIPE {
                nosig_calls += 1;
                write_errno(libc::EPERM);
                return -1;
            }
            unsafe { libc::fcntl(fd, cmd, arg) }
        });
        assert_eq!(
            nosig_calls, 1,
            "F_SETNOSIGPIPE was not the call that failed"
        );
        match result {
            Err(_) => {}
            Ok(()) => panic!("a failed F_SETNOSIGPIPE was reported as success"),
        }
        assert_eq!(
            status_flags(w),
            before,
            "rollback must keep pre-existing O_NONBLOCK and O_APPEND"
        );
        assert_eq!(nosigpipe(w), 0, "a failed F_SETNOSIGPIPE applied NOSIGPIPE");
        close_pair(r, w);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_stops_when_getfl_fails_without_touching_errno() {
        let (r, w) = pipe_ends();
        let before = status_flags(w);
        let mut calls = Vec::new();
        write_errno(0);
        let result = set_nonblocking_with(w, |_, cmd, arg| {
            calls.push((cmd, arg));
            -1
        });
        assert_eq!(
            calls,
            vec![(libc::F_GETFL, 0)],
            "a failed F_GETFL must be the only fcntl"
        );
        match result {
            Err(_) => {}
            Ok(()) => panic!("F_GETFL returning -1 was reported as success"),
        }
        assert_eq!(status_flags(w), before, "a failed F_GETFL changed flags");
        close_pair(r, w);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_on_an_unopened_fd_reports_ebadf() {
        match set_nonblocking(i32::MAX as WakeHandle) {
            Err(e) => assert_eq!(
                e.raw_os_error(),
                Some(libc::EBADF),
                "real F_GETFL failure must surface errno, got {e}"
            ),
            Ok(()) => panic!("set_nonblocking(i32::MAX) succeeded"),
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_does_not_continue_when_setting_nonblock_fails() {
        let (r, w) = pipe_ends();
        let base = status_flags(w);
        set_status(w, base | libc::O_APPEND);
        let before = status_flags(w);
        assert_ne!(before & libc::O_APPEND, 0, "O_APPEND did not stick");
        assert_eq!(before & libc::O_NONBLOCK, 0, "O_NONBLOCK was already set");
        let mut calls = Vec::new();
        let result = set_nonblocking_with(w, |_, cmd, arg| {
            calls.push(cmd);
            if cmd == libc::F_SETFL && (arg & libc::O_NONBLOCK) != 0 {
                write_errno(libc::EIO);
                return -1;
            }
            if cmd == libc::F_GETFL {
                return before;
            }
            panic!("unexpected fcntl cmd {cmd}");
        });
        assert_eq!(
            calls,
            vec![libc::F_GETFL, libc::F_SETFL],
            "F_SETNOSIGPIPE ran after F_SETFL failed: {calls:?}"
        );
        match result {
            Err(e) => assert_eq!(e.raw_os_error(), Some(libc::EIO), "{e}"),
            Ok(()) => panic!("a failed F_SETFL was reported as success"),
        }
        assert_eq!(status_flags(w), before, "a failed F_SETFL changed flags");
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        assert_eq!(nosigpipe(w), 0, "NOSIGPIPE was set without F_SETNOSIGPIPE");
        close_pair(r, w);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "watchos",
        target_os = "tvos"
    ))]
    fn set_nonblocking_reports_both_failures_when_restore_fails() {
        let (r, w) = pipe_ends();
        let before = status_flags(w);
        assert_eq!(before & libc::O_NONBLOCK, 0, "a fresh pipe is blocking");
        let mut setfl = 0;
        let result = set_nonblocking_with(w, |fd, cmd, arg| {
            if cmd == libc::F_SETNOSIGPIPE {
                write_errno(libc::EPERM);
                return -1;
            }
            if cmd == libc::F_SETFL {
                setfl += 1;
                if setfl == 1 {
                    return unsafe { libc::fcntl(fd, cmd, arg) };
                }
                write_errno(libc::EIO);
                return -1;
            }
            unsafe { libc::fcntl(fd, cmd, arg) }
        });
        assert_eq!(
            setfl, 2,
            "restore F_SETFL did not go through the injected fcntl"
        );
        let msg = match result {
            Err(e) => e.to_string(),
            Ok(()) => panic!("a failed restore was reported as success"),
        };
        assert!(msg.contains("F_SETNOSIGPIPE failed"), "{msg}");
        assert!(msg.contains("restoring status flags failed"), "{msg}");
        assert!(msg.contains(&format!("os error {}", libc::EPERM)), "{msg}");
        assert!(msg.contains(&format!("os error {}", libc::EIO)), "{msg}");
        assert_ne!(status_flags(w) & libc::O_NONBLOCK, 0);
        assert_eq!(nosigpipe(w), 0);
        close_pair(r, w);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "watchos",
        target_os = "tvos"
    ))]
    fn set_nonblocking_still_errs_when_injected_failures_leave_errno_at_zero() {
        let (r, w) = pipe_ends();
        write_errno(0);
        let mut setfl = 0;
        let result = set_nonblocking_with(w, |fd, cmd, arg| {
            if cmd == libc::F_SETNOSIGPIPE || (cmd == libc::F_SETFL && setfl == 1) {
                return -1;
            }
            if cmd == libc::F_SETFL {
                setfl += 1;
                return unsafe { libc::fcntl(fd, cmd, arg) };
            }
            unsafe { libc::fcntl(fd, cmd, arg) }
        });
        match result {
            Err(e) => {
                let msg = e.to_string();
                assert!(msg.contains("F_SETNOSIGPIPE failed"), "{msg}");
                assert!(msg.contains("restoring status flags failed"), "{msg}");
            }
            Ok(()) => panic!("errno 0 turned a failed fcntl into success"),
        }
        close_pair(r, w);
    }

    #[test]
    fn set_nonblocking_rejects_a_negative_descriptor_without_fcntl() {
        for fd in [-1, i32::MIN] {
            let mut calls = 0;
            let result = set_nonblocking_with(fd, |_, _, _| {
                calls += 1;
                -1
            });
            assert_eq!(calls, 0, "fd {fd} issued fcntl");
            match result {
                Err(e) => assert_eq!(e.kind(), ErrorKind::InvalidInput, "{e}"),
                Ok(()) => panic!("negative fd {fd} was accepted"),
            }
        }
        match set_nonblocking(INVALID_WAKE_HANDLE) {
            Err(e) => assert_eq!(e.kind(), ErrorKind::InvalidInput, "{e}"),
            Ok(()) => panic!("set_nonblocking(INVALID_WAKE_HANDLE) was accepted"),
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn set_nonblocking_keeps_append_while_setting_nonblock() {
        let (r, w) = pipe_ends();
        let base = status_flags(w);
        set_status(w, base | libc::O_APPEND);
        let before = status_flags(w);
        assert_ne!(before & libc::O_APPEND, 0, "O_APPEND did not stick");
        assert_eq!(before & libc::O_NONBLOCK, 0, "O_NONBLOCK was already set");
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        assert_eq!(nosigpipe(w), 0, "NOSIGPIPE was already set");
        match set_nonblocking(w as WakeHandle) {
            Ok(()) => {}
            Err(e) => panic!("set_nonblocking: {e}"),
        }
        let after = status_flags(w);
        assert_eq!(
            after & (libc::O_NONBLOCK | libc::O_APPEND),
            libc::O_NONBLOCK | libc::O_APPEND,
            "before {before:#x}, after {after:#x}"
        );
        assert_eq!(
            after & !libc::O_NONBLOCK,
            before & !libc::O_NONBLOCK,
            "success cleared a status bit other than adding O_NONBLOCK"
        );
        #[cfg(any(
            target_os = "macos",
            target_os = "ios",
            target_os = "watchos",
            target_os = "tvos"
        ))]
        assert_eq!(nosigpipe(w), 1, "NOSIGPIPE must be set");
        close_pair(r, w);
    }

    #[test]
    fn close_fd_makes_exactly_one_close_and_none_for_a_released_descriptor() {
        let mut calls: Vec<i32> = Vec::new();
        close_fd_with(7, |fd| {
            calls.push(fd);
            0
        });
        assert_eq!(calls, vec![7], "exactly one close of the descriptor");

        for released in [-1, i32::MIN] {
            close_fd_with(released, |fd| panic!("closed released descriptor {fd}"));
        }
    }

    fn tiny_socketpair() -> (i32, i32) {
        let mut fds = [0i32; 2];
        let rc = unsafe { libc::socketpair(libc::AF_UNIX, libc::SOCK_STREAM, 0, fds.as_mut_ptr()) };
        assert_eq!(rc, 0, "socketpair: {}", Error::last_os_error());
        let small: libc::c_int = 1024;
        for fd in fds {
            unsafe {
                libc::setsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_SNDBUF,
                    &small as *const _ as *const libc::c_void,
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
                libc::setsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_RCVBUF,
                    &small as *const _ as *const libc::c_void,
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            }
        }
        if let Err(e) = set_nonblocking(fds[0] as WakeHandle) {
            panic!("writer end non-blocking: {e}");
        }
        (fds[0], fds[1])
    }

    fn pattern(len: usize) -> Vec<u8> {
        (0..len).map(|i| (i % 251) as u8).collect()
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn write_record_attempt_reports_would_block_when_nothing_was_committed() {
        let (w, r) = tiny_socketpair();
        loop {
            let one = [0u8; 1];
            let n = unsafe { libc::write(w, one.as_ptr() as *const libc::c_void, 1) };
            if n < 0 {
                break;
            }
        }
        let err = write_record_attempt(w as WakeHandle, &[1u8; 16])
            .expect_err("a full socket cannot take a record");
        assert_eq!(err.kind(), ErrorKind::WouldBlock, "got {err}");
        close_fd(w as WakeHandle);
        close_fd(r as WakeHandle);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn write_record_attempt_finishes_a_short_write_by_retrying() {
        let (w, r) = tiny_socketpair();
        let record = pattern(256 * 1024);
        let want = record.clone();
        let reader = std::thread::spawn(move || {
            let mut got = Vec::with_capacity(want.len());
            let mut chunk = [0u8; 1024];
            while got.len() < want.len() {
                let n =
                    unsafe { libc::read(r, chunk.as_mut_ptr() as *mut libc::c_void, chunk.len()) };
                if n > 0 {
                    got.extend_from_slice(&chunk[..n as usize]);
                    std::thread::sleep(std::time::Duration::from_micros(200));
                } else if n == 0 {
                    break;
                }
            }
            close_fd(r as WakeHandle);
            got
        });
        let started = std::time::Instant::now();
        if let Err(e) = write_record_attempt(w as WakeHandle, &record) {
            panic!("the retry path must finish the record: {e}");
        }
        let waited = started.elapsed();
        let got = match reader.join() {
            Ok(g) => g,
            Err(_) => panic!("reader thread panicked"),
        };
        close_fd(w as WakeHandle);
        assert_eq!(got.len(), record.len(), "bytes lost or duplicated");
        assert!(got == record, "record bytes reordered or corrupted");
        assert!(
            waited >= std::time::Duration::from_millis(20),
            "finished in {waited:?}: the short-write retry never ran"
        );
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn write_record_attempt_times_out_on_a_torn_write() {
        let (w, r) = tiny_socketpair();
        let record = pattern(1 << 20);
        let err = write_record_attempt(w as WakeHandle, &record)
            .expect_err("a stalled reader must not hang the writer");
        assert_eq!(err.kind(), ErrorKind::TimedOut, "got {err}");
        assert!(
            err.to_string().contains("torn completion write"),
            "message must say the record is torn, got: {err}"
        );
        let mut avail: libc::c_int = 0;
        unsafe { libc::ioctl(r, libc::FIONREAD, &mut avail) };
        assert!(
            avail > 0,
            "no bytes were committed, so this was not a torn write"
        );
        close_fd(w as WakeHandle);
        close_fd(r as WakeHandle);
    }
}
