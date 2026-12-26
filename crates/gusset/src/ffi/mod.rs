//! Exported C ABI symbols for Gusset runtime (R1, R12).
#![allow(unsafe_code)]

pub mod alloc;
mod fields;
pub mod guard;
pub mod status;

use crate::header::CallHeader;
use crate::pool::ring::Ring;
use crate::pool::{Handle, JobResult};
use alloc::{AllocStats, get_alloc_stats};
use guard::{
    FfiError, clear_panic_location, drop_panic_payload, extract_panic_payload, ffi_guard_code,
    guarded_new_err, install_panic_hook, take_panic_location,
};
use static_assertions::{assert_eq_align, assert_eq_size};
use status::{
    FFI_BAD_ARG, FFI_ERR, FFI_KIND_CANCELED, FFI_KIND_DEADLINE_EXCEEDED, FFI_KIND_ENGINE,
    FFI_KIND_SHUTDOWN, FFI_OK, FFI_PANIC, FFI_POISONED, FfiStatus,
};
use std::mem::{align_of, size_of};
use std::ptr;
use std::sync::{Arc, Mutex};

/// Number of `#[repr(C)]` types whose layout crosses the boundary and is verified.
///
/// Every type Go reads or writes through the ABI must appear here. `AllocStats` was
/// missing from version 1: `gusset_alloc_stats` writes it straight into Go memory,
/// so a size or alignment disagreement corrupted the Go heap with nothing to catch
/// it, which is exactly the failure R12/I6 exists to prevent.
pub const ABI_TYPE_COUNT: usize = 4;

/// ABI version and type layout definition for cross-boundary integrity check (R12).
#[repr(C)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct AbiLayout {
    /// ABI contract version. Go init() checks for match.
    pub version: u32,
    /// Byte sizes of CallHeader, FfiStatus, AbiLayout, and AllocStats, in that order.
    pub sizes: [u32; ABI_TYPE_COUNT],
    /// Alignments of CallHeader, FfiStatus, AbiLayout, and AllocStats, in that order.
    pub aligns: [u32; ABI_TYPE_COUNT],
}

assert_eq_size!(AbiLayout, [u8; 36]);
assert_eq_align!(AbiLayout, u32);

/// Current Gusset ABI version.
///
/// Version 3 added `FfiStatus.kind` and `FfiStatus.domain_code` (in padding, so
/// the struct is still 48 bytes), grew `AllocStats` from 24 to 40 bytes, widened
/// `gusset_handle_open`'s descriptor to `uintptr_t` and moved a ring slot's
/// record from byte 8 to byte 32. A Go binary built against version 2 refuses
/// to start against this library rather than misreading any of them.
pub const GUSSET_ABI_VERSION: u32 = 3;

/// Byte budget for the log ring.
const LOG_RING_CAPACITY: usize = 65536;

/// The log ring. Nothing done while holding it blocks, calls out, or logs: an
/// append is one scan and one front shift (see [`evict_cut`]), a drain one copy
/// and one shift. That is what lets every caller but a re-entrant one wait for
/// it (see [`lock_log_ring`]).
static LOG_BUFFER: Mutex<Vec<u8>> = Mutex::new(Vec::new());

/// The thread holding `LOG_BUFFER`, set only through [`lock_log_ring`].
///
/// A panic hook fires before unwinding, so a panic inside the ring's critical
/// section runs any hook that logs on the thread that still holds the ring,
/// and waiting there would deadlock. `thread_local!` is ruled out in `ffi/`
/// (R7), so the holder is recorded here instead.
static LOG_OWNER: Mutex<Option<std::thread::ThreadId>> = Mutex::new(None);

/// Lines dropped since the last note in the ring said so.
///
/// Only a `log_event` re-entered on the thread holding the ring drops its
/// line. The count is reported on the next line that does get in.
static LOG_DROPPED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// Lines dropped since the process started; never reset.
static LOG_DROPPED_TOTAL: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// Number of log lines dropped since the process started. Test and diagnostic use.
pub fn log_dropped_total() -> u64 {
    LOG_DROPPED_TOTAL.load(std::sync::atomic::Ordering::Relaxed)
}

/// The log ring, held by the current thread until dropped.
struct LogRingGuard {
    buf: std::sync::MutexGuard<'static, Vec<u8>>,
}

impl Drop for LogRingGuard {
    fn drop(&mut self) {
        // Runs before `buf` releases the ring, so no other thread ever holds
        // the ring while this one is still recorded as its owner.
        *LOG_OWNER.lock().unwrap_or_else(|e| e.into_inner()) = None;
    }
}

/// Waits for the log ring, recovering from poisoning, or returns `None` when
/// this thread already holds it.
///
/// The wait is unbounded because the hold is bounded (see `LOG_BUFFER`). It
/// used to be 16 `spin_loop` hints and then a dropped line: one eviction from
/// a full ring outlasts that, and the ring is full in normal use, so two
/// threads logging onto it lost most of their lines (about 15,000 of 16,200 in
/// `log_ring_contention`), the ones that matter most among them ("completion
/// write failed", "drain budget expired", "WITHOUT sigaltstack").
fn lock_log_ring() -> Option<LogRingGuard> {
    // Before the ring is taken, so nothing that can panic runs between taking
    // it and recording the owner.
    let me = std::thread::current().id();
    if *LOG_OWNER.lock().unwrap_or_else(|e| e.into_inner()) == Some(me) {
        return None;
    }
    let buf = LOG_BUFFER.lock().unwrap_or_else(|e| e.into_inner());
    *LOG_OWNER.lock().unwrap_or_else(|e| e.into_inner()) = Some(me);
    Some(LogRingGuard { buf })
}

/// Appends a log line to the bounded internal ring buffer.
///
/// Evicts whole lines from the front until the new line fits, rather than clearing
/// the ring: an overflow used to discard every diagnostic collected so far, which is
/// exactly the moment those diagnostics matter. A line longer than the whole budget
/// is truncated instead of being appended wholesale, which previously let one
/// oversized message push the buffer past its cap without limit.
/// Waits for the ring when another thread holds it; a call re-entered on the
/// thread already holding it (a panic hook) drops its line instead of deadlocking.
pub fn log_event(line: &str) {
    let Some(mut ring) = lock_log_ring() else {
        LOG_DROPPED.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        LOG_DROPPED_TOTAL.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        return;
    };
    let buf = &mut *ring.buf;

    let dropped = LOG_DROPPED.swap(0, std::sync::atomic::Ordering::Relaxed);
    if dropped > 0 {
        let note = format!(
            "gusset: {} log line(s) dropped while the ring was busy",
            dropped
        );
        append_line(buf, &note);
    }
    append_line(buf, line);
}

/// Severity level for structured JSONL log records emitted into `LOG_BUFFER`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LogLevel {
    /// Verbose diagnostic information.
    Debug,
    /// Normal operational event.
    Info,
    /// Recoverable anomaly or degraded protection.
    Warn,
    /// Fault, panic, or unrecoverable failure.
    Error,
}

impl LogLevel {
    /// Canonical uppercase level string for JSONL records and Go `slog` mapping.
    pub const fn as_str(self) -> &'static str {
        match self {
            LogLevel::Debug => "DEBUG",
            LogLevel::Info => "INFO",
            LogLevel::Warn => "WARN",
            LogLevel::Error => "ERROR",
        }
    }
}

/// Optional request and handle correlation metadata attached to a structured log record.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct LogContext {
    /// OpenTelemetry 16-byte trace ID (omitted from JSON when `None` or all zero).
    pub trace_id: Option<[u8; 16]>,
    /// OpenTelemetry 8-byte span ID (omitted from JSON when `None` or all zero).
    pub span_id: Option<[u8; 8]>,
    /// Process-unique handle identifier.
    pub handle_id: Option<u64>,
    /// Engine dispatch opcode (`CallHeader::reserved`).
    pub opcode: Option<u32>,
    /// Job ticket identifier.
    pub ticket: Option<u64>,
}

/// Appends `s` as a JSON-escaped string (without surrounding quotes) onto `out`.
///
/// Hand-written so `crates/gusset` stays free of `serde` / `serde_json`.
/// Escapes `"`, `\`, and all ASCII control characters (`< 0x20`), guaranteeing
/// no literal newline or unescaped control byte ever enters a JSONL record.
fn push_json_escaped(out: &mut String, s: &str) {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let bytes = s.as_bytes();
    let mut start = 0;
    for (i, &b) in bytes.iter().enumerate() {
        let esc = match b {
            b'"' => "\\\"",
            b'\\' => "\\\\",
            0x08 => "\\b",
            0x0c => "\\f",
            b'\n' => "\\n",
            b'\r' => "\\r",
            b'\t' => "\\t",
            0x00..=0x1f => {
                if start < i {
                    out.push_str(&s[start..i]);
                }
                out.push_str("\\u00");
                out.push(HEX[(b >> 4) as usize] as char);
                out.push(HEX[(b & 0x0f) as usize] as char);
                start = i + 1;
                continue;
            }
            _ => continue,
        };
        if start < i {
            out.push_str(&s[start..i]);
        }
        out.push_str(esc);
        start = i + 1;
    }
    if start < bytes.len() {
        out.push_str(&s[start..]);
    }
}

/// Appends `bytes` as lowercase hex characters onto `out`.
fn push_hex(out: &mut String, bytes: &[u8]) {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
}

/// Formats one JSONL record with `ts_ns`, `level`, `msg`, and any present
/// correlation fields from `ctx`.
fn format_structured_log(ts_ns: u64, level: LogLevel, msg: &str, ctx: &LogContext) -> String {
    use std::fmt::Write as _;

    let mut out = String::with_capacity(msg.len().saturating_add(128));
    out.push_str("{\"ts_ns\":");
    let _ = write!(out, "{}", ts_ns);
    out.push_str(",\"level\":\"");
    out.push_str(level.as_str());
    out.push_str("\",\"msg\":\"");
    push_json_escaped(&mut out, msg);
    out.push('"');

    if let Some(tid) = ctx.trace_id
        && tid != [0u8; 16]
    {
        out.push_str(",\"trace_id\":\"");
        push_hex(&mut out, &tid);
        out.push('"');
    }
    if let Some(sid) = ctx.span_id
        && sid != [0u8; 8]
    {
        out.push_str(",\"span_id\":\"");
        push_hex(&mut out, &sid);
        out.push('"');
    }
    if let Some(hid) = ctx.handle_id {
        out.push_str(",\"handle_id\":");
        let _ = write!(out, "{}", hid);
    }
    if let Some(op) = ctx.opcode {
        out.push_str(",\"opcode\":");
        let _ = write!(out, "{}", op);
    }
    if let Some(ticket) = ctx.ticket {
        out.push_str(",\"ticket\":");
        let _ = write!(out, "{}", ticket);
    }
    out.push('}');
    out
}

/// Formats a structured JSONL log record and appends it to the bounded
/// `LOG_BUFFER` ring.
///
/// Formatting runs before acquiring `LOG_BUFFER` so lock holds stay bounded
/// with no allocation or blocking surprises (R7).
pub fn log_structured(level: LogLevel, msg: &str, ctx: &LogContext) {
    let ts_ns = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| u64::try_from(d.as_nanos()).unwrap_or(u64::MAX))
        .unwrap_or(0);
    let line = format_structured_log(ts_ns, level, msg, ctx);
    log_event(&line);
}

/// Appends one line to the ring, evicting whole lines from the front.
fn append_line(buf: &mut Vec<u8>, line: &str) {
    // Reserve one byte for the newline. Truncate on a char boundary so the ring
    // never hands Go a partial UTF-8 sequence.
    let max_payload = LOG_RING_CAPACITY - 1;
    let end = line.floor_char_boundary(max_payload);
    let bytes = &line.as_bytes()[..end];
    let cut = evict_cut(buf, bytes.len() + 1);
    buf.drain(..cut);
    buf.extend_from_slice(bytes);
    buf.push(b'\n');
}

/// How many bytes to evict from the front of `ring` so that `needed` more fit
/// in `LOG_RING_CAPACITY`: the fewest whole lines that make room, or all of
/// `ring` when no line boundary does (the rest is one partial line).
///
/// Found in one forward scan and evicted in one shift. Evicting one line per
/// shift moved the rest of the ring once per line under the ring lock: a
/// 60 KiB line onto 8000 eight-byte lines took 2.8 ms in a release build,
/// against 17 µs onto three large lines.
fn evict_cut(ring: &[u8], needed: usize) -> usize {
    let excess = (ring.len() + needed).saturating_sub(LOG_RING_CAPACITY);
    if excess == 0 {
        return 0;
    }
    // The cut lands just past a newline at index excess - 1 or later. A
    // `needed` beyond the capacity (`append_line` never asks) empties the ring.
    match ring
        .get(excess - 1..)
        .and_then(|tail| tail.iter().position(|&b| b == b'\n'))
    {
        Some(at) => excess + at,
        None => ring.len(),
    }
}

/// Passes a handle-bound export's failure code through, poisoning the handle
/// when it is `FFI_PANIC` (I2).
///
/// The engine's own firewall poisons in the worker, but a panic the export's
/// guard catches — anything unwinding out of the handle's own code on the
/// caller's thread — was reported as `FFI_PANIC` with the latch left clear, so
/// the next submit entered Rust again. Only `gusset_take` could already see
/// `FFI_PANIC` for an engine panic, whose handle is poisoned; storing again is
/// idempotent.
fn poison_on_panic(h: &Handle, code: i32) -> i32 {
    if code == FFI_PANIC {
        h.poison();
    }
    code
}

/// A handle-bound export's return code for its guarded body: `FFI_OK`, or the
/// failure code with a caught panic latching poison (see [`poison_on_panic`]).
fn handle_outcome(h: &Handle, res: Result<(), i32>) -> i32 {
    match res {
        Ok(()) => FFI_OK,
        Err(code) => poison_on_panic(h, code),
    }
}

/// [`handle_outcome`] for the exports that refuse a poisoned handle (R10).
///
/// A failure that finds the latch set is `FFI_POISONED`: the handle's own
/// methods return `Err(String)` for it, which the guard maps to `FFI_ERR`, and
/// R10 promises `FFI_POISONED` without a second reading. A caught panic is the
/// exception: its own report comes first, and later calls see `FFI_POISONED`.
///
/// # Safety
///
/// `status` must be null or point to the `FfiStatus` the guard initialised.
unsafe fn poison_checked_outcome(h: &Handle, status: *mut FfiStatus, res: Result<(), i32>) -> i32 {
    match res {
        Ok(()) => FFI_OK,
        Err(FFI_PANIC) => poison_on_panic(h, FFI_PANIC),
        Err(_) if h.is_poisoned() => {
            if !status.is_null() {
                let st = guarded_new_err(FFI_POISONED, b"handle is poisoned", ptr::null(), 0, 0);
                if let Err(payload) = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                    // SAFETY: `status` is non-null and holds the `FfiStatus`
                    // the guard initialized, which owns its message.
                    unsafe { (*status).free_msg() }
                })) {
                    drop_panic_payload(payload);
                    clear_panic_location();
                }
                // SAFETY: `status` is checked non-null and the caller guarantees
                // it points to the `FfiStatus` initialized by `ffi_guard_code`.
                unsafe {
                    ptr::write(status, st);
                }
            }
            FFI_POISONED
        }
        Err(code) => code,
    }
}

/// Refuses an export's arguments: `FFI_BAD_ARG`, with `msg` in a non-null `status`.
///
/// # Safety
///
/// `status` must be null or valid for a write of an `FfiStatus`.
unsafe fn refuse_arg(status: *mut FfiStatus, msg: &str) -> i32 {
    if !status.is_null() {
        let st = guarded_new_err(FFI_BAD_ARG, msg.as_bytes(), ptr::null(), 0, 0);
        // SAFETY: `status` is checked non-null and the caller guarantees it is
        // valid for writing an `FfiStatus`.
        unsafe {
            ptr::write(status, st);
        }
    }
    FFI_BAD_ARG
}

/// Refuses a call on a poisoned handle before it enters Rust (R10).
///
/// # Safety
///
/// `status` must be null or valid for a write of an `FfiStatus`.
unsafe fn refuse_poisoned(status: *mut FfiStatus) -> i32 {
    if !status.is_null() {
        let st = guarded_new_err(FFI_POISONED, b"handle is poisoned", ptr::null(), 0, 0);
        // SAFETY: `status` is checked non-null and the caller guarantees it is
        // valid for writing an `FfiStatus`.
        unsafe {
            ptr::write(status, st);
        }
    }
    FFI_POISONED
}

/// Runs `f` behind a panic firewall, returning `fallback` and safely disposing
/// of any panic payload if `f` unwinds.
fn ffi_guard_or<T, F: FnOnce() -> T>(fallback: T, f: F) -> T {
    match std::panic::catch_unwind(std::panic::AssertUnwindSafe(f)) {
        Ok(val) => val,
        Err(payload) => {
            drop_panic_payload(payload);
            fallback
        }
    }
}

/// Logs a panic caught in `gusset_init` or `gusset_shutdown` behind a second
/// `catch_unwind`, clearing the thread's recorded panic location so secondary
/// panics during payload extraction, formatting, or ring logging cannot unwind
/// across `extern "C"`.
fn log_caught_lifecycle_panic(what: &str, payload: Box<dyn std::any::Any + Send>) {
    if let Err(secondary) = std::panic::catch_unwind(std::panic::AssertUnwindSafe(move || {
        let _ = take_panic_location();
        let msg = extract_panic_payload(payload);
        #[cfg(test)]
        fault::trip_lifecycle_log();
        log_structured(
            LogLevel::Error,
            &format!("gusset: {} panicked: {}", what, msg),
            &LogContext::default(),
        );
    })) {
        drop_panic_payload(secondary);
        clear_panic_location();
    }
}

// ----------------------------------------------------------------------------
// The 17 Exported C Functions (R1)
// ----------------------------------------------------------------------------

/// 1. Exports the ABI layout and sizes of all repr(C) types (R12).
///
/// # Safety
///
/// If non-null, `out` must point to valid writable memory for an `AbiLayout` struct.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_abi_layout(out: *mut AbiLayout) {
    if !out.is_null() {
        ffi_guard_or((), || {
            let layout = AbiLayout {
                version: GUSSET_ABI_VERSION,
                sizes: [
                    size_of::<CallHeader>() as u32,
                    size_of::<FfiStatus>() as u32,
                    size_of::<AbiLayout>() as u32,
                    size_of::<AllocStats>() as u32,
                ],
                aligns: [
                    align_of::<CallHeader>() as u32,
                    align_of::<FfiStatus>() as u32,
                    align_of::<AbiLayout>() as u32,
                    align_of::<AllocStats>() as u32,
                ],
            };
            // SAFETY: `out` is checked non-null and the FFI caller guarantees
            // it points to valid, writable memory for an `AbiLayout`.
            unsafe {
                ptr::write(out, layout);
            }
        });
    }
}

/// Reports the offset and size of every named field of the four `#[repr(C)]` types.
///
/// Returns the field count. Writes `min(cap, count)` entries into each non-null
/// out pointer and never writes past `cap`, so a caller that passes a short
/// buffer learns the real count without a smash. A null pointer is not written.
/// A count of zero means this call panicked; Go treats that as a mismatch.
///
/// This is a separate export from [`gusset_abi_layout`] so ABI version 2's
/// 36-byte `AbiLayout` stays the size those callers allocate.
///
/// # Safety
///
/// Each non-null pointer must address `cap` writable `u32`s for the duration
/// of the call. Rust does not retain either pointer.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_abi_fields(offsets: *mut u32, sizes: *mut u32, cap: u32) -> u32 {
    // A zero count cannot be a successful report: the table is non-empty, and
    // Go's init refuses anything other than ABI_FIELD_COUNT. Default is that zero.
    ffi_guard_or(0, || {
        let (off, sz) = fields::layout();
        let take = (cap as usize).min(fields::ABI_FIELD_COUNT);
        // SAFETY: `take <= cap`, and the FFI caller guarantees each non-null
        // pointer addresses at least `cap` writable `u32` elements.
        unsafe {
            if !offsets.is_null() {
                for (i, value) in off.iter().enumerate().take(take) {
                    ptr::write(offsets.add(i), *value);
                }
            }
            if !sizes.is_null() {
                for (i, value) in sz.iter().enumerate().take(take) {
                    ptr::write(sizes.add(i), *value);
                }
            }
        }
        fields::ABI_FIELD_COUNT as u32
    })
}

/// 2. Initializes the Gusset runtime and installs panic hook.
///
/// # Safety
///
/// Safe to call across FFI. Modifies global process panic state.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_init() -> i32 {
    match std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        #[cfg(test)]
        fault::trip();
        install_panic_hook();
        crate::pool::rearm();
    })) {
        Ok(()) => FFI_OK,
        // FFI_PANIC, as every other export reports a caught panic. The payload
        // goes through extract_panic_payload: dropping it here as `Err(_)` let a
        // payload whose destructor panics unwind out of `extern "C"`.
        Err(payload) => {
            log_caught_lifecycle_panic("init", payload);
            FFI_PANIC
        }
    }
}

/// 3. Shuts down the Gusset runtime, draining in-flight work.
///
/// Refuses new submissions, cancels every job on every live handle, then waits up
/// to `drain_ms` for the work already running to finish. Returns `FFI_OK` on a
/// clean drain and `FFI_ERR` when work was still in flight at the deadline —
/// cancellation is cooperative, so a work unit that never calls
/// `JobContext::check` cannot be drained, and the caller is told rather than
/// handed a success it can't rely on. A panic caught inside the shutdown itself
/// returns `FFI_PANIC`: the drain state is then unknown, which is not the same
/// as a budget that expired, and the two used to share `FFI_ERR`.
///
/// # Safety
///
/// Safe to call across FFI.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_shutdown(drain_ms: u32) -> i32 {
    match std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        // Before pool::shutdown: a test that arms the fault must not leave the
        // process-wide shutdown latch set for every other test in the binary.
        #[cfg(test)]
        fault::trip();
        let remaining = crate::pool::shutdown(std::time::Duration::from_millis(drain_ms as u64));
        if remaining == 0 {
            FFI_OK
        } else {
            log_structured(
                LogLevel::Warn,
                &format!(
                    "gusset: shutdown drain budget of {} ms expired with {} work unit(s) still in flight",
                    drain_ms, remaining
                ),
                &LogContext::default(),
            );
            FFI_ERR
        }
    })) {
        Ok(code) => code,
        Err(payload) => {
            log_caught_lifecycle_panic("shutdown", payload);
            FFI_PANIC
        }
    }
}

/// 4. Opens a new handle with a worker pool (I4).
///
/// `wake_handle` is the write end of the completion pipe, as a file descriptor.
/// It is pointer-wide so a platform whose handles are not `int`s can use the
/// same signature.
///
/// Returns `FFI_BAD_ARG` for a pool size over `MAX_POOL_SIZE`, a `wake_handle`
/// over `INT32_MAX` (which every negative descriptor becomes) and a descriptor
/// that is not the write end of an open pipe (`DECISIONS.md` 2026-10-24). A
/// refusal leaves the descriptor untouched.
///
/// # Safety
///
/// `out_handle` must point to writable memory. `status` if non-null must point to writable `FfiStatus`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_handle_open(
    pool_size: u32,
    wake_handle: libc::uintptr_t,
    out_handle: *mut *mut Handle,
    status: *mut FfiStatus,
) -> i32 {
    if out_handle.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "out_handle is null") };
    }

    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and
    // `out_handle` was checked non-null and is valid for writing a `*mut Handle`.
    let res = unsafe {
        ffi_guard_code(status, || {
            let pipe_write_fd = i32::try_from(wake_handle).map_err(|_| FfiError {
                code: FFI_BAD_ARG,
                ..FfiError::from(format!(
                    "wake_handle {wake_handle:#x} is not a file descriptor: it exceeds INT32_MAX"
                ))
            })?;
            let handle = Handle::open_classified(pool_size, pipe_write_fd)?;
            let raw = Arc::into_raw(handle) as *mut Handle;
            ptr::write(out_handle, raw);
            Ok(())
        })
    };

    match res {
        Ok(()) => FFI_OK,
        Err(code) => code,
    }
}

/// 5. Closes a handle and terminates worker threads.
///
/// # Safety
///
/// `handle` must be a valid handle pointer previously returned by `gusset_handle_open`.
///
/// Handle pointers are not authenticated. `handle` is an `Arc` turned into a
/// raw pointer and this call turns it back and drops it, so a second
/// `gusset_handle_close` on the same pointer, or any call on a handle after its
/// close, is a use-after-free that no check in this library can detect: there
/// is no registry to look the pointer up in, and none is planned. That is
/// inherent to a C ABI that hands out raw pointers. The Go package protects
/// itself with its own lock (one close, no call after it); a C or Rust host
/// must provide the same exclusion. `gusset_handle_ring` and
/// `gusset_ring_release` have the same contract for their pointers
/// (`DECISIONS.md` 2026-10-12).
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_handle_close(handle: *mut Handle, status: *mut FfiStatus) -> i32 {
    if handle.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "handle is null") };
    }

    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and
    // `handle` is a non-null pointer originally produced by `Arc::into_raw` in
    // `gusset_handle_open` and closed at most once per the FFI contract.
    let res = unsafe {
        ffi_guard_code(status, || {
            let arc = Arc::from_raw(handle);
            // On a timed-out join, close keeps another Arc on the joiner.
            // Dropping this one then does not free the pool under a worker
            // that is still inside an engine call.
            let joined = arc.close();
            drop(arc);
            joined.map_err(FfiError::from)
        })
    };

    match res {
        Ok(()) => FFI_OK,
        Err(code) => code,
    }
}

/// 6. Submits work to the handle pool (R16).
///
/// Returns `FFI_BAD_ARG` for a null pointer, an inline input over the
/// 4096-byte copy limit, and unknown `CallHeader` flag bits (the last after the
/// handle's state is checked: a poisoned, closed or shutting-down handle
/// reports that instead; `DECISIONS.md` 2026-10-24).
///
/// # Safety
///
/// `handle`, `header`, and `out_ticket` must be valid non-null pointers.
/// `input_ptr` must point to at least `input_len` readable bytes if `input_len > 0`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_submit(
    handle: *mut Handle,
    header: *const CallHeader,
    input_ptr: *const u8,
    input_len: usize,
    buffer_id: u64,
    out_ticket: *mut u64,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null() || header.is_null() || out_ticket.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "null argument passed to submit") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    if h.is_poisoned() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_poisoned(status) };
    }

    // Validate (ptr, len) before a slice exists. `slice::from_raw_parts` with a
    // length past isize::MAX is undefined behaviour — in a debug build its
    // precondition check aborts rather than unwinds, so no firewall below could
    // catch it — and a null pointer with a length used to be read as empty input,
    // running the engine on bytes the caller never sent. A buffer submission
    // carries its input by id, so any inline bytes alongside it are ignored and
    // never touched.
    let input_slice: &[u8] = if buffer_id != 0 || input_len == 0 {
        &[]
    } else if input_ptr.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "input_ptr is null with a nonzero input_len") };
    } else if input_len > crate::pool::MAX_INLINE_INPUT {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe {
            refuse_arg(
                status,
                "inline input exceeds the 4096-byte copy limit; use a Buffer",
            )
        };
    } else {
        // SAFETY: `input_ptr` is non-null, `0 < input_len <= MAX_INLINE_INPUT`,
        // and the FFI caller guarantees `input_ptr` addresses `input_len`
        // readable bytes for the duration of this call.
        unsafe { std::slice::from_raw_parts(input_ptr, input_len) }
    };
    // SAFETY: `header` is non-null and valid for reading a `CallHeader` (`Copy`).
    let call_header = unsafe { *header };

    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and
    // `out_ticket` is non-null and valid for writing a `u64`.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            let ticket = h.submit_classified(call_header, input_slice, buffer_id)?;
            ptr::write(out_ticket, ticket);
            Ok(())
        })
    };

    // SAFETY: `status` is null or was initialized by `ffi_guard_code` above.
    unsafe { poison_checked_outcome(h, status, res) }
}

/// 7. Takes a completed job result (moves out exactly once).
///
/// # Safety
///
/// `handle`, `out_buf_id`, `out_ptr`, and `out_len` must be valid writable pointers.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_take(
    handle: *mut Handle,
    ticket: u64,
    out_buf_id: *mut u64,
    out_ptr: *mut *mut u8,
    out_len: *mut usize,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null() || out_buf_id.is_null() || out_ptr.is_null() || out_len.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "null argument passed to take") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };

    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and
    // `out_buf_id`, `out_ptr`, and `out_len` were checked non-null and are
    // valid writable out-pointers per the FFI contract.
    let res = unsafe {
        ffi_guard_code(status, || -> Result<(), FfiError> {
            #[cfg(test)]
            fault::trip();
            let stored = h.take_stored(ticket).map_err(FfiError::from)?;
            match stored.result {
                JobResult::Ok(data) => {
                    if data.is_empty() {
                        ptr::write(out_buf_id, 0);
                        ptr::write(out_ptr, ptr::null_mut());
                        ptr::write(out_len, 0);
                    } else {
                        let len = data.len();
                        // Only read *out_ptr and *out_len when the ticket opted
                        // into GUSSET_FLAG_TAKE_COPY_OUT: C hosts that omit the
                        // flag may pass uninitialized out parameters.
                        if stored.take_copy_out {
                            let dst = ptr::read(out_ptr);
                            let cap = ptr::read(out_len);
                            if !dst.is_null() && cap >= len {
                                ptr::copy_nonoverlapping(data.as_ptr(), dst, len);
                                ptr::write(out_buf_id, 0);
                                ptr::write(out_len, len);
                                return Ok(());
                            }
                        }
                        // Not buf_alloc: that refuses a poisoned handle, and this
                        // result already exists — a sibling's panic must not
                        // turn it into an error (I2 refuses new work only).
                        let (buf_id, buf_ptr) = h.buf_from_bytes(&data).map_err(FfiError::from)?;
                        ptr::write(out_buf_id, buf_id);
                        ptr::write(out_ptr, buf_ptr);
                        ptr::write(out_len, len);
                    }
                    Ok(())
                }
                JobResult::Buffer(buf_id) => {
                    let (buf_ptr, len) = h.buf_get(buf_id).map_err(FfiError::from)?;
                    // High bit: "this id is the result's own buffer; Go frees it once
                    // the waiter has consumed it" (R16). Ids stay below 1 << 63, so
                    // the flag loses nothing and Go strips it with &^.
                    ptr::write(out_buf_id, buf_id | crate::pool::TAKE_OWNED_FLAG);
                    ptr::write(out_ptr, buf_ptr);
                    ptr::write(out_len, len);
                    Ok(())
                }
                // No location: an engine error has none the runtime knows, and
                // this export's own line is not where it came from.
                JobResult::Err(err) => Err(FfiError::from(err)),
                JobResult::Panic { msg, file, line } => Err(FfiError {
                    code: FFI_PANIC,
                    kind: FFI_KIND_ENGINE,
                    domain_code: 0,
                    msg: format!("PANIC: {}", msg),
                    file,
                    line,
                }),
                // A cancel flag set by gusset_shutdown reads as Explicit to the
                // engine. Reported with FFI_KIND_SHUTDOWN (and "cancelled: Shutdown")
                // so Go surfaces ErrShutdown without parsing msg.
                JobResult::Cancelled(reason) => {
                    let (kind, msg) = if reason == crate::header::CancelReason::Explicit
                        && crate::pool::is_shutting_down()
                    {
                        (FFI_KIND_SHUTDOWN, "cancelled: Shutdown".to_string())
                    } else {
                        let kind = match reason {
                            crate::header::CancelReason::Explicit => FFI_KIND_CANCELED,
                            crate::header::CancelReason::DeadlineExceeded => {
                                FFI_KIND_DEADLINE_EXCEEDED
                            }
                        };
                        (kind, String::from(reason))
                    };
                    Err(FfiError {
                        code: FFI_ERR,
                        kind,
                        domain_code: 0,
                        msg,
                        file: None,
                        line: 0,
                    })
                }
            }
        })
    };

    handle_outcome(h, res)
}

/// 8. Cancels a specific job ticket (I3).
///
/// Returns `FFI_OK` whether or not the ticket still had a live cancel flag: the
/// export does not report what [`Handle::cancel`] found. A ticket that already
/// completed, was never submitted, or belongs to another handle is a no-op, and
/// the caller learns nothing about which. Go cancels on `ctx.Done`, racing the
/// completion it is about to collect anyway, so it has no use for the answer.
///
/// # Safety
///
/// `handle` must be a valid handle pointer.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_cancel(
    handle: *mut Handle,
    ticket: u64,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "handle is null") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            h.cancel(ticket);
            Ok(())
        })
    };

    handle_outcome(h, res)
}

/// 9. Cancels all pending jobs on the handle (I3).
///
/// Returns `FFI_OK` without reporting how many flags were set: the count from
/// [`Handle::cancel_all`] is not exposed across the boundary.
///
/// # Safety
///
/// `handle` must be a valid handle pointer.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_cancel_all(handle: *mut Handle, status: *mut FfiStatus) -> i32 {
    if handle.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "handle is null") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            h.cancel_all();
            Ok(())
        })
    };

    handle_outcome(h, res)
}

/// 9a. Attaches a shared-memory completion ring to the handle.
///
/// From this call on, completions are published into the ring and the pipe
/// carries only wake tokens (8 zero bytes, "ticket 0") and overflow records.
/// The layout and the reader's protocol are in `gusset.h` (`GUSSET_RING_*`).
///
/// On success `*out_ring` is an owning reference: the ring memory stays valid,
/// even after `gusset_handle_close`, until it is passed to
/// `gusset_ring_release`, which the reader calls once it has stopped
/// reading. `*out_shared` and `*out_slots` point at the header and the first
/// slot; `*out_capacity` is the slot count, a power of two at least the pool
/// size. A second attach on the same handle is refused.
///
/// # Safety
///
/// `handle` must be a valid handle pointer, and every out pointer valid for a
/// write.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_handle_ring(
    handle: *mut Handle,
    out_ring: *mut *const Ring,
    out_shared: *mut *const u8,
    out_slots: *mut *const u8,
    out_capacity: *mut u64,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null()
        || out_ring.is_null()
        || out_shared.is_null()
        || out_slots.is_null()
        || out_capacity.is_null()
    {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "null handle or out pointer") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and all
    // four out-pointers were checked non-null and are valid writable pointers.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            let ring = h.attach_ring()?;
            ptr::write(out_shared, ring.shared() as *const _ as *const u8);
            ptr::write(out_slots, ring.slots_ptr() as *const u8);
            ptr::write(out_capacity, ring.shared().capacity);
            ptr::write(out_ring, Arc::into_raw(ring));
            Ok(())
        })
    };

    handle_outcome(h, res)
}

/// 9b. Drops the reference `gusset_handle_ring` returned. NULL is a no-op.
///
/// # Safety
///
/// `ring` must be NULL or a pointer from `gusset_handle_ring` not yet
/// released, and nothing may read the ring afterwards. Ring pointers are not
/// authenticated: releasing one twice is a use-after-free, the same as
/// closing a handle twice (see `gusset_handle_close`).
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_ring_release(ring: *const Ring) {
    if ring.is_null() {
        return;
    }
    ffi_guard_or((), || {
        // SAFETY: `ring` is non-null and was produced by `Arc::into_raw` in
        // `gusset_handle_ring` and released at most once per the FFI contract.
        drop(unsafe { Arc::from_raw(ring) });
    });
}

/// 10. Frees a status message allocated by Rust (R4).
///
/// # Safety
///
/// If non-null, `status` must point to a valid `FfiStatus` struct.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_status_free(status: *mut FfiStatus) {
    if !status.is_null() {
        // SAFETY: `status` is checked non-null and the FFI caller guarantees
        // it points to a valid `FfiStatus` initialized by Gusset.
        ffi_guard_or((), || unsafe {
            (*status).free_msg();
        });
    }
}

/// 11. Exports allocator statistics without allocating memory.
///
/// # Safety
///
/// If non-null, `out` must point to valid writable memory for an `AllocStats` struct.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_alloc_stats(out: *mut AllocStats) {
    if !out.is_null() {
        let stats = ffi_guard_or(AllocStats::default(), get_alloc_stats);
        // SAFETY: `out` is checked non-null and the FFI caller guarantees it
        // points to valid, writable memory for an `AllocStats`.
        unsafe {
            ptr::write(out, stats);
        }
    }
}

/// 12. Drains pending log messages into a provided buffer.
///
/// Hands over whole lines while they fit; a single line longer than `len` is
/// split on a UTF-8 character boundary. A partial fill
/// does not mean the ring is empty; a caller flushing it drains until
/// `*out_written` is 0.
///
/// # Safety
///
/// `buf` must point to at least `len` writable bytes. `out_written` must point to valid writable memory.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_drain_logs(buf: *mut u8, len: usize, out_written: *mut usize) {
    if buf.is_null() || len == 0 || out_written.is_null() {
        if !out_written.is_null() {
            // SAFETY: `out_written` is checked non-null and valid for writing a `usize`.
            unsafe {
                ptr::write(out_written, 0);
            }
        }
        return;
    }

    let written = ffi_guard_or(0, || {
        // `None` only when re-entered from a panic hook on the thread
        // draining: there is nothing to hand over then.
        let Some(mut ring) = lock_log_ring() else {
            return 0;
        };
        let log_buf = &mut *ring.buf;
        let count = drain_cut(log_buf, len);
        // SAFETY: `count <= log_buf.len().min(len)`, `buf` is non-null and
        // valid for `len` writable bytes, and `log_buf` is an internal Rust
        // `Vec` that cannot overlap the caller's `buf`.
        unsafe {
            ptr::copy_nonoverlapping(log_buf.as_ptr(), buf, count);
        }
        log_buf.drain(..count);
        count
    });
    // SAFETY: `out_written` was checked non-null above and is valid for writing a `usize`.
    unsafe {
        ptr::write(out_written, written);
    }
}

/// How many bytes of `ring` a drain into `cap` bytes hands over.
///
/// Everything, when it fits. Otherwise up to the last whole line that fits,
/// or, for a single line longer than `cap`, up to the last character boundary.
/// Cutting at `cap` split lines across drains and characters across chunks,
/// breaking `append_line`'s promise that Go never sees a partial UTF-8
/// sequence. A `cap` smaller than the first character still hands over `cap`
/// raw bytes: returning 0 would read as "empty" and strand the ring.
fn drain_cut(ring: &[u8], cap: usize) -> usize {
    let count = ring.len().min(cap);
    if count == ring.len() {
        return count;
    }
    if let Some(nl) = ring[..count].iter().rposition(|&b| b == b'\n') {
        return nl + 1;
    }
    let mut cut = count;
    // `ring[cut]` exists: count < ring.len(). A UTF-8 continuation byte is 10xxxxxx.
    while cut > 0 && ring[cut] & 0xC0 == 0x80 {
        cut -= 1;
    }
    if cut == 0 { count } else { cut }
}

/// 13. Allocates 64-byte aligned Rust-owned buffer memory (R16).
///
/// Returns `FFI_BAD_ARG` for a `len` of zero or over `MAX_BUFFER_BYTES`
/// (`DECISIONS.md` 2026-10-24).
///
/// # Safety
///
/// `handle`, `out_id`, and `out_ptr` must be valid non-null writable pointers.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_buf_alloc(
    handle: *mut Handle,
    len: usize,
    out_id: *mut u64,
    out_ptr: *mut *mut u8,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null() || out_id.is_null() || out_ptr.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "null argument passed to buf_alloc") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    if h.is_poisoned() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_poisoned(status) };
    }

    // SAFETY: `status` is null or valid for writing an `FfiStatus`, and
    // `out_id` / `out_ptr` were checked non-null and are valid writable pointers.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            let (id, p) = h.buf_alloc_published_classified(len)?;
            ptr::write(out_id, id);
            ptr::write(out_ptr, p);
            Ok(())
        })
    };

    // SAFETY: `status` is null or was initialized by `ffi_guard_code` above.
    unsafe { poison_checked_outcome(h, status, res) }
}

/// 14. Frees a Rust-owned buffer by id (R4, R16).
///
/// # Safety
///
/// `handle` must be a valid handle pointer.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn gusset_buf_free(
    handle: *mut Handle,
    id: u64,
    status: *mut FfiStatus,
) -> i32 {
    if handle.is_null() {
        // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
        return unsafe { refuse_arg(status, "handle is null") };
    }

    // SAFETY: `handle` is non-null and live for the duration of this call per
    // the FFI contract.
    let h = unsafe { &*handle };
    // SAFETY: FFI caller guarantees `status` is null or valid for writing an `FfiStatus`.
    let res = unsafe {
        ffi_guard_code(status, || {
            #[cfg(test)]
            fault::trip();
            h.buf_free(id).map_err(FfiError::from)
        })
    };

    handle_outcome(h, res)
}

#[cfg(test)]
mod abi_field_export_tests {
    use super::*;

    #[test]
    fn null_query_returns_the_count_and_writes_nothing() {
        // SAFETY: `gusset_abi_fields` explicitly ignores null output pointers.
        let n = unsafe { gusset_abi_fields(std::ptr::null_mut(), std::ptr::null_mut(), 0) };
        if n != fields::ABI_FIELD_COUNT as u32 {
            panic!("expected {}, got {n}", fields::ABI_FIELD_COUNT);
        }
        // SAFETY: `gusset_abi_fields` explicitly ignores null output pointers regardless of `cap`.
        let n = unsafe { gusset_abi_fields(std::ptr::null_mut(), std::ptr::null_mut(), u32::MAX) };
        if n != fields::ABI_FIELD_COUNT as u32 {
            panic!("a huge cap with null pointers wrote or returned {n}");
        }
    }

    #[test]
    fn a_short_cap_does_not_write_past_the_caller_buffer() {
        let mut offsets = [0xFFFF_FFFFu32; 4];
        let mut sizes = [0xFFFF_FFFFu32; 4];
        // SAFETY: `offsets` and `sizes` each have capacity 4 >= `cap` (1).
        let n = unsafe { gusset_abi_fields(offsets.as_mut_ptr(), sizes.as_mut_ptr(), 1) };
        if n != fields::ABI_FIELD_COUNT as u32 {
            panic!("expected full count, got {n}");
        }
        // trace_id is the first field: offset 0, size 16. The other three
        // slots of this buffer were not part of the caller's cap.
        if offsets[0] != 0 || sizes[0] != 16 {
            panic!("first field: offset {} size {}", offsets[0], sizes[0]);
        }
        for i in 1..4 {
            if offsets[i] != 0xFFFF_FFFF || sizes[i] != 0xFFFF_FFFF {
                panic!("wrote past cap at index {i}");
            }
        }
    }

    #[test]
    fn a_long_cap_does_not_write_past_the_field_count() {
        let extra = 3usize;
        let mut offsets = vec![0xFFFF_FFFFu32; fields::ABI_FIELD_COUNT + extra];
        let mut sizes = vec![0xFFFF_FFFFu32; fields::ABI_FIELD_COUNT + extra];
        let cap = (fields::ABI_FIELD_COUNT + extra) as u32;
        // SAFETY: `offsets` and `sizes` each have length `cap` writable `u32`s.
        let n = unsafe { gusset_abi_fields(offsets.as_mut_ptr(), sizes.as_mut_ptr(), cap) };
        if n != fields::ABI_FIELD_COUNT as u32 {
            panic!("expected {}, got {n}", fields::ABI_FIELD_COUNT);
        }
        let (want_off, want_sz) = fields::layout();
        if offsets[..fields::ABI_FIELD_COUNT] != want_off {
            panic!("offsets diverged from layout()");
        }
        if sizes[..fields::ABI_FIELD_COUNT] != want_sz {
            panic!("sizes diverged from layout()");
        }
        for i in 0..extra {
            let at = fields::ABI_FIELD_COUNT + i;
            if offsets[at] != 0xFFFF_FFFF || sizes[at] != 0xFFFF_FFFF {
                panic!("wrote past the field count at {at}");
            }
        }
    }
}

#[cfg(test)]
mod drain_cut_tests {
    use super::drain_cut;

    #[test]
    fn a_cut_prefers_lines_then_characters_and_always_progresses() {
        let ring = "ab\n€€\n".as_bytes();
        assert_eq!(drain_cut(ring, 64), ring.len(), "everything that fits");
        assert_eq!(drain_cut(ring, 5), 3, "the last whole line that fits");
        // "€€\n" alone, cap 4: no newline, and byte 4 is mid-character.
        let tail = "€€\n".as_bytes();
        assert_eq!(drain_cut(tail, 4), 3, "back to the character boundary");
        assert_eq!(drain_cut(tail, 1), 1, "smaller than a character: raw bytes");
        assert_eq!(
            drain_cut(&tail[1..], 1),
            1,
            "starting mid-character still progresses"
        );
        assert_eq!(drain_cut(&[], 8), 0);
    }
}

#[cfg(test)]
mod evict_cut_tests {
    use super::{LOG_RING_CAPACITY, append_line, evict_cut};

    /// Eviction as it was specified: drop the oldest line, newline included,
    /// until `needed` fits; a remainder with no newline is one partial line.
    fn evict_line_by_line(ring: &mut Vec<u8>, needed: usize) {
        while ring.len() + needed > LOG_RING_CAPACITY {
            match ring.iter().position(|&b| b == b'\n') {
                Some(nl) => {
                    ring.drain(..=nl);
                }
                None => {
                    ring.clear();
                    break;
                }
            }
        }
    }

    #[test]
    fn one_cut_evicts_what_line_by_line_eviction_does() {
        // xorshift64*: seeded, so a failure reproduces.
        let mut state = 0x9E37_79B9_7F4A_7C15u64;
        let mut next = move |bound: usize| {
            state ^= state >> 12;
            state ^= state << 25;
            state ^= state >> 27;
            (state.wrapping_mul(0x2545_F491_4F6C_DD1D) % bound as u64) as usize
        };
        // Each round builds a ring of up to LOG_RING_CAPACITY bytes and evicts
        // a copy line by line. Under Miri the 2000 rounds took 3 h 30 m of the
        // nightly job (117993651499), so Miri runs the first 20.
        let rounds = if cfg!(miri) { 20 } else { 2000 };
        for _ in 0..rounds {
            let mut ring = Vec::new();
            // Sometimes start mid-line, as a drain split on a character
            // boundary leaves it.
            if next(4) == 0 {
                ring.extend(std::iter::repeat_n(b'p', next(300)));
            }
            loop {
                let len = match next(8) {
                    0 => next(30_000),
                    _ => next(40),
                };
                if ring.len() + len + 1 > LOG_RING_CAPACITY {
                    break;
                }
                ring.extend(std::iter::repeat_n(b'x', len));
                ring.push(b'\n');
            }
            let needed = 1 + next(LOG_RING_CAPACITY);
            let mut want = ring.clone();
            evict_line_by_line(&mut want, needed);
            let cut = evict_cut(&ring, needed);
            assert_eq!(
                &ring[cut..],
                &want[..],
                "ring of {} bytes, needed {needed}: cut {cut}",
                ring.len()
            );
        }
        assert_eq!(evict_cut(&[], 1), 0);
        assert_eq!(evict_cut(b"partial", LOG_RING_CAPACITY), 7);
        assert_eq!(evict_cut(b"a\n", LOG_RING_CAPACITY + 9), 2);
    }

    /// 8000 eight-byte lines (64000 bytes) and a 60 KiB line: the ring must
    /// lose bytes 0..59905 at least, and the first line boundary from there is
    /// past byte 59911, so 7489 lines go in one shift. Evicting a line per
    /// shift moved the ring 7489 times under the lock (2.8 ms in release).
    #[test]
    fn a_long_line_onto_many_short_lines_evicts_in_one_cut() {
        let mut ring = Vec::new();
        for _ in 0..8000 {
            append_line(&mut ring, "1234567");
        }
        assert_eq!(ring.len(), 64_000);
        let long = "x".repeat(60 * 1024);
        assert_eq!(evict_cut(&ring, long.len() + 1), 7489 * 8);
        append_line(&mut ring, &long);
        assert_eq!(ring.len(), 511 * 8 + long.len() + 1);
        assert!(ring.starts_with(b"1234567\n"));
        assert!(ring.ends_with(format!("{long}\n").as_bytes()));
    }
}

/// A `log_event` from the thread already holding the ring (a panic hook firing
/// inside the critical section) must drop its line rather than wait for itself.
#[cfg(test)]
mod log_reentry_tests {
    use super::{lock_log_ring, log_dropped_total, log_event};

    #[test]
    fn logging_while_holding_the_ring_drops_instead_of_deadlocking() {
        // The dropped-lines counter is process-wide and the overflow test below
        // moves it too, so the exact `before + 1` needs the same lock.
        let _serial = super::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let held = match lock_log_ring() {
            Some(g) => g,
            None => panic!("the ring was already held by this thread"),
        };
        assert!(lock_log_ring().is_none(), "re-entry must not wait");
        let before = log_dropped_total();
        log_event("re-entered");
        assert_eq!(log_dropped_total(), before + 1);
        drop(held);
        // Released: the same thread takes it again.
        assert!(lock_log_ring().is_some());
    }

    /// The dropped lines are reported, not just counted: once the ring has
    /// overflowed and a re-entrant call has dropped lines, the next line that
    /// gets in is preceded by the "log line(s) dropped" note, and the ring
    /// stays inside its budget with the note and the line both present.
    #[test]
    fn dropped_lines_are_reported_by_a_note_after_the_ring_overflows() {
        use super::{LOG_BUFFER, LOG_RING_CAPACITY, LOG_RING_DRAIN_LOCK};

        // Writes about twice the ring and then reads it back whole: a drain in
        // another test (they take this lock) would empty it in between, and
        // the filler would overflow the ring under that test's own line.
        let _serial = LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        for i in 0..(2 * LOG_RING_CAPACITY / 32) {
            log_event(&format!("overflow filler line number {i:08}"));
        }
        let before = log_dropped_total();
        {
            let Some(held) = lock_log_ring() else {
                panic!("ring already held by this thread");
            };
            log_event("dropped-one");
            log_event("dropped-two");
            drop(held);
        }
        assert_eq!(log_dropped_total(), before + 2);

        log_event("the line after the drops");

        let ring = LOG_BUFFER.lock().unwrap_or_else(|e| e.into_inner());
        let text = match String::from_utf8(ring.clone()) {
            Ok(t) => t,
            Err(e) => panic!("ring is not UTF-8: {e}"),
        };
        assert!(
            ring.len() <= LOG_RING_CAPACITY,
            "ring grew to {}",
            ring.len()
        );
        let note_at = text
            .find("log line(s) dropped while the ring was busy")
            .unwrap_or_else(|| panic!("no dropped-lines note in the ring"));
        let line_at = text
            .find("the line after the drops")
            .unwrap_or_else(|| panic!("the post-drop line is missing"));
        assert!(
            note_at < line_at,
            "the note must precede the line that got in"
        );
        assert!(
            !text.contains("dropped-one") && !text.contains("dropped-two"),
            "a dropped line must not appear in the ring"
        );
    }
}

/// Test-only fault point inside the guarded body of every handle-bound export.
///
/// Nothing Gusset itself does in those bodies panics on a stable toolchain, but
/// adopter code can run there: a nightly `std::thread::add_spawn_hook` runs in
/// the parent during `Builder::spawn`, which `submit` reaches when it respawns a
/// dead worker. Without injection a regression test could only assert the
/// success path. Armed per thread, so parallel tests cannot consume each
/// other's fault.
#[cfg(test)]
mod fault {
    use std::sync::Mutex;
    use std::thread::{self, ThreadId};

    /// The threads whose next guarded export body panics (R7 keeps this out of
    /// `thread_local!`; the test calls the export on the arming thread).
    ///
    /// A set, not one slot: tests run in parallel, and a second test arming
    /// replaced the first's thread, so the first export ran unfaulted. For
    /// `gusset_shutdown` that meant a real shutdown latching the whole binary.
    static ARMED_BY: Mutex<Vec<ThreadId>> = Mutex::new(Vec::new());
    static ARMED_LIFECYCLE_LOG_BY: Mutex<Vec<ThreadId>> = Mutex::new(Vec::new());

    /// Makes the next guarded export body on this thread panic, once.
    pub(super) fn arm() {
        let id = thread::current().id();
        let mut armed = ARMED_BY.lock().unwrap_or_else(|e| e.into_inner());
        if !armed.contains(&id) {
            armed.push(id);
        }
    }

    pub(super) fn trip() {
        let id = thread::current().id();
        let mut armed = ARMED_BY.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(pos) = armed.iter().position(|t| *t == id) {
            armed.swap_remove(pos);
            drop(armed);
            panic!("injected fault inside a guarded export");
        }
    }

    /// Makes the next lifecycle panic-logging path on this thread panic, once.
    pub(super) fn arm_lifecycle_log() {
        let id = thread::current().id();
        let mut armed = ARMED_LIFECYCLE_LOG_BY
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        if !armed.contains(&id) {
            armed.push(id);
        }
    }

    pub(super) fn trip_lifecycle_log() {
        let id = thread::current().id();
        let mut armed = ARMED_LIFECYCLE_LOG_BY
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        if let Some(pos) = armed.iter().position(|t| *t == id) {
            armed.swap_remove(pos);
            drop(armed);
            panic!("injected secondary fault during lifecycle panic logging");
        }
    }
}

/// I2: a panic the firewall catches inside a handle-bound export poisons the
/// handle, exactly as a panic inside the engine does. The guard reported
/// `FFI_PANIC` and left the latch clear, so the next `gusset_submit` and
/// `gusset_buf_alloc` entered Rust again. A C host (and Go's `NewBuffer`,
/// `Cancel` and `BufFree`, which do not latch on `ErrPanic`) had nothing
/// else telling it to stop.
#[cfg(test)]
mod export_panic_poisons_tests {
    use super::*;

    fn open() -> (Arc<Handle>, i32) {
        let mut fds = [0i32; 2];
        // SAFETY: `fds` is a valid two-element array for pipe(2) to fill.
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0, "pipe() failed");
        match Handle::open(1, fds[1]) {
            Ok(h) => (h, fds[0]),
            Err(e) => panic!("open failed: {e}"),
        }
    }

    fn submit(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        let header = CallHeader::default();
        let mut ticket = 0u64;
        let input = [0u8; 1];
        // SAFETY: `raw` is live for the call; every pointer is local.
        unsafe { gusset_submit(raw, &header, input.as_ptr(), 1, 0, &mut ticket, st) }
    }

    type Call = fn(*mut Handle, &mut FfiStatus) -> i32;

    fn take(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        let (mut id, mut p, mut n) = (0u64, ptr::null_mut(), 0usize);
        // SAFETY: as in `submit`.
        unsafe { gusset_take(raw, 1, &mut id, &mut p, &mut n, st) }
    }

    fn cancel(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        // SAFETY: as in `submit`.
        unsafe { gusset_cancel(raw, 1, st) }
    }

    fn cancel_all(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        // SAFETY: as in `submit`.
        unsafe { gusset_cancel_all(raw, st) }
    }

    fn buf_alloc(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        let (mut id, mut p) = (0u64, ptr::null_mut());
        // SAFETY: as in `submit`.
        unsafe { gusset_buf_alloc(raw, 64, &mut id, &mut p, st) }
    }

    fn buf_free(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        // SAFETY: as in `submit`.
        unsafe { gusset_buf_free(raw, 1, st) }
    }

    fn handle_ring(raw: *mut Handle, st: &mut FfiStatus) -> i32 {
        let mut ring: *const Ring = ptr::null();
        let (mut sh, mut sl, mut cap) = (ptr::null(), ptr::null(), 0u64);
        // SAFETY: as in `submit`. The ring is released only if handed out.
        unsafe {
            let rc = gusset_handle_ring(raw, &mut ring, &mut sh, &mut sl, &mut cap, st);
            gusset_ring_release(ring);
            rc
        }
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn a_panic_caught_in_any_handle_export_poisons_the_handle() {
        let calls: [(&str, Call); 7] = [
            ("gusset_submit", submit),
            ("gusset_take", take),
            ("gusset_cancel", cancel),
            ("gusset_cancel_all", cancel_all),
            ("gusset_buf_alloc", buf_alloc),
            ("gusset_buf_free", buf_free),
            ("gusset_handle_ring", handle_ring),
        ];

        for (name, call) in calls {
            let (handle, r) = open();
            let raw = Arc::as_ptr(&handle) as *mut Handle;
            let mut st = FfiStatus::ok();

            fault::arm();
            let rc = call(raw, &mut st);
            let code = st.code;
            // SAFETY: the export initialised `st`; every free below likewise.
            unsafe { gusset_status_free(&mut st) };
            assert_eq!(
                rc, FFI_PANIC,
                "{name}: an injected panic must report FFI_PANIC first"
            );
            assert_eq!(
                code, FFI_PANIC,
                "{name}: the status must carry the returned code"
            );
            assert!(
                handle.is_poisoned(),
                "{name}: a panic caught at the boundary left the handle unpoisoned (I2)"
            );

            let rc = submit(raw, &mut st);
            // SAFETY: `submit` initialized `st`.
            unsafe { gusset_status_free(&mut st) };
            assert_eq!(rc, FFI_POISONED, "{name}: a later submit must fail fast");
            let rc = buf_alloc(raw, &mut st);
            // SAFETY: `buf_alloc` initialized `st`.
            unsafe { gusset_status_free(&mut st) };
            assert_eq!(rc, FFI_POISONED, "{name}: a later buf_alloc must fail fast");

            assert!(handle.close().is_ok());
            // SAFETY: `r` is the read end this test opened.
            unsafe { libc::close(r) };
        }
    }

    /// The status a poisoned submit carries: code and the exact R10 text, with
    /// no source location (only a caught panic has one).
    fn assert_refused_as_poisoned(raw: *mut Handle, header: &CallHeader, why: &str) {
        let mut st = FfiStatus::ok();
        let mut ticket = 0u64;
        let input = [0u8; 1];
        // SAFETY: `raw` is live for the call; every pointer is local.
        let rc = unsafe { gusset_submit(raw, header, input.as_ptr(), 1, 0, &mut ticket, &mut st) };
        let (code, line) = (st.code, st.line);
        // SAFETY: the export initialised msg/msg_len as a valid (ptr, len) pair.
        let msg = unsafe {
            if st.msg.is_null() {
                String::new()
            } else {
                String::from_utf8_lossy(std::slice::from_raw_parts(st.msg, st.msg_len)).into_owned()
            }
        };
        // SAFETY: the export initialised `st`.
        unsafe { gusset_status_free(&mut st) };
        assert_eq!(
            rc, FFI_POISONED,
            "{why}: submit must be refused as poisoned"
        );
        assert_eq!(code, FFI_POISONED, "{why}: the status must carry the code");
        assert_eq!(msg, "handle is poisoned", "{why}: R10 text");
        assert_eq!(line, 0, "{why}: a poisoned refusal has no source location");
        assert_eq!(ticket, 0, "{why}: a refused submit must not mint a ticket");
    }

    /// R10, both ways a handle gets poisoned: a panic caught at the export
    /// (FFI_PANIC) and a panic inside the engine on a worker. Each must leave
    /// the next `gusset_submit` answering FFI_POISONED with the R10 text, ahead
    /// of every other validation, so a header that would otherwise be refused
    /// as malformed still reads as poisoned.
    #[test]
    #[cfg_attr(miri, ignore)]
    fn submit_after_a_panic_is_refused_with_handle_is_poisoned() {
        // Poisoned by an FFI_PANIC.
        let (handle, r) = open();
        let raw = Arc::as_ptr(&handle) as *mut Handle;
        let mut st = FfiStatus::ok();
        fault::arm();
        assert_eq!(submit(raw, &mut st), FFI_PANIC);
        // SAFETY: the export initialised `st`.
        unsafe { gusset_status_free(&mut st) };
        let ok_header = CallHeader::default();
        assert_refused_as_poisoned(raw, &ok_header, "after FFI_PANIC");
        let bad_flags = CallHeader {
            flags: !0,
            ..CallHeader::default()
        };
        assert_refused_as_poisoned(raw, &bad_flags, "after FFI_PANIC, unknown flag bits");
        assert!(handle.close().is_ok());
        // SAFETY: `r` is the read end this test opened.
        unsafe { libc::close(r) };

        // Poisoned by the engine panicking on a worker (diagnostic mode 1).
        let (handle, r) = open();
        let raw = Arc::as_ptr(&handle) as *mut Handle;
        let diag = CallHeader {
            flags: crate::header::GUSSET_FLAG_DIAGNOSTIC_ENGINE,
            ..CallHeader::default()
        };
        let mut st = FfiStatus::ok();
        let mut ticket = 0u64;
        let input = [1u8];
        // SAFETY: `raw` is live; every pointer is local.
        let rc = unsafe { gusset_submit(raw, &diag, input.as_ptr(), 1, 0, &mut ticket, &mut st) };
        assert_eq!(rc, FFI_OK);
        // The completion record is written after the worker latched the poison.
        let mut rec = [0u8; 8];
        // SAFETY: reading 8 bytes into a local buffer from the pipe this test owns.
        let n = unsafe { libc::read(r, rec.as_mut_ptr() as *mut libc::c_void, 8) };
        assert_eq!(n, 8, "no completion record for the panicking job");
        assert_refused_as_poisoned(raw, &ok_header, "after an engine panic on a worker");
        assert!(handle.close().is_ok());
        // SAFETY: `r` is the read end this test opened.
        unsafe { libc::close(r) };
    }
}

/// The caller's own bad arguments reach a C host as `FFI_BAD_ARG`, not
/// `FFI_ERR` (`DECISIONS.md` 2026-10-24): the pool size, a negative or non-FIFO
/// completion descriptor, unknown `CallHeader` flag bits, and a buffer length of
/// zero or over the ceiling. Go validates the pool size and the buffer length
/// before it calls in and never builds a bad descriptor or flag word, so none
/// of this is reachable from the public Go API; the exports are driven here
/// directly.
///
/// Every refusal outside that list keeps `FFI_ERR`, and the last test says so.
#[cfg(test)]
mod argument_refusal_tests {
    use super::*;
    use crate::header::GUSSET_FLAG_DIAGNOSTIC_ENGINE;
    use crate::pool::MAX_POOL_SIZE;

    /// The status's message, with the status freed.
    fn take_msg(st: &mut FfiStatus) -> String {
        let msg = if st.msg.is_null() {
            String::new()
        } else {
            // SAFETY: a non-null `msg` is `msg_len` bytes the export allocated.
            let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
            String::from_utf8_lossy(bytes).into_owned()
        };
        // SAFETY: the export initialised `st`.
        unsafe { gusset_status_free(st) };
        msg
    }

    /// Calls `gusset_handle_open`, returning its code, the status code it wrote
    /// and the message. A handle it opened is closed again.
    fn open_with(pool_size: u32, fd: i32) -> (i32, i32, String) {
        let mut handle: *mut Handle = ptr::null_mut();
        let mut st = FfiStatus::ok();
        // SAFETY: `handle` and `st` are valid locals.
        let rc = unsafe { gusset_handle_open(pool_size, fd as usize, &mut handle, &mut st) };
        let code = st.code;
        let msg = take_msg(&mut st);
        if rc == FFI_OK {
            let mut close_st = FfiStatus::ok();
            // SAFETY: the open succeeded, so `handle` is live and `close_st` is local.
            let close_rc = unsafe { gusset_handle_close(handle, &mut close_st) };
            assert_eq!(close_rc, FFI_OK);
        } else {
            assert!(handle.is_null(), "a refused open wrote a handle");
        }
        (rc, code, msg)
    }

    fn pipe() -> (i32, i32) {
        let mut fds = [0i32; 2];
        // SAFETY: `fds` is a valid two-element array for pipe(2) to fill.
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0, "pipe() failed");
        (fds[0], fds[1])
    }

    fn close_fd(fd: i32) {
        // SAFETY: the test owns `fd`.
        unsafe { libc::close(fd) };
    }

    fn assert_bad_arg(got: (i32, i32, String), what: &str, needle: &str) {
        let (rc, code, msg) = got;
        assert_eq!(rc, FFI_BAD_ARG, "{what}: returned code (message: {msg})");
        assert_eq!(code, FFI_BAD_ARG, "{what}: status code (message: {msg})");
        assert!(msg.contains(needle), "{what}: message was {msg:?}");
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn open_refuses_its_arguments_as_bad_arg() {
        let (r, w) = pipe();

        assert_bad_arg(
            open_with(MAX_POOL_SIZE as u32 + 1, w),
            "pool size over the ceiling",
            "exceeds maximum",
        );
        assert_bad_arg(
            open_with(u32::MAX, w),
            "pool size u32::MAX",
            "exceeds maximum",
        );
        assert_bad_arg(open_with(1, -1), "negative fd", "exceeds INT32_MAX");

        // Open, writable, and not a FIFO.
        // SAFETY: a NUL-terminated path; the descriptor is closed below.
        let file = unsafe { libc::open(c"/dev/null".as_ptr(), libc::O_WRONLY) };
        assert!(file >= 0, "cannot open /dev/null");
        assert_bad_arg(
            open_with(1, file),
            "a non-FIFO descriptor",
            "not the write end",
        );
        close_fd(file);

        // The read end is a FIFO, but not open for writing.
        assert_bad_arg(
            open_with(1, r),
            "the read end of a pipe",
            "not the write end",
        );

        // A descriptor that is not open at all. i32::MAX, not a just-closed
        // pipe end: tests in this binary open pipes concurrently, and a number
        // another test has been handed since would be a valid descriptor here.
        assert_bad_arg(
            open_with(1, i32::MAX),
            "a descriptor that is not open",
            "not the write end",
        );

        // Control: the same pipe opens with valid arguments, so the refusals
        // above were about the arguments.
        let (rc, code, msg) = open_with(1, w);
        assert_eq!((rc, code), (FFI_OK, FFI_OK), "a valid open: {msg}");
        close_fd(r);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn submit_refuses_unknown_flag_bits_as_bad_arg() {
        let (r, w) = pipe();
        let handle = match Handle::open(1, w) {
            Ok(h) => h,
            Err(e) => panic!("open failed: {e}"),
        };
        let raw = Arc::as_ptr(&handle) as *mut Handle;
        let input = [0u8; 1];

        let bad = CallHeader {
            flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | (1 << 31),
            ..CallHeader::default()
        };
        let mut ticket = 0u64;
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is live; every pointer is local.
        let rc = unsafe { gusset_submit(raw, &bad, input.as_ptr(), 1, 0, &mut ticket, &mut st) };
        let code = st.code;
        let msg = take_msg(&mut st);
        assert_eq!(rc, FFI_BAD_ARG, "unknown flag bits: {msg}");
        assert_eq!(code, FFI_BAD_ARG, "unknown flag bits, status: {msg}");
        assert!(msg.contains("unknown CallHeader flag"), "{msg:?}");
        assert!(
            !handle.is_poisoned(),
            "a refused argument poisoned the handle"
        );

        assert!(handle.close().is_ok());
        close_fd(r);
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn buf_alloc_refuses_a_bad_length_as_bad_arg() {
        let (r, w) = pipe();
        let handle = match Handle::open(1, w) {
            Ok(h) => h,
            Err(e) => panic!("open failed: {e}"),
        };
        let raw = Arc::as_ptr(&handle) as *mut Handle;

        for (len, needle) in [
            (0usize, "greater than zero"),
            (crate::pool::sys::MAX_BUFFER_BYTES + 1, "exceeds maximum"),
        ] {
            let (mut id, mut p) = (0u64, ptr::null_mut());
            let mut st = FfiStatus::ok();
            // SAFETY: `raw` is live; every pointer is local.
            let rc = unsafe { gusset_buf_alloc(raw, len, &mut id, &mut p, &mut st) };
            let code = st.code;
            let msg = take_msg(&mut st);
            assert_eq!(rc, FFI_BAD_ARG, "length {len}: {msg}");
            assert_eq!(code, FFI_BAD_ARG, "length {len}, status: {msg}");
            assert!(msg.contains(needle), "length {len}: {msg:?}");
            assert_eq!(id, 0, "a refused length registered a buffer");
        }

        // Control: a valid length allocates.
        let (mut id, mut p) = (0u64, ptr::null_mut());
        let mut st = FfiStatus::ok();
        // SAFETY: as above.
        let rc = unsafe { gusset_buf_alloc(raw, 64, &mut id, &mut p, &mut st) };
        assert_eq!(rc, FFI_OK, "a valid length: {}", take_msg(&mut st));
        assert!(handle.buf_free(id).is_ok());

        assert!(handle.close().is_ok());
        close_fd(r);
    }

    /// The change is the enumerated refusals and nothing more: a refusal that
    /// is not the caller's argument stays `FFI_ERR`.
    #[test]
    #[cfg_attr(miri, ignore)]
    fn refusals_outside_the_argument_list_stay_ffi_err() {
        let (r, w) = pipe();
        let handle = match Handle::open(1, w) {
            Ok(h) => h,
            Err(e) => panic!("open failed: {e}"),
        };
        let raw = Arc::as_ptr(&handle) as *mut Handle;

        // An unknown input buffer id is neither a flag nor a length.
        let header = CallHeader::default();
        let mut ticket = 0u64;
        let mut st = FfiStatus::ok();
        // SAFETY: `raw` is live; every pointer is local.
        let rc =
            unsafe { gusset_submit(raw, &header, ptr::null(), 0, u64::MAX, &mut ticket, &mut st) };
        let msg = take_msg(&mut st);
        assert_eq!(rc, FFI_ERR, "an unknown buffer id: {msg}");
        assert!(msg.contains("not found"), "{msg:?}");

        // A ticket nobody holds.
        let (mut id, mut p, mut n) = (0u64, ptr::null_mut(), 0usize);
        let mut st = FfiStatus::ok();
        // SAFETY: as above.
        let rc = unsafe { gusset_take(raw, u64::MAX, &mut id, &mut p, &mut n, &mut st) };
        let msg = take_msg(&mut st);
        assert_eq!(rc, FFI_ERR, "an unknown ticket: {msg}");

        assert!(handle.close().is_ok());
        close_fd(r);
    }
}

/// Held by every unit test that logs a line and then drains the process-wide
/// log ring to find it, and by every one that reads or overflows the ring or
/// the dropped-lines counter (`log_reentry_tests`). Draining consumes, and
/// tests in this binary run in parallel, so without it one test's drain can
/// take another's line between that test's log and its own drain, and the
/// overflow test's filler can evict it.
#[cfg(test)]
pub(crate) static LOG_RING_DRAIN_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

/// A panic caught inside `gusset_shutdown` or `gusset_init` is reported as
/// `FFI_PANIC`. Both returned `FFI_ERR`, and for shutdown that is the
/// drain-budget-expired code, so Go told the caller "work still in flight" when
/// the truth was "shutdown itself failed; drain state unknown".
///
/// The fault trips before `pool::shutdown` runs, so this never sets the
/// process-wide shutdown latch under the other tests in this binary.
#[cfg(test)]
mod lifecycle_panic_tests {
    use super::*;

    #[test]
    fn a_panic_inside_shutdown_is_not_reported_as_budget_expiry() {
        fault::arm();
        // SAFETY: no pointer arguments.
        let rc = unsafe { gusset_shutdown(0) };
        assert_eq!(rc, FFI_PANIC, "a caught shutdown panic must be FFI_PANIC");
        assert_ne!(rc, FFI_ERR, "FFI_ERR means the drain budget expired");
        assert!(
            !crate::pool::is_shutting_down(),
            "the injected fault must stop shutdown before it latches"
        );
    }

    #[test]
    fn a_panic_inside_init_is_reported_as_a_panic() {
        fault::arm();
        // SAFETY: no pointer arguments.
        let rc = unsafe { gusset_init() };
        assert_eq!(rc, FFI_PANIC);
    }

    /// `gusset_init(void)` has no status out-parameter, so the panic text is
    /// reported only through the log ring; `ffi.Init` drains it from there.
    #[test]
    fn an_init_panic_text_lands_in_the_log_ring() {
        let _drain = LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        fault::arm();
        // SAFETY: no pointer arguments.
        assert_eq!(unsafe { gusset_init() }, FFI_PANIC);

        // Other tests in this binary log too, so read the whole ring and look
        // for the line rather than expecting it to be the only one.
        let mut drained = Vec::new();
        loop {
            let mut buf = vec![0u8; LOG_RING_CAPACITY];
            let mut written = 0usize;
            // SAFETY: `buf` is writable for `buf.len()` bytes and `written` is a valid out pointer.
            unsafe { gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
            if written == 0 {
                break;
            }
            drained.extend_from_slice(&buf[..written]);
        }
        let text = String::from_utf8_lossy(&drained);
        assert!(
            text.lines().any(|l| l.contains("gusset: init panicked: ")),
            "the init panic text never reached the log ring: {text:?}"
        );
    }

    #[test]
    fn structured_log_formats_json_with_escaping_and_optional_fields() {
        let mut ctx = LogContext {
            trace_id: Some([
                0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x32, 0x54, 0x76, 0x98, 0xba,
                0xdc, 0xfe,
            ]),
            span_id: Some([0xaa, 0xbb, 0xcc, 0xdd, 0x01, 0x02, 0x03, 0x04]),
            handle_id: Some(7),
            opcode: Some(42),
            ticket: Some(99),
        };
        let line = format_structured_log(
            123456789,
            LogLevel::Warn,
            "quote \" slash \\ nl \n cr \r tab \t nul \x00 euro €",
            &ctx,
        );
        assert!(
            !line.contains('\n'),
            "JSONL line must not contain raw newline"
        );
        assert_eq!(
            line,
            r#"{"ts_ns":123456789,"level":"WARN","msg":"quote \" slash \\ nl \n cr \r tab \t nul \u0000 euro €","trace_id":"0123456789abcdef1032547698badcfe","span_id":"aabbccdd01020304","handle_id":7,"opcode":42,"ticket":99}"#
        );

        // Zero trace/span IDs and None fields are omitted.
        ctx.trace_id = Some([0u8; 16]);
        ctx.span_id = Some([0u8; 8]);
        ctx.handle_id = None;
        ctx.opcode = None;
        ctx.ticket = None;
        let minimal = format_structured_log(42, LogLevel::Info, "plain", &ctx);
        assert_eq!(minimal, r#"{"ts_ns":42,"level":"INFO","msg":"plain"}"#);
    }

    #[test]
    fn structured_log_preserves_whole_line_eviction_and_draining() {
        let _drain = LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        // Drain any residual lines from earlier tests.
        loop {
            let mut buf = vec![0u8; LOG_RING_CAPACITY];
            let mut written = 0usize;
            // SAFETY: buf is valid and written is a valid out pointer.
            unsafe { gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
            if written == 0 {
                break;
            }
        }

        let ctx = LogContext {
            trace_id: Some([1u8; 16]),
            span_id: Some([2u8; 8]),
            handle_id: Some(3),
            opcode: Some(4),
            ticket: Some(5),
        };
        for i in 0..500 {
            log_structured(
                LogLevel::Info,
                &format!("overflow event {} {}", i, "x".repeat(160)),
                &ctx,
            );
        }

        let mut all = Vec::new();
        loop {
            let mut buf = vec![0u8; 4096];
            let mut written = 0usize;
            // SAFETY: buf is valid and written is a valid out pointer.
            unsafe { gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
            if written == 0 {
                break;
            }
            let chunk = std::str::from_utf8(&buf[..written]);
            assert!(chunk.is_ok(), "drained chunk must be valid UTF-8");
            all.extend_from_slice(&buf[..written]);
        }
        let text = String::from_utf8_lossy(&all);
        let lines: Vec<&str> = text.lines().collect();
        assert!(!lines.is_empty(), "expected drained structured lines");
        for l in &lines {
            assert!(
                l.starts_with("{\"ts_ns\":"),
                "expected whole JSONL line, got: {l:?}"
            );
            assert!(
                l.ends_with('}'),
                "expected complete JSON object, got: {l:?}"
            );
        }
    }

    #[test]
    fn init_and_shutdown_contain_secondary_panics_and_clear_stale_locations() {
        install_panic_hook();

        // Primary panic in gusset_init clears its recorded panic location.
        fault::arm();
        // SAFETY: no pointer arguments.
        assert_eq!(unsafe { gusset_init() }, FFI_PANIC);
        assert!(
            take_panic_location().is_none(),
            "gusset_init must not leave a stale panic location"
        );

        // Secondary panic during gusset_init payload handling is contained and
        // leaves no stale panic location.
        fault::arm();
        fault::arm_lifecycle_log();
        // SAFETY: no pointer arguments.
        assert_eq!(unsafe { gusset_init() }, FFI_PANIC);
        assert!(
            take_panic_location().is_none(),
            "secondary panic in gusset_init must not leave a stale panic location"
        );

        // Primary panic in gusset_shutdown clears its recorded panic location.
        fault::arm();
        // SAFETY: no pointer arguments.
        assert_eq!(unsafe { gusset_shutdown(0) }, FFI_PANIC);
        assert!(
            !crate::pool::is_shutting_down(),
            "injected fault must stop shutdown before latching"
        );
        assert!(
            take_panic_location().is_none(),
            "gusset_shutdown must not leave a stale panic location"
        );

        // Secondary panic during gusset_shutdown payload handling is contained
        // and leaves no stale panic location.
        fault::arm();
        fault::arm_lifecycle_log();
        // SAFETY: no pointer arguments.
        assert_eq!(unsafe { gusset_shutdown(0) }, FFI_PANIC);
        assert!(
            !crate::pool::is_shutting_down(),
            "injected fault must stop shutdown before latching"
        );
        assert!(
            take_panic_location().is_none(),
            "secondary panic in gusset_shutdown must not leave a stale panic location"
        );
    }
}

/// Tests for `GUSSET_FLAG_TAKE_COPY_OUT` in `gusset_take`:
/// - direct copy-out when the flag is set and `*out_ptr` / `*out_len` fit;
/// - fallback to `RawBuffer` when `dst` is NULL or too small;
/// - empty result encoding (`out_buf_id == 0`, `out_ptr == NULL`, `out_len == 0`);
/// - C-host compatibility when the flag is omitted (never reads `*out_ptr`/`*out_len`);
/// - promoted `JobResult::Buffer` (> 4096 B) still returns `TAKE_OWNED_FLAG`.
#[cfg(test)]
mod take_copy_out_tests {
    use super::*;
    use crate::header::{GUSSET_FLAG_DIAGNOSTIC_ENGINE, GUSSET_FLAG_TAKE_COPY_OUT};
    use crate::pool::TAKE_OWNED_FLAG;

    fn make_pipe() -> (i32, i32) {
        let mut fds = [0i32; 2];
        // SAFETY: `fds` is a valid 2-int array.
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0);
        (fds[0], fds[1])
    }

    fn read_ticket(fd: i32) -> u64 {
        let mut buf = [0u8; 8];
        let mut got = 0;
        while got < 8 {
            // SAFETY: `buf[got..]` is writable for `8 - got` bytes.
            let n = unsafe {
                libc::read(
                    fd,
                    buf[got..].as_mut_ptr() as *mut libc::c_void,
                    buf.len() - got,
                )
            };
            assert!(n > 0, "pipe read returned {n}");
            got += n as usize;
        }
        u64::from_ne_bytes(buf)
    }

    fn submit_echo(raw: *mut Handle, r: i32, flags: u32, payload: &[u8]) -> u64 {
        let header = CallHeader {
            flags,
            ..Default::default()
        };
        let mut ticket = 0u64;
        let rc = if payload.len() <= crate::pool::MAX_INLINE_INPUT {
            // SAFETY: `raw` is live; `header` and `ticket` are local.
            unsafe {
                gusset_submit(
                    raw,
                    &header,
                    payload.as_ptr(),
                    payload.len(),
                    0,
                    &mut ticket,
                    ptr::null_mut(),
                )
            }
        } else {
            let mut in_id = 0u64;
            let mut in_ptr = ptr::null_mut();
            // SAFETY: `raw` is live; `in_id` and `in_ptr` are local.
            let alloc_rc = unsafe {
                gusset_buf_alloc(raw, payload.len(), &mut in_id, &mut in_ptr, ptr::null_mut())
            };
            assert_eq!(alloc_rc, FFI_OK);
            // SAFETY: `in_ptr` is valid for `payload.len()` bytes.
            unsafe { ptr::copy_nonoverlapping(payload.as_ptr(), in_ptr, payload.len()) };
            // SAFETY: `raw` is live; `header` and `ticket` are local.
            let rc = unsafe {
                gusset_submit(
                    raw,
                    &header,
                    ptr::null(),
                    0,
                    in_id,
                    &mut ticket,
                    ptr::null_mut(),
                )
            };
            assert_eq!(rc, FFI_OK);
            assert_eq!(read_ticket(r), ticket);
            // SAFETY: `raw` is live and `in_id` was allocated on it.
            let free_rc = unsafe { gusset_buf_free(raw, in_id, ptr::null_mut()) };
            assert_eq!(free_rc, FFI_OK);
            return ticket;
        };
        assert_eq!(rc, FFI_OK);
        assert_eq!(read_ticket(r), ticket);
        ticket
    }

    #[test]
    #[cfg_attr(miri, ignore)]
    fn copy_out_flag_copies_directly_falls_back_when_small_and_ignores_unflagged() {
        let (r, w) = make_pipe();
        let mut raw: *mut Handle = ptr::null_mut();
        // SAFETY: `w` is a valid pipe write end; `raw` is a valid out pointer.
        let open_rc =
            unsafe { gusset_handle_open(1, w as libc::uintptr_t, &mut raw, ptr::null_mut()) };
        assert_eq!(open_rc, FFI_OK);

        let copy_flags = GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_TAKE_COPY_OUT;

        // 1. Flag set + destination fits: copies directly, buf_id == 0, out_ptr unchanged.
        let payload: Vec<u8> = (0..256)
            .map(|i| if i == 0 { 0 } else { (i & 0xff) as u8 })
            .collect();
        let ticket = submit_echo(raw, r, copy_flags, &payload);
        let mut dst = [0xAAu8; 512];
        let dst_addr = dst.as_mut_ptr();
        let mut buf_id = 999u64;
        let mut out_ptr = dst_addr;
        let mut out_len = dst.len();
        // SAFETY: `raw` is live; `dst` is writable for `out_len` bytes.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_eq!(buf_id, 0, "copy-out must not allocate a registry buffer");
        assert_eq!(out_ptr, dst_addr, "out_ptr stays pointing at caller buffer");
        assert_eq!(out_len, payload.len());
        assert_eq!(&dst[..payload.len()], payload.as_slice());
        assert_eq!(dst[payload.len()], 0xAA, "must not overwrite past payload");

        // 2. Flag set + destination too small: falls back to RawBuffer without touching dst.
        let ticket = submit_echo(raw, r, copy_flags, &payload);
        let mut small_dst = [0x55u8; 64];
        let mut buf_id = 0u64;
        let mut out_ptr = small_dst.as_mut_ptr();
        let mut out_len = small_dst.len();
        // SAFETY: `raw` is live; `small_dst` is writable for `out_len` bytes.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_ne!(buf_id, 0, "short dst must fall back to registry buffer");
        assert_eq!(buf_id & TAKE_OWNED_FLAG, 0);
        assert_eq!(out_len, payload.len());
        assert_eq!(small_dst, [0x55u8; 64], "short dst must not be modified");
        // SAFETY: `out_ptr` is valid for `out_len` bytes until `gusset_buf_free`.
        let got = unsafe { std::slice::from_raw_parts(out_ptr, out_len) };
        assert_eq!(got, payload.as_slice());
        // SAFETY: `raw` is live and `buf_id` is a valid buffer id.
        let free_rc = unsafe { gusset_buf_free(raw, buf_id, ptr::null_mut()) };
        assert_eq!(free_rc, FFI_OK);

        // 3. Flag set + NULL dst: falls back to RawBuffer.
        let ticket = submit_echo(raw, r, copy_flags, &payload);
        let mut buf_id = 0u64;
        let mut out_ptr: *mut u8 = ptr::null_mut();
        let mut out_len = 4096usize;
        // SAFETY: `raw` is live; out params are valid.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_ne!(buf_id, 0, "null dst must fall back to registry buffer");
        assert_eq!(out_len, payload.len());
        // SAFETY: `out_ptr` is valid for `out_len` bytes until `gusset_buf_free`.
        let got = unsafe { std::slice::from_raw_parts(out_ptr, out_len) };
        assert_eq!(got, payload.as_slice());
        // SAFETY: `raw` is live and `buf_id` is a valid buffer id.
        let free_rc = unsafe { gusset_buf_free(raw, buf_id, ptr::null_mut()) };
        assert_eq!(free_rc, FFI_OK);

        // 4. Flag set + empty result: out_buf_id == 0, out_ptr == NULL, out_len == 0.
        let ticket = submit_echo(raw, r, copy_flags, &[]);
        let mut buf_id = 999u64;
        let mut out_ptr = dst.as_mut_ptr();
        let mut out_len = dst.len();
        // SAFETY: `raw` is live; out params are valid.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_eq!(buf_id, 0);
        assert!(out_ptr.is_null());
        assert_eq!(out_len, 0);

        // 5. Flag NOT set + sentinel non-null dangling pointer: gusset_take must
        //    never dereference *out_ptr or read *out_len, and must allocate a buffer.
        let ticket = submit_echo(raw, r, GUSSET_FLAG_DIAGNOSTIC_ENGINE, &payload);
        let mut buf_id = 0u64;
        let mut out_ptr = std::ptr::dangling_mut::<u8>();
        let mut out_len = usize::MAX;
        // SAFETY: `raw` is live; without GUSSET_FLAG_TAKE_COPY_OUT, gusset_take only writes out params.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_ne!(
            buf_id, 0,
            "unflagged ticket must allocate a registry buffer"
        );
        assert_eq!(out_len, payload.len());
        // SAFETY: `out_ptr` is valid for `out_len` bytes until `gusset_buf_free`.
        let got = unsafe { std::slice::from_raw_parts(out_ptr, out_len) };
        assert_eq!(got, payload.as_slice());
        // SAFETY: `raw` is live and `buf_id` is a valid buffer id.
        let free_rc = unsafe { gusset_buf_free(raw, buf_id, ptr::null_mut()) };
        assert_eq!(free_rc, FFI_OK);

        // 6. Flag set + promoted > 4096 B result: returns TAKE_OWNED_FLAG buffer.
        let big: Vec<u8> = (0..4097)
            .map(|i| if i == 0 { 0 } else { (i & 0xff) as u8 })
            .collect();
        let ticket = submit_echo(raw, r, copy_flags, &big);
        let mut buf_id = 0u64;
        let mut out_ptr = dst.as_mut_ptr();
        let mut out_len = dst.len();
        // SAFETY: `raw` is live; out params are valid.
        let rc = unsafe {
            gusset_take(
                raw,
                ticket,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                ptr::null_mut(),
            )
        };
        assert_eq!(rc, FFI_OK);
        assert_ne!(
            buf_id & TAKE_OWNED_FLAG,
            0,
            "promoted result keeps TAKE_OWNED_FLAG"
        );
        assert_eq!(out_len, big.len());
        // SAFETY: `out_ptr` is valid for `out_len` bytes until `gusset_buf_free`.
        let got = unsafe { std::slice::from_raw_parts(out_ptr, out_len) };
        assert_eq!(got, big.as_slice());
        // SAFETY: `raw` is live and `buf_id & !TAKE_OWNED_FLAG` is a valid buffer id.
        let free_rc = unsafe { gusset_buf_free(raw, buf_id & !TAKE_OWNED_FLAG, ptr::null_mut()) };
        assert_eq!(free_rc, FFI_OK);

        // SAFETY: `raw` is live and owned by this test.
        let close_rc = unsafe { gusset_handle_close(raw, ptr::null_mut()) };
        assert_eq!(close_rc, FFI_OK);
        // SAFETY: `r` is owned by this test.
        unsafe { libc::close(r) };
    }
}

/// Miri-runnable tests over C ABI exports that do not require an OS pipe:
/// `gusset_abi_layout`, `gusset_alloc_stats`, and null/bad-argument guard paths
/// for handle-bound and utility exports.
#[cfg(test)]
mod miri_export_guard_tests {
    use super::*;

    fn assert_bad_arg_status(rc: i32, st: &mut FfiStatus, what: &str) {
        assert_eq!(rc, FFI_BAD_ARG, "{what}: expected FFI_BAD_ARG");
        assert_eq!(
            st.code, FFI_BAD_ARG,
            "{what}: status code must be FFI_BAD_ARG"
        );
        assert!(
            !st.msg.is_null() && st.msg_len > 0,
            "{what}: status must carry a diagnostic message"
        );
        // SAFETY: the export initialized `st`.
        unsafe { gusset_status_free(st) };
        assert!(st.msg.is_null() && st.msg_len == 0);
    }

    #[test]
    fn gusset_abi_layout_writes_expected_layout_and_ignores_null() {
        // SAFETY: null out pointer is a documented no-op.
        unsafe { gusset_abi_layout(ptr::null_mut()) };

        let mut out = AbiLayout {
            version: 0,
            sizes: [0; ABI_TYPE_COUNT],
            aligns: [0; ABI_TYPE_COUNT],
        };
        // SAFETY: `out` is valid writable memory for `AbiLayout`.
        unsafe { gusset_abi_layout(&mut out) };

        assert_eq!(out.version, GUSSET_ABI_VERSION);
        assert_eq!(
            out.sizes,
            [
                size_of::<CallHeader>() as u32,
                size_of::<FfiStatus>() as u32,
                size_of::<AbiLayout>() as u32,
                size_of::<AllocStats>() as u32,
            ]
        );
        assert_eq!(
            out.aligns,
            [
                align_of::<CallHeader>() as u32,
                align_of::<FfiStatus>() as u32,
                align_of::<AbiLayout>() as u32,
                align_of::<AllocStats>() as u32,
            ]
        );
    }

    #[test]
    fn gusset_alloc_stats_writes_stats_and_ignores_null() {
        // SAFETY: null out pointer is a documented no-op.
        unsafe { gusset_alloc_stats(ptr::null_mut()) };

        let mut before = AllocStats::default();
        // SAFETY: `before` is valid writable memory for `AllocStats`.
        unsafe { gusset_alloc_stats(&mut before) };

        alloc::count_buffer_alloc(512);
        let mut after_alloc = AllocStats::default();
        // SAFETY: `after_alloc` is valid writable memory for `AllocStats`.
        unsafe { gusset_alloc_stats(&mut after_alloc) };
        alloc::count_buffer_dealloc(512);

        assert!(
            after_alloc.peak_bytes >= before.peak_bytes,
            "peak_bytes must be monotonic"
        );
        assert!(
            after_alloc.alloc_count > before.alloc_count,
            "alloc_count must advance on buffer alloc"
        );
    }

    #[test]
    fn null_and_bad_arg_guards_for_exports_without_pipes() {
        let header = CallHeader::default();
        let mut ticket = 0u64;
        let mut buf_id = 0u64;
        let mut out_ptr: *mut u8 = ptr::null_mut();
        let mut out_len = 0usize;
        let mut ring: *const Ring = ptr::null();
        let mut shared: *const u8 = ptr::null();
        let mut slots: *const u8 = ptr::null();
        let mut capacity = 0u64;
        let mut st = FfiStatus::ok();

        // gusset_handle_close
        // SAFETY: testing documented null-pointer guards with valid local out/status pointers.
        unsafe {
            let rc = gusset_handle_close(ptr::null_mut(), &mut st);
            assert_bad_arg_status(rc, &mut st, "handle_close(null)");
            assert_eq!(
                gusset_handle_close(ptr::null_mut(), ptr::null_mut()),
                FFI_BAD_ARG
            );
        }

        // gusset_submit (null handle, null header, null out_ticket, null status)
        // SAFETY: null handle short-circuits before dereferencing other pointers.
        unsafe {
            let rc = gusset_submit(
                ptr::null_mut(),
                &header,
                ptr::null(),
                0,
                0,
                &mut ticket,
                &mut st,
            );
            assert_bad_arg_status(rc, &mut st, "submit(null handle)");
            let rc = gusset_submit(
                ptr::null_mut(),
                ptr::null(),
                ptr::null(),
                0,
                0,
                &mut ticket,
                &mut st,
            );
            assert_bad_arg_status(rc, &mut st, "submit(null header)");
            let rc = gusset_submit(
                ptr::null_mut(),
                &header,
                ptr::null(),
                0,
                0,
                ptr::null_mut(),
                ptr::null_mut(),
            );
            assert_eq!(rc, FFI_BAD_ARG);
        }

        // gusset_take (null handle and null out pointers)
        // SAFETY: null handle short-circuits before dereferencing other pointers.
        unsafe {
            let rc = gusset_take(
                ptr::null_mut(),
                1,
                &mut buf_id,
                &mut out_ptr,
                &mut out_len,
                &mut st,
            );
            assert_bad_arg_status(rc, &mut st, "take(null handle)");
            let rc = gusset_take(
                ptr::null_mut(),
                1,
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
            );
            assert_eq!(rc, FFI_BAD_ARG);
        }

        // gusset_cancel & gusset_cancel_all
        // SAFETY: testing null handle guards.
        unsafe {
            let rc = gusset_cancel(ptr::null_mut(), 1, &mut st);
            assert_bad_arg_status(rc, &mut st, "cancel(null handle)");
            assert_eq!(
                gusset_cancel(ptr::null_mut(), 1, ptr::null_mut()),
                FFI_BAD_ARG
            );

            let rc = gusset_cancel_all(ptr::null_mut(), &mut st);
            assert_bad_arg_status(rc, &mut st, "cancel_all(null handle)");
            assert_eq!(
                gusset_cancel_all(ptr::null_mut(), ptr::null_mut()),
                FFI_BAD_ARG
            );
        }

        // gusset_handle_ring & gusset_ring_release
        // SAFETY: testing null handle and null ring guards.
        unsafe {
            let rc = gusset_handle_ring(
                ptr::null_mut(),
                &mut ring,
                &mut shared,
                &mut slots,
                &mut capacity,
                &mut st,
            );
            assert_bad_arg_status(rc, &mut st, "handle_ring(null handle)");
            let rc = gusset_handle_ring(
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
            );
            assert_eq!(rc, FFI_BAD_ARG);
            gusset_ring_release(ptr::null());
        }

        // gusset_buf_alloc & gusset_buf_free
        // SAFETY: testing null handle guards.
        unsafe {
            let rc = gusset_buf_alloc(ptr::null_mut(), 64, &mut buf_id, &mut out_ptr, &mut st);
            assert_bad_arg_status(rc, &mut st, "buf_alloc(null handle)");
            let rc = gusset_buf_alloc(
                ptr::null_mut(),
                64,
                ptr::null_mut(),
                ptr::null_mut(),
                ptr::null_mut(),
            );
            assert_eq!(rc, FFI_BAD_ARG);

            let rc = gusset_buf_free(ptr::null_mut(), 1, &mut st);
            assert_bad_arg_status(rc, &mut st, "buf_free(null handle)");
            assert_eq!(
                gusset_buf_free(ptr::null_mut(), 1, ptr::null_mut()),
                FFI_BAD_ARG
            );
        }

        // gusset_status_free & gusset_drain_logs null guards
        // SAFETY: testing documented null/zero guards.
        unsafe {
            gusset_status_free(ptr::null_mut());
            let mut written = 99usize;
            gusset_drain_logs(ptr::null_mut(), 0, &mut written);
            assert_eq!(written, 0);
            let mut buf = [0u8; 8];
            gusset_drain_logs(buf.as_mut_ptr(), buf.len(), ptr::null_mut());
        }
    }
}
