//! Windows system interfaces: stack limits, SetThreadStackGuarantee + VEH, and Winsock loopback wakes (R8).

use super::{
    IntoWakeHandle, WakeHandle, INVALID_WAKE_HANDLE, SIGALTSTACK_MIN, TORN_WRITE_DEADLINE,
    WRITE_TICKET_MAX_BACKOFF,
};
use std::ffi::c_void;
use std::io::{Error, ErrorKind, Result};
use std::sync::Once;

#[allow(non_camel_case_types)]
type BOOL = i32;
#[allow(non_camel_case_types)]
type DWORD = u32;
#[allow(non_camel_case_types)]
type LONG = i32;
#[allow(non_camel_case_types)]
type ULONG = u32;
#[allow(non_camel_case_types)]
type WORD = u16;
#[allow(non_camel_case_types)]
type SOCKET = usize;
#[allow(non_camel_case_types)]
type PVOID = *mut c_void;
#[allow(non_camel_case_types)]
type c_int = i32;
#[allow(non_camel_case_types)]
type c_char = i8;

const SOCKET_ERROR: c_int = -1;
const SOL_SOCKET: c_int = 0xffff;
const SO_TYPE: c_int = 0x1008;
const SOCK_STREAM: c_int = 1;
const FIONBIO: LONG = 0x8004_667eu32 as LONG;
const WSAEINTR: c_int = 10004;
const WSAEWOULDBLOCK: c_int = 10035;
const EXCEPTION_STACK_OVERFLOW: DWORD = 0xC000_00FD;
const EXCEPTION_CONTINUE_SEARCH: LONG = 0;

type VectoredExceptionHandler = Option<unsafe extern "system" fn(*mut c_void) -> LONG>;

#[link(name = "kernel32")]
extern "system" {
    fn GetCurrentThreadStackLimits(low_limit: *mut usize, high_limit: *mut usize);
    fn SetThreadStackGuarantee(stack_size_in_bytes: *mut ULONG) -> BOOL;
    fn AddVectoredExceptionHandler(first: ULONG, handler: VectoredExceptionHandler) -> PVOID;
}

#[link(name = "ws2_32")]
extern "system" {
    fn WSAStartup(w_version_requested: WORD, lp_wsa_data: *mut c_void) -> c_int;
    fn WSAGetLastError() -> c_int;
    fn getsockopt(
        s: SOCKET,
        level: c_int,
        optname: c_int,
        optval: *mut c_char,
        optlen: *mut c_int,
    ) -> c_int;
    fn ioctlsocket(s: SOCKET, cmd: LONG, argp: *mut ULONG) -> c_int;
    fn send(s: SOCKET, buf: *const c_char, len: c_int, flags: c_int) -> c_int;
    fn closesocket(s: SOCKET) -> c_int;
}

static WINSOCK_INIT: Once = Once::new();
static VEH_INIT: Once = Once::new();

fn ensure_winsock() {
    WINSOCK_INIT.call_once(|| {
        // WSADATA is 408 bytes on 64-bit Windows and 400 bytes on 32-bit Windows.
        // A 512-byte usize-aligned buffer satisfies both size and alignment without
        // declaring an internal #[repr(C)] struct that would trip ffi::fields's
        // crate-wide ABI struct audit.
        let mut wsa_buf = [0usize; 64];
        // Request Winsock 2.2. Go's net package initializes Winsock too, so this
        // is an idempotent reference count bump when hosted inside Go and ensures
        // standalone Rust tests work without prior Winsock init.
        let _ = unsafe { WSAStartup(0x0202, wsa_buf.as_mut_ptr().cast::<c_void>()) };
    });
}

/// Process-wide Vectored Exception Handler registered once for worker stack
/// overflow visibility (I5/R8).
///
/// Workers reserve `SIGALTSTACK_MIN` (64 KiB) via `SetThreadStackGuarantee` so
/// stack-overflow exceptions have room to dispatch through VEH/SEH and Go's
/// runtime handler without double-faulting. Like Unix `sigaltstack`, a Rust
/// stack overflow is still fatal; returning `EXCEPTION_CONTINUE_SEARCH` passes
/// control cleanly to the next handler (Go's VEH / default SEH).
unsafe extern "system" fn stack_overflow_veh(info: *mut c_void) -> LONG {
    if !info.is_null() {
        // EXCEPTION_POINTERS::ExceptionRecord is the first field (offset 0),
        // and EXCEPTION_RECORD::ExceptionCode (DWORD) is its first field (offset 0).
        let record = unsafe { *(info as *const *const DWORD) };
        if !record.is_null() && unsafe { *record } == EXCEPTION_STACK_OVERFLOW {
            return EXCEPTION_CONTINUE_SEARCH;
        }
    }
    EXCEPTION_CONTINUE_SEARCH
}

fn ensure_veh() {
    VEH_INIT.call_once(|| {
        let _ = unsafe { AddVectoredExceptionHandler(1, Some(stack_overflow_veh)) };
    });
}

/// Windows has no `SIGPIPE`; writes to a closed socket return `WSAECONNRESET`
/// or `WSAECONNABORTED` instead of terminating the process.
pub fn block_sigpipe_on_this_thread() -> bool {
    true
}

/// RAII guard for Windows worker stack-overflow protection (R8).
///
/// `SetThreadStackGuarantee` is thread-scoped and released automatically when
/// the OS thread exits.
pub struct SigAltStackGuard {
    _private: (),
}

/// Reports the calling OS thread's reserved stack size via
/// `GetCurrentThreadStackLimits` (R8).
pub fn current_thread_stack_size() -> Option<usize> {
    let mut low: usize = 0;
    let mut high: usize = 0;
    unsafe {
        GetCurrentThreadStackLimits(&mut low, &mut high);
    }
    high.checked_sub(low).filter(|&size| size > 0)
}

/// Size of the per-worker stack-overflow guarantee on Windows.
pub fn sigaltstack_size() -> usize {
    SIGALTSTACK_MIN
}

/// Installs the Windows worker stack-overflow protection: ensures the
/// process-wide VEH is registered and reserves `SIGALTSTACK_MIN` (64 KiB) on
/// the calling thread via `SetThreadStackGuarantee` (I5/R8).
pub fn install_sigaltstack() -> Option<SigAltStackGuard> {
    ensure_veh();
    let mut guarantee: ULONG = SIGALTSTACK_MIN as ULONG;
    let ok = unsafe { SetThreadStackGuarantee(&mut guarantee) };
    if ok == 0 {
        None
    } else {
        Some(SigAltStackGuard { _private: () })
    }
}

/// One non-blocking attempt to send a whole completion record over the Windows
/// loopback TCP wake socket via Winsock `send`.
pub fn write_record_attempt(handle: impl IntoWakeHandle, bytes: &[u8]) -> Result<()> {
    let sock = handle.into_wake_handle();
    if sock == INVALID_WAKE_HANDLE {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid socket handle"));
    }

    let mut remaining = bytes;
    let mut committed = false;
    let mut stalled_since: Option<std::time::Instant> = None;
    let mut backoff = std::time::Duration::ZERO;

    while !remaining.is_empty() {
        let chunk_len = remaining.len().min(c_int::MAX as usize) as c_int;
        let n = unsafe { send(sock, remaining.as_ptr() as *const c_char, chunk_len, 0) };

        if n == SOCKET_ERROR {
            let code = unsafe { WSAGetLastError() };
            match code {
                WSAEINTR => continue,
                WSAEWOULDBLOCK => {
                    if !committed {
                        return Err(Error::new(
                            ErrorKind::WouldBlock,
                            "completion socket buffer full",
                        ));
                    }
                    let stalled_since = *stalled_since.get_or_insert_with(std::time::Instant::now);
                    if stalled_since.elapsed() >= TORN_WRITE_DEADLINE {
                        return Err(Error::new(
                            ErrorKind::TimedOut,
                            "torn completion write; socket stayed full after a short write",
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
                _ => return Err(Error::from_raw_os_error(code)),
            }
        } else if n == 0 {
            return Err(Error::new(ErrorKind::WriteZero, "socket send zero bytes"));
        } else {
            committed = true;
            stalled_since = None;
            backoff = std::time::Duration::ZERO;
            remaining = &remaining[n as usize..];
        }
    }

    Ok(())
}

/// Windows loopback TCP sockets provide >= 64 KiB send buffers by default and
/// do not expose POSIX `F_SETPIPE_SZ`.
pub fn ensure_pipe_capacity(_handle: WakeHandle, _bytes: usize) -> std::result::Result<(), String> {
    Ok(())
}

/// Validates that `handle` is an open Winsock stream socket (`SOCK_STREAM`)
/// without mutating it.
pub fn check_wake_handle(handle: WakeHandle) -> Result<()> {
    if handle == INVALID_WAKE_HANDLE {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid socket handle"));
    }
    ensure_winsock();
    let mut sock_type: c_int = 0;
    let mut opt_len: c_int = std::mem::size_of::<c_int>() as c_int;
    let rc = unsafe {
        getsockopt(
            handle,
            SOL_SOCKET,
            SO_TYPE,
            (&mut sock_type as *mut c_int).cast::<c_char>(),
            &mut opt_len,
        )
    };
    if rc == SOCKET_ERROR {
        return Err(Error::from_raw_os_error(unsafe { WSAGetLastError() }));
    }
    if sock_type != SOCK_STREAM {
        return Err(Error::new(
            ErrorKind::InvalidInput,
            "wake handle is not a stream socket",
        ));
    }
    Ok(())
}

/// Switches the Winsock `SOCKET` to non-blocking mode via `ioctlsocket(FIONBIO)`.
pub fn set_nonblocking(handle: impl IntoWakeHandle) -> Result<()> {
    let sock = handle.into_wake_handle();
    if sock == INVALID_WAKE_HANDLE {
        return Err(Error::new(ErrorKind::InvalidInput, "invalid socket handle"));
    }
    ensure_winsock();
    let mut nonblocking: ULONG = 1;
    let rc = unsafe { ioctlsocket(sock, FIONBIO, &mut nonblocking) };
    if rc == SOCKET_ERROR {
        return Err(Error::from_raw_os_error(unsafe { WSAGetLastError() }));
    }
    Ok(())
}

/// Closes a Winsock `SOCKET` handle once. `INVALID_WAKE_HANDLE` is a no-op.
pub fn close_wake_handle(handle: WakeHandle) {
    if handle != INVALID_WAKE_HANDLE {
        unsafe {
            let _ = closesocket(handle);
        }
    }
}
