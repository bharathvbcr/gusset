//! Windows-specific worker hardening and overlapped named-pipe completion wake paths (R8, I4, I5).
#![allow(unsafe_code)]

use super::{
    WakeHandle, INVALID_WAKE_HANDLE, SIGALTSTACK_MIN, TORN_WRITE_DEADLINE, WRITE_TICKET_MAX_BACKOFF,
};
use std::ffi::c_void;
use std::io::{Error, ErrorKind, Result};
use std::sync::Once;

const FILE_TYPE_PIPE: u32 = 0x0003;
const ERROR_IO_PENDING: u32 = 997;
const ERROR_OPERATION_ABORTED: u32 = 995;
const WAIT_OBJECT_0: u32 = 0;
const EXCEPTION_CONTINUE_SEARCH: i32 = 0;
const EXCEPTION_STACK_OVERFLOW: u32 = 0xC000_00FD;

/// Timeout (ms) to wait for an overlapped `WriteFile` that returned
/// `ERROR_IO_PENDING` to finish before cancelling and reporting `WouldBlock`.
/// Normal overlapped named-pipe writes finish in microseconds; a full pipe
/// times out here, cancels safely, and lets `write_completion` back off outside
/// `pipe_write_lock`.
const OVERLAPPED_WRITE_WAIT_MS: u32 = 10;

#[link(name = "kernel32")]
extern "system" {
    fn GetCurrentThreadStackLimits(low_limit: *mut usize, high_limit: *mut usize);
    fn SetThreadStackGuarantee(stack_size_in_bytes: *mut u32) -> i32;
    fn AddVectoredExceptionHandler(
        first: u32,
        handler: unsafe extern "system" fn(*mut c_void) -> i32,
    ) -> *mut c_void;
    fn GetFileType(h_file: *mut c_void) -> u32;
    fn WriteFile(
        h_file: *mut c_void,
        lp_buffer: *const u8,
        n_number_of_bytes_to_write: u32,
        lp_number_of_bytes_written: *mut u32,
        lp_overlapped: *mut c_void,
    ) -> i32;
    fn GetOverlappedResult(
        h_file: *mut c_void,
        lp_overlapped: *mut c_void,
        lp_number_of_bytes_transferred: *mut u32,
        b_wait: i32,
    ) -> i32;
    fn CancelIoEx(h_file: *mut c_void, lp_overlapped: *mut c_void) -> i32;
    fn CreateEventW(
        lp_event_attributes: *mut c_void,
        b_manual_reset: i32,
        b_initial_state: i32,
        lp_name: *const u16,
    ) -> *mut c_void;
    fn WaitForSingleObject(h_handle: *mut c_void, dw_milliseconds: u32) -> u32;
    fn CloseHandle(h_object: *mut c_void) -> i32;
    fn GetLastError() -> u32;
}

/// Validates a Windows `HANDLE` passed as `WakeHandle`.
fn validate_handle(handle: WakeHandle) -> Result<*mut c_void> {
    if handle == 0 || handle == INVALID_WAKE_HANDLE {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "wake_handle is invalid",
        ));
    }
    Ok(handle as *mut c_void)
}

/// No-op on Windows: Windows has no `SIGPIPE`.
pub fn block_sigpipe_on_this_thread() -> bool {
    true
}

/// RAII guard for per-worker stack guarantee on Windows (R8, I5).
pub struct SigAltStackGuard {
    _private: (),
}

/// Vectored Exception Handler registered once for the process.
///
/// Go's runtime owns fatal exception handling on Windows, just as it owns
/// signal handlers on Unix. This handler always returns
/// `EXCEPTION_CONTINUE_SEARCH` so Go's own handler runs on the stack space
/// reserved by `SetThreadStackGuarantee`.
unsafe extern "system" fn veh_handler(exception_pointers: *mut c_void) -> i32 {
    if !exception_pointers.is_null() {
        // EXCEPTION_POINTERS begins with `ExceptionRecord: *const EXCEPTION_RECORD`,
        // and EXCEPTION_RECORD begins with `ExceptionCode: u32`.
        let record_ptr = unsafe { *(exception_pointers as *const *const u32) };
        if !record_ptr.is_null() {
            let code = unsafe { *record_ptr };
            if code == EXCEPTION_STACK_OVERFLOW {
                // Continue search so Go's runtime handler runs on the guaranteed stack.
                return EXCEPTION_CONTINUE_SEARCH;
            }
        }
    }
    EXCEPTION_CONTINUE_SEARCH
}

static VEH_INIT: Once = Once::new();

fn ensure_veh_registered() {
    VEH_INIT.call_once(|| {
        // SAFETY: `veh_handler` has the required `extern "system"` signature
        // and never unwinds.
        unsafe {
            let _ = AddVectoredExceptionHandler(1, veh_handler);
        }
    });
}

/// Reports the calling OS thread's reserved stack size via
/// `GetCurrentThreadStackLimits`.
pub fn current_thread_stack_size() -> Option<usize> {
    let mut low: usize = 0;
    let mut high: usize = 0;
    // SAFETY: both pointers are valid writable locals.
    unsafe {
        GetCurrentThreadStackLimits(&mut low, &mut high);
    }
    high.checked_sub(low).filter(|&size| size > 0)
}

/// Size of each worker's stack guarantee on Windows.
pub fn sigaltstack_size() -> usize {
    SIGALTSTACK_MIN
}

/// Ensures the process-wide VEH is registered and reserves at least
/// `SIGALTSTACK_MIN` (64 KiB) of stack guarantee on the calling worker thread
/// via `SetThreadStackGuarantee`.
pub fn install_sigaltstack() -> Option<SigAltStackGuard> {
    ensure_veh_registered();
    let mut guarantee = SIGALTSTACK_MIN as u32;
    // SAFETY: `guarantee` is a valid writable `u32` in/out parameter.
    let ok = unsafe { SetThreadStackGuarantee(&mut guarantee) };
    if ok != 0 {
        Some(SigAltStackGuard { _private: () })
    } else {
        None
    }
}

/// RAII guard for a Win32 event `HANDLE`.
struct EventGuard(*mut c_void);

impl Drop for EventGuard {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: this guard owns the event handle.
            unsafe {
                let _ = CloseHandle(self.0);
            }
        }
    }
}

/// Overlapped `WriteFile` attempt on a Windows named-pipe handle.
///
/// Uses a raw word array matching the exact layout of Win32 `OVERLAPPED`
/// (`Internal`, `InternalHigh`, `Offset`/`OffsetHigh`, `hEvent`) without
/// introducing a `#[repr(C)]` struct into the crate's ABI manifest.
pub fn write_record_attempt(handle: WakeHandle, bytes: &[u8]) -> Result<()> {
    let h = validate_handle(handle)?;

    // SAFETY: creates an unnamed, manual-reset, initially non-signaled event.
    let ev = unsafe { CreateEventW(std::ptr::null_mut(), 1, 0, std::ptr::null()) };
    if ev.is_null() {
        return Err(Error::last_os_error());
    }
    let _ev_guard = EventGuard(ev);

    let mut remaining = bytes;
    let mut committed = false;
    let mut stalled_since: Option<std::time::Instant> = None;
    let mut backoff = std::time::Duration::ZERO;

    while !remaining.is_empty() {
        let chunk_len = u32::try_from(remaining.len()).unwrap_or(u32::MAX);

        #[cfg(target_pointer_width = "64")]
        let mut ov: [usize; 4] = [0, 0, 0, ev as usize];
        #[cfg(target_pointer_width = "32")]
        let mut ov: [usize; 5] = [0, 0, 0, 0, ev as usize];

        let mut written: u32 = 0;
        // SAFETY: `h` is a valid overlapped handle, `remaining` and `ov` stay
        // live until the I/O completes or is cancelled and drained below.
        let ok = unsafe {
            WriteFile(
                h,
                remaining.as_ptr(),
                chunk_len,
                &mut written,
                ov.as_mut_ptr().cast::<c_void>(),
            )
        };

        let n: usize = if ok != 0 {
            written as usize
        } else {
            let code = unsafe { GetLastError() };
            if code != ERROR_IO_PENDING {
                return Err(Error::from_raw_os_error(code as i32));
            }
            let wait = unsafe { WaitForSingleObject(ev, OVERLAPPED_WRITE_WAIT_MS) };
            if wait == WAIT_OBJECT_0 {
                let mut transferred: u32 = 0;
                let res = unsafe {
                    GetOverlappedResult(h, ov.as_mut_ptr().cast::<c_void>(), &mut transferred, 0)
                };
                if res == 0 {
                    return Err(Error::last_os_error());
                }
                transferred as usize
            } else {
                // Cancel the pending I/O and wait for the kernel to finish
                // touching `ov` and `remaining` before unwinding the stack frame.
                unsafe {
                    let _ = CancelIoEx(h, ov.as_mut_ptr().cast::<c_void>());
                }
                let mut transferred: u32 = 0;
                let res = unsafe {
                    GetOverlappedResult(h, ov.as_mut_ptr().cast::<c_void>(), &mut transferred, 1)
                };
                if res != 0 && transferred > 0 {
                    transferred as usize
                } else {
                    let err_code = if res == 0 {
                        unsafe { GetLastError() }
                    } else {
                        ERROR_OPERATION_ABORTED
                    };
                    if err_code != ERROR_OPERATION_ABORTED && res == 0 {
                        return Err(Error::from_raw_os_error(err_code as i32));
                    }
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
            }
        };

        if n == 0 {
            return Err(Error::new(ErrorKind::WriteZero, "pipe write zero bytes"));
        }
        committed = true;
        stalled_since = None;
        backoff = std::time::Duration::ZERO;
        remaining = &remaining[n..];
    }

    Ok(())
}

/// Named-pipe buffer capacity is configured at `CreateNamedPipeW` creation time.
pub fn ensure_pipe_capacity(_handle: WakeHandle, _bytes: usize) -> std::result::Result<(), String> {
    Ok(())
}

/// Checks that `handle` is an open Windows pipe handle (`FILE_TYPE_PIPE`).
pub fn check_pipe_write_end(handle: WakeHandle) -> Result<()> {
    let h = validate_handle(handle)?;
    // SAFETY: `GetFileType` only inspects the handle type.
    let ftype = unsafe { GetFileType(h) };
    if ftype != FILE_TYPE_PIPE {
        return Err(Error::new(ErrorKind::InvalidInput, "handle is not a pipe"));
    }
    Ok(())
}

/// Validates the handle; overlapped mode is configured at `CreateFileW` time.
pub fn set_nonblocking(handle: WakeHandle) -> Result<()> {
    let _ = validate_handle(handle)?;
    Ok(())
}

/// Closes a Windows `HANDLE` once.
pub fn close_wake_handle(handle: WakeHandle) {
    if let Ok(h) = validate_handle(handle) {
        // SAFETY: caller owns `h`.
        unsafe {
            let _ = CloseHandle(h);
        }
    }
}

/// Alias for [`close_wake_handle`].
pub fn close_fd(handle: WakeHandle) {
    close_wake_handle(handle);
}
