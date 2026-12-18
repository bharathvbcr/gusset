//! Windows system interfaces: stack guarantee + VEH, stack limit query, and named-pipe wake writes (R8, I4, I5).
#![allow(unsafe_code)]

use super::{WakeHandle, INVALID_WAKE_HANDLE, TORN_WRITE_DEADLINE, WRITE_TICKET_MAX_BACKOFF};
use std::ffi::c_void;
use std::io::{Error, ErrorKind, Result};
use std::ptr;

/// Minimum stack guarantee reserved for Windows stack-overflow exception handling (64 KiB,
/// matching `SIGALTSTACK_MIN` on Unix).
pub const SIGALTSTACK_MIN: usize = 64 * 1024;

const FILE_TYPE_PIPE: u32 = 0x0003;
const PIPE_NOWAIT: u32 = 0x0000_0001;
const ERROR_BROKEN_PIPE: u32 = 109;
const ERROR_NO_DATA: u32 = 232;
const ERROR_PIPE_NOT_CONNECTED: u32 = 233;
const ERROR_PIPE_LISTENING: u32 = 536;
const EXCEPTION_CONTINUE_SEARCH: i32 = 0;

// Direct kernel32 bindings keep the crate dependency-free (no windows-sys crate)
// and avoid introducing any `#[repr(C)]` structs outside the verified ABI set
// checked by `ffi/fields.rs`.
#[link(name = "kernel32")]
extern "system" {
    fn GetCurrentThreadStackLimits(low_limit: *mut usize, high_limit: *mut usize);
    fn SetThreadStackGuarantee(stack_size_in_bytes: *mut u32) -> i32;
    fn AddVectoredExceptionHandler(
        first: u32,
        handler: unsafe extern "system" fn(*mut c_void) -> i32,
    ) -> *mut c_void;
    fn RemoveVectoredExceptionHandler(handle: *mut c_void) -> u32;
    fn GetFileType(file: *mut c_void) -> u32;
    fn GetHandleInformation(object: *mut c_void, flags: *mut u32) -> i32;
    fn SetNamedPipeHandleState(
        named_pipe: *mut c_void,
        mode: *const u32,
        max_collection_count: *const u32,
        collect_data_timeout: *const u32,
    ) -> i32;
    fn WriteFile(
        file: *mut c_void,
        buffer: *const c_void,
        bytes_to_write: u32,
        bytes_written: *mut u32,
        overlapped: *mut c_void,
    ) -> i32;
    fn CloseHandle(object: *mut c_void) -> i32;
    fn GetLastError() -> u32;
}

/// No-op on Windows: there is no `SIGPIPE` signal (broken pipe surfaces as
/// `ERROR_BROKEN_PIPE` / `ERROR_PIPE_NOT_CONNECTED` from `WriteFile`).
pub fn block_sigpipe_on_this_thread() -> bool {
    true
}

/// Vectored exception handler installed on worker threads alongside
/// `SetThreadStackGuarantee`.
///
/// Always returns `EXCEPTION_CONTINUE_SEARCH` so Go's runtime and standard
/// Windows SEH/VEH chains still observe every exception, while the guaranteed
/// stack space ensures exception dispatch has 64 KiB available even on stack
/// overflow.
unsafe extern "system" fn worker_vectored_exception_handler(_exception_info: *mut c_void) -> i32 {
    EXCEPTION_CONTINUE_SEARCH
}

/// RAII guard that removes the worker thread's Vectored Exception Handler on exit (R8).
pub struct SigAltStackGuard {
    veh_handle: *mut c_void,
}

impl Drop for SigAltStackGuard {
    fn drop(&mut self) {
        if !self.veh_handle.is_null() {
            // SAFETY: `veh_handle` was returned by `AddVectoredExceptionHandler`
            // and is removed once on drop.
            unsafe {
                RemoveVectoredExceptionHandler(self.veh_handle);
            }
            self.veh_handle = ptr::null_mut();
        }
    }
}

/// Queries the calling thread's stack size in bytes via `GetCurrentThreadStackLimits`.
pub fn current_thread_stack_size() -> Option<usize> {
    let mut low: usize = 0;
    let mut high: usize = 0;
    // SAFETY: both pointers refer to valid stack variables.
    unsafe {
        GetCurrentThreadStackLimits(&mut low, &mut high);
    }
    high.checked_sub(low).filter(|&size| size > 0)
}

/// Returns the stack guarantee size in bytes for worker threads.
pub fn sigaltstack_size() -> usize {
    SIGALTSTACK_MIN
}

/// Configures worker thread stack-overflow protection via `SetThreadStackGuarantee`
/// and registers a Vectored Exception Handler (VEH).
pub fn install_sigaltstack() -> Option<SigAltStackGuard> {
    let mut guarantee: u32 = SIGALTSTACK_MIN as u32;
    // SAFETY: `guarantee` is a valid mutable u32 pointer.
    let ok = unsafe { SetThreadStackGuarantee(&mut guarantee) };
    if ok == 0 {
        return None;
    }
    // Register at the end of the VEH chain (first = 0) so Go's runtime VEH
    // runs first while the thread's 64 KiB stack guarantee is active.
    // SAFETY: `worker_vectored_exception_handler` has the exact `PVECTORED_EXCEPTION_HANDLER` ABI.
    let veh_handle = unsafe { AddVectoredExceptionHandler(0, worker_vectored_exception_handler) };
    if veh_handle.is_null() {
        return None;
    }
    Some(SigAltStackGuard { veh_handle })
}

/// Returns whether `handle` is syntactically a valid Windows `HANDLE` value
/// (neither null `0` nor `INVALID_HANDLE_VALUE` / `INVALID_WAKE_HANDLE`).
pub fn is_valid_wake_handle_value(handle: WakeHandle) -> bool {
    handle != 0 && handle != INVALID_WAKE_HANDLE
}

fn wake_handle_to_raw(handle: WakeHandle) -> Result<*mut c_void> {
    if !is_valid_wake_handle_value(handle) {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid wake handle"));
    }
    Ok(handle as *mut c_void)
}

/// Checks that `handle` is an open pipe handle without modifying or closing it.
pub fn check_pipe_write_end(handle: WakeHandle) -> Result<()> {
    let raw = wake_handle_to_raw(handle)?;
    let mut flags: u32 = 0;
    // SAFETY: `GetHandleInformation` only queries the handle without closing or mutating it.
    if unsafe { GetHandleInformation(raw, &mut flags) } == 0 {
        return Err(Error::last_os_error());
    }
    // SAFETY: `raw` is a validated open kernel handle.
    let file_type = unsafe { GetFileType(raw) };
    if file_type != FILE_TYPE_PIPE {
        return Err(Error::new(ErrorKind::InvalidInput, "handle is not a pipe"));
    }
    Ok(())
}

/// Configures the named pipe write handle for non-blocking writes (`PIPE_NOWAIT`).
pub fn set_nonblocking(handle: WakeHandle) -> Result<()> {
    let raw = wake_handle_to_raw(handle)?;
    let mode: u32 = PIPE_NOWAIT;
    // SAFETY: `mode` is a valid pointer and the optional collection parameters are null.
    if unsafe { SetNamedPipeHandleState(raw, &mode, ptr::null(), ptr::null()) } == 0 {
        return Err(Error::last_os_error());
    }
    Ok(())
}

/// No-op on Windows: named pipe buffer sizes are configured at `CreateNamedPipeW` time.
pub fn ensure_pipe_capacity(_handle: WakeHandle, _bytes: usize) -> std::result::Result<(), String> {
    Ok(())
}

/// One non-blocking attempt to write a whole completion record to the Windows named pipe.
///
/// Returns [`ErrorKind::WouldBlock`] when the pipe buffer is full and no byte of this
/// record has been committed. Returns [`ErrorKind::BrokenPipe`] when the reader has closed.
pub fn write_record_attempt(handle: WakeHandle, bytes: &[u8]) -> Result<()> {
    let raw = wake_handle_to_raw(handle)?;

    let mut remaining = bytes;
    let mut committed = false;
    let mut stalled_since: Option<std::time::Instant> = None;
    let mut backoff = std::time::Duration::ZERO;

    while !remaining.is_empty() {
        let to_write = u32::try_from(remaining.len()).unwrap_or(u32::MAX);
        let mut written: u32 = 0;
        // SAFETY: `raw` is owned by the handle under `pipe_write_lock`, `remaining` is
        // valid for `to_write` bytes, and `written` is a valid out-pointer.
        let ok = unsafe {
            WriteFile(
                raw,
                remaining.as_ptr() as *const c_void,
                to_write,
                &mut written,
                ptr::null_mut(),
            )
        };

        if ok == 0 {
            let code = unsafe { GetLastError() };
            match code {
                ERROR_NO_DATA | ERROR_PIPE_LISTENING => {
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
                ERROR_BROKEN_PIPE | ERROR_PIPE_NOT_CONNECTED => {
                    return Err(Error::new(ErrorKind::BrokenPipe, "completion pipe closed"));
                }
                _ => return Err(Error::from_raw_os_error(code as i32)),
            }
        } else if written == 0 {
            // In PIPE_NOWAIT mode, WriteFile succeeds with 0 bytes written when the
            // pipe buffer has no room.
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
        } else {
            committed = true;
            stalled_since = None;
            backoff = std::time::Duration::ZERO;
            remaining = &remaining[written as usize..];
        }
    }

    Ok(())
}

/// Closes a Windows wake `HANDLE` once. Ignores `0` and `INVALID_WAKE_HANDLE`.
pub fn close_handle(handle: WakeHandle) {
    if is_valid_wake_handle_value(handle) {
        // SAFETY: closing a handle owned by this `Handle` under `pipe_write_lock`.
        unsafe {
            CloseHandle(handle as *mut c_void);
        }
    }
}
