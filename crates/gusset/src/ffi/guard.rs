//! Panic firewall and FFI boundary guard (R1, R2, R3).
#![allow(unsafe_code)]

use super::status::{FfiStatus, FFI_BAD_ARG, FFI_ERR, FFI_OK, FFI_PANIC};
use crate::pool::PoolError;
use std::cell::UnsafeCell;
use std::panic::{catch_unwind, set_hook, take_hook, AssertUnwindSafe};
use std::ptr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Mutex, Once};
use std::thread::{self, ThreadId};

/// Panic location with static lifetime guarantees (R3).
#[derive(Debug, Clone, Copy)]
pub struct PanicLocation {
    /// Static string pointer to the source file name.
    pub file: &'static str,
    /// Source line number.
    pub line: u32,
}

const MAX_INTERNED_FILES: usize = 1024;
const FILE_ARENA_BYTES: usize = 64 * 1024;

/// Append-only static byte arena for interned panic file paths.
///
/// Bytes in `0..used` are written once under `FILE_INTERN_TABLE`'s lock and
/// never mutated again. Access goes exclusively through `UnsafeCell::get()`
/// without ever forming `&mut [u8; N]`, so previously returned `&'static str`
/// slices remain valid under Stacked Borrows / Miri while later paths append
/// into disjoint tail bytes.
struct FileStringArena<const N: usize> {
    bytes: UnsafeCell<[u8; N]>,
}

// SAFETY: Writes to unwritten tail bytes are serialized by the companion
// `FileInternTable` mutex; once published in `0..used`, bytes are immutable
// for the rest of the process lifetime.
unsafe impl<const N: usize> Sync for FileStringArena<N> {}

impl<const N: usize> FileStringArena<N> {
    const fn new() -> Self {
        Self {
            bytes: UnsafeCell::new([0u8; N]),
        }
    }
}

struct FileInternTable<const MAX_FILES: usize> {
    entries: [(usize, usize); MAX_FILES],
    count: usize,
    used: usize,
}

impl<const MAX_FILES: usize> FileInternTable<MAX_FILES> {
    const fn new() -> Self {
        Self {
            entries: [(0, 0); MAX_FILES],
            count: 0,
            used: 0,
        }
    }

    fn intern<const ARENA_BYTES: usize>(
        &mut self,
        arena: &'static FileStringArena<ARENA_BYTES>,
        file: &str,
    ) -> &'static str {
        if file.is_empty() {
            return "";
        }
        let base = arena.bytes.get() as *const u8;
        for &(start, len) in &self.entries[..self.count] {
            // SAFETY: `start..start+len` is within `ARENA_BYTES`, was initialized
            // from a valid `&str`, and is never mutated again; `arena` is `'static`.
            let slice = unsafe { std::slice::from_raw_parts(base.add(start), len) };
            // SAFETY: `slice` was copied verbatim from a valid UTF-8 `&str`.
            let existing = unsafe { std::str::from_utf8_unchecked(slice) };
            if existing == file {
                return existing;
            }
        }
        let len = file.len();
        let Some(end) = self.used.checked_add(len) else {
            return "unknown_file";
        };
        if self.count >= MAX_FILES || end > ARENA_BYTES {
            return "unknown_file";
        }
        let start = self.used;
        // SAFETY: `start..end` is within `ARENA_BYTES`, disjoint from all
        // previously handed-out `0..start` slices, and serialized by our mutex.
        let dst = unsafe { (arena.bytes.get() as *mut u8).add(start) };
        // SAFETY: `file` is readable for `len` bytes, `dst` is writable for `len`
        // bytes inside the static arena, and the two regions do not overlap.
        unsafe {
            ptr::copy_nonoverlapping(file.as_ptr(), dst, len);
        }
        self.entries[self.count] = (start, len);
        self.count += 1;
        self.used = end;
        // SAFETY: `dst..dst+len` now holds an exact copy of valid UTF-8 `file`
        // inside a `'static` arena and will never be mutated again.
        let slice = unsafe { std::slice::from_raw_parts(dst as *const u8, len) };
        // SAFETY: `slice` was copied verbatim from valid UTF-8 `file`.
        unsafe { std::str::from_utf8_unchecked(slice) }
    }
}

static FILE_STRING_ARENA: FileStringArena<FILE_ARENA_BYTES> = FileStringArena::new();
static FILE_INTERN_TABLE: Mutex<FileInternTable<MAX_INTERNED_FILES>> =
    Mutex::new(FileInternTable::new());

/// Interns a file path string into a process-lifetime static string without
/// allocating on the heap.
///
/// `Location::file()` borrows from the hook's argument, so the string is copied
/// once per distinct panic site into a fixed-capacity static byte arena. When
/// either the entry table or byte arena is full, this degrades gracefully to
/// `"unknown_file"` without allocating or panicking.
pub fn intern_file_string(file: &str) -> &'static str {
    if file.is_empty() {
        return "";
    }
    let mut table = FILE_INTERN_TABLE.lock().unwrap_or_else(|e| e.into_inner());
    table.intern(&FILE_STRING_ARENA, file)
}

/// Upper bound on remembered panic locations.
///
/// An entry is added by the hook and removed by `take_panic_location` on the same
/// thread, immediately after `catch_unwind` returns. Panics that nobody takes —
/// adopter code, threads Gusset does not own, a worker dying outside its
/// `catch_unwind` — leave an entry behind, and `ThreadId`s are never reused, so an
/// unbounded list grew forever and made every panic an O(n) scan of it.
///
/// Overflow evicts the oldest entry. Losing a location degrades one error message to
/// "unknown", never to a wrong location: entries are keyed by thread id, so an
/// evicted entry can only ever be missing, not mismatched.
const MAX_PANIC_LOCATIONS: usize = 256;

struct PanicLocationTable<const MAX_ENTRIES: usize> {
    entries: [Option<(ThreadId, PanicLocation)>; MAX_ENTRIES],
    len: usize,
}

impl<const MAX_ENTRIES: usize> PanicLocationTable<MAX_ENTRIES> {
    const fn new() -> Self {
        Self {
            entries: [None; MAX_ENTRIES],
            len: 0,
        }
    }

    fn record(&mut self, id: ThreadId, loc: PanicLocation) {
        for (t, existing) in self.entries[..self.len].iter_mut().flatten() {
            if *t == id {
                *existing = loc;
                return;
            }
        }
        if MAX_ENTRIES == 0 {
            return;
        }
        if self.len >= MAX_ENTRIES {
            self.entries.copy_within(1..MAX_ENTRIES, 0);
            self.entries[MAX_ENTRIES - 1] = Some((id, loc));
        } else {
            self.entries[self.len] = Some((id, loc));
            self.len += 1;
        }
    }

    fn take(&mut self, id: ThreadId) -> Option<PanicLocation> {
        let mut found = None;
        for (idx, slot) in self.entries[..self.len].iter().enumerate() {
            if let Some((t, loc)) = slot {
                if *t == id {
                    found = Some((idx, *loc));
                    break;
                }
            }
        }
        let (pos, loc) = found?;
        self.entries.copy_within(pos + 1..self.len, pos);
        self.len -= 1;
        self.entries[self.len] = None;
        Some(loc)
    }

    fn len(&self) -> usize {
        self.len
    }
}

static PANIC_LOCATIONS: Mutex<PanicLocationTable<MAX_PANIC_LOCATIONS>> =
    Mutex::new(PanicLocationTable::new());

/// Fast-path count of entries currently stored in [`PANIC_LOCATIONS`].
///
/// Updated exclusively while holding [`PANIC_LOCATIONS`], so when no unclaimed
/// panics exist the normal (non-panicking) path returns `None` from
/// [`take_panic_location`] with a single atomic load and no mutex acquisition,
/// without using `thread_local!` (R7).
static PANIC_LOCATION_COUNT: AtomicUsize = AtomicUsize::new(0);

fn record_panic_location(id: ThreadId, loc: PanicLocation) {
    let mut table = PANIC_LOCATIONS.lock().unwrap_or_else(|e| e.into_inner());
    table.record(id, loc);
    PANIC_LOCATION_COUNT.store(table.len(), Ordering::Release);
}

/// Takes the last recorded panic location on the current thread.
///
/// On the normal (non-panicking) path this checks [`PANIC_LOCATION_COUNT`] and
/// returns `None` without acquiring [`PANIC_LOCATIONS`].
pub fn take_panic_location() -> Option<PanicLocation> {
    if PANIC_LOCATION_COUNT.load(Ordering::Acquire) == 0 {
        return None;
    }
    let id = thread::current().id();
    let mut table = PANIC_LOCATIONS.lock().unwrap_or_else(|e| e.into_inner());
    let loc = table.take(id)?;
    PANIC_LOCATION_COUNT.store(table.len(), Ordering::Release);
    Some(loc)
}

/// Installs the Gusset global panic hook once (R2).
///
/// Records source location keyed by thread id in fixed-capacity static memory
/// with zero heap allocations, and skips chained hooks on `"gusset-w"` workers.
pub fn install_panic_hook() {
    // A `Once`, not a flag swapped before the hook exists: with the flag, a
    // second caller (another handle opening, gusset_init) returned while the
    // first was still between swap and set_hook, and a panic in that window
    // was caught with no location. `call_once_force` blocks concurrent callers
    // until the hook is in, and retries after a failed attempt rather than
    // poisoning every later call.
    static INSTALL: Once = Once::new();
    INSTALL.call_once_force(|_| {
        // Record the location, then call the hook we replaced on every thread
        // but a worker. libtest prints assertion failures through its hook.
        //
        // macOS's std Mutex allocates its pthread mutex on the first lock. Take
        // each lock the hook uses once here, so the first panic does not.
        drop(FILE_INTERN_TABLE.lock().unwrap_or_else(|e| e.into_inner()));
        drop(PANIC_LOCATIONS.lock().unwrap_or_else(|e| e.into_inner()));
        let previous = take_hook();
        set_hook(Box::new(move |info| {
            let id = thread::current().id();
            if let Some(l) = info.location() {
                let loc = PanicLocation {
                    file: intern_file_string(l.file()),
                    line: l.line(),
                };
                record_panic_location(id, loc);
            }
            if !thread::current()
                .name()
                .is_some_and(|n| n.starts_with("gusset-w"))
            {
                previous(info);
            }
        }));
    });
}

/// Number of panic locations currently remembered. Test and diagnostic use.
pub fn panic_location_count() -> usize {
    PANIC_LOCATION_COUNT.load(Ordering::Acquire)
}

const MAX_PANIC_PAYLOAD_BYTES: usize = 32 * 1024;

fn truncate_payload(mut s: String) -> String {
    if s.len() > MAX_PANIC_PAYLOAD_BYTES {
        let cutoff = s.floor_char_boundary(MAX_PANIC_PAYLOAD_BYTES);
        s.truncate(cutoff);
        s.push_str("... [truncated]");
    }
    s
}

/// Drops a caught panic payload without letting its destructor unwind.
///
/// The payload is engine-chosen: `panic_any(T)` where `T::drop` panics is a
/// legal Rust program. Dropping it after `catch_unwind` has returned is outside
/// every firewall, so the second panic unwound the worker thread and its ticket
/// never completed. A payload thrown by that destructor is leaked, not dropped:
/// it may be another bomb, and recursing into it has no bound.
pub fn drop_panic_payload(payload: Box<dyn std::any::Any + Send>) {
    if let Err(second) = catch_unwind(AssertUnwindSafe(move || drop(payload))) {
        // The ordinary `panic!` payloads cannot panic when dropped. Forgetting
        // them leaked a box on every panicking destructor (Miri flags it).
        if second.is::<&'static str>() || second.is::<String>() {
            let _ = catch_unwind(AssertUnwindSafe(move || drop(second)));
        } else {
            std::mem::forget(second);
        }
        // The destructor's panic recorded its own location for this thread.
        // Callers take the engine's location before disposing of the payload,
        // so this one is stale and must not be reported for the next panic.
        let _ = take_panic_location();
    }
}

/// Extracts a string representation from an arbitrary panic payload without unwrapping (R3).
///
/// Consumes the payload and disposes of it through [`drop_panic_payload`]. Take
/// the panic location first: disposal discards any location its own panic records.
pub fn extract_panic_payload(payload: Box<dyn std::any::Any + Send>) -> String {
    let msg = catch_unwind(AssertUnwindSafe(|| describe_panic_payload(&*payload))).unwrap_or_else(
        |desc_err| {
            drop_panic_payload(desc_err);
            "Unknown Rust panic payload (description panicked)".to_string()
        },
    );
    drop_panic_payload(payload);
    msg
}

/// Executes an FFI initialization or reset closure behind Gusset's panic firewall (I2, R2).
///
/// Use this inside adopter `extern "C"` entry points that return an `i32` status code
/// (such as engine registration or reset functions). Any panic raised by `f` is caught
/// before it can unwind across the `extern "C"` boundary and abort the host process.
///
/// On panic, the payload is extracted and disposed of safely via [`extract_panic_payload`]
/// (preventing a second abort if the payload's `Drop` implementation itself panics),
/// recorded to the Gusset diagnostic log ring, and [`FFI_PANIC`] is returned.
///
/// On normal completion, the closure's `i32` return value is forwarded unchanged.
pub fn guard_ffi_init<F: FnOnce() -> i32>(f: F) -> i32 {
    let _ = take_panic_location();
    match catch_unwind(AssertUnwindSafe(f)) {
        Ok(code) => code,
        Err(payload) => {
            let _ = take_panic_location();
            let msg = extract_panic_payload(payload);
            super::log_event(&format!("gusset: ffi init panicked: {}", msg));
            FFI_PANIC
        }
    }
}

/// Executes a void FFI entry point closure behind Gusset's panic firewall (I2, R2).
///
/// Use this inside adopter `extern "C"` entry points that do not return a status code.
/// Any panic raised by `f` is caught before it can unwind across the `extern "C"`
/// boundary and abort the host process.
///
/// On panic, the payload is extracted and disposed of safely via [`extract_panic_payload`]
/// (preventing a second abort if the payload's `Drop` implementation itself panics)
/// and recorded to the Gusset diagnostic log ring.
pub fn guard_ffi_void<F: FnOnce()>(f: F) {
    let _ = take_panic_location();
    if let Err(payload) = catch_unwind(AssertUnwindSafe(f)) {
        let _ = take_panic_location();
        let msg = extract_panic_payload(payload);
        super::log_event(&format!("gusset: ffi void entry point panicked: {}", msg));
    }
}

fn describe_panic_payload(payload: &(dyn std::any::Any + Send)) -> String {
    if let Some(s) = payload.downcast_ref::<&str>() {
        truncate_payload((*s).to_string())
    } else if let Some(s) = payload.downcast_ref::<String>() {
        truncate_payload(s.clone())
    } else if let Some(s) = payload.downcast_ref::<Box<str>>() {
        truncate_payload(s.to_string())
    } else if let Some(s) = payload.downcast_ref::<std::borrow::Cow<'static, str>>() {
        truncate_payload(s.to_string())
    } else if let Some(e) = payload.downcast_ref::<Box<dyn std::error::Error + Send + Sync>>() {
        truncate_payload(e.to_string())
    } else if let Some(e) = payload.downcast_ref::<Box<dyn std::error::Error + Send>>() {
        truncate_payload(e.to_string())
    } else if let Some(i) = payload.downcast_ref::<i32>() {
        format!("panic payload (i32): {}", i)
    } else if let Some(u) = payload.downcast_ref::<u32>() {
        format!("panic payload (u32): {}", u)
    } else if let Some(i) = payload.downcast_ref::<i64>() {
        format!("panic payload (i64): {}", i)
    } else if let Some(u) = payload.downcast_ref::<u64>() {
        format!("panic payload (u64): {}", u)
    } else if let Some(u) = payload.downcast_ref::<usize>() {
        format!("panic payload (usize): {}", u)
    } else if let Some(i) = payload.downcast_ref::<isize>() {
        format!("panic payload (isize): {}", i)
    } else if let Some(b) = payload.downcast_ref::<bool>() {
        format!("panic payload (bool): {}", b)
    } else {
        "Unknown Rust panic payload".to_string()
    }
}

/// Structured error passed through ffi_guard_code to populate FfiStatus (R1, R2, R3).
#[derive(Debug, Clone)]
pub struct FfiError {
    /// Return status code (FFI_ERR, FFI_PANIC, FFI_POISONED, FFI_BAD_ARG).
    pub code: i32,
    /// Detailed error message.
    pub msg: String,
    /// Source file path where error occurred.
    pub file: Option<&'static str>,
    /// Source line number where error occurred.
    pub line: u32,
}

/// An `FFI_ERR` with no source location.
///
/// Only a caught panic has a location worth reporting. This used to stamp a
/// file named `gusset.rs`, which does not exist, with this function's own line,
/// and Go printed it to users as "(at gusset.rs:204)".
impl From<String> for FfiError {
    fn from(msg: String) -> Self {
        Self {
            code: FFI_ERR,
            msg,
            file: None,
            line: 0,
        }
    }
}

/// A pool refusal keeps its class: the caller's argument is `FFI_BAD_ARG`, the
/// rest `FFI_ERR` (`DECISIONS.md` 2026-10-24).
impl From<PoolError> for FfiError {
    fn from(err: PoolError) -> Self {
        match err {
            PoolError::BadArg(msg) => Self {
                code: FFI_BAD_ARG,
                msg,
                file: None,
                line: 0,
            },
            PoolError::Failed(msg) => Self::from(msg),
        }
    }
}

impl From<&str> for FfiError {
    fn from(msg: &str) -> Self {
        Self::from(msg.to_string())
    }
}

/// Executes a closure behind the panic firewall, populates `status` (R1, R2, R3)
/// and returns the failure code, whatever `status` is.
///
/// The status is optional in every export. Reading the code back out of it
/// left a caller that passes NULL with no code at all, and every export then
/// reported `FFI_BAD_ARG` for an engine error or a caught panic alike — a C
/// host never learned its handle was poisoned (I2).
///
/// # Safety
///
/// The caller must ensure that `status` is either null or points to valid, writable
/// memory for an `FfiStatus` struct.
pub unsafe fn ffi_guard_code<F, R>(status: *mut FfiStatus, f: F) -> Result<R, i32>
where
    F: FnOnce() -> Result<R, FfiError>,
{
    if !status.is_null() {
        // SAFETY: `status` is checked non-null and the caller guarantees it
        // points to valid, writable memory for an `FfiStatus`.
        unsafe {
            ptr::write(status, FfiStatus::ok());
        }
    }

    // Go reuses OS threads across cgo calls; drop any location an earlier,
    // already-handled panic on this thread left behind (see execute_unit).
    let _ = take_panic_location();
    let unwind_result = catch_unwind(AssertUnwindSafe(f));

    match unwind_result {
        Ok(Ok(val)) => {
            if !status.is_null() {
                // SAFETY: `status` is non-null, initialized to `FfiStatus::ok()`
                // above, and uniquely writable for this call per the caller contract.
                unsafe {
                    (*status).code = FFI_OK;
                }
            }
            Ok(val)
        }
        Ok(Err(ffi_err)) => {
            if !status.is_null() {
                // Capped like a panic payload. An engine's Err(String) is as
                // unbounded as its input, and Go reads at most 64 KiB of a
                // status message, cutting wherever that lands.
                let msg = truncate_payload(ffi_err.msg);
                let bytes = msg.as_bytes();
                // No location is a null file, not a placeholder name: the
                // field is read as a path in this crate.
                let (file_ptr, file_len) = match ffi_err.file {
                    Some(f) => (f.as_ptr(), f.len()),
                    None => (ptr::null(), 0),
                };
                // SAFETY: `status` is non-null and valid for writing an
                // `FfiStatus`; the previous value written above (`FfiStatus::ok()`)
                // owns no heap message.
                unsafe {
                    ptr::write(
                        status,
                        FfiStatus::new_err(ffi_err.code, bytes, file_ptr, file_len, ffi_err.line),
                    );
                }
            }
            Err(ffi_err.code)
        }
        Err(panic_payload) => {
            // Location first: disposing of the payload can panic again and record
            // the destructor's location over the one that caused this failure.
            let loc = take_panic_location();
            let msg = extract_panic_payload(panic_payload);
            if !status.is_null() {
                let (file_ptr, file_len, line) = if let Some(l) = loc {
                    (l.file.as_ptr(), l.file.len(), l.line)
                } else {
                    (ptr::null(), 0, 0)
                };
                let status_res = catch_unwind(AssertUnwindSafe(|| {
                    FfiStatus::new_err(FFI_PANIC, msg.as_bytes(), file_ptr, file_len, line)
                }));
                let st = match status_res {
                    Ok(s) => s,
                    Err(p) => {
                        drop_panic_payload(p);
                        FfiStatus {
                            code: FFI_PANIC,
                            msg: ptr::null_mut(),
                            msg_len: 0,
                            file: file_ptr,
                            file_len,
                            line,
                        }
                    }
                };
                // SAFETY: `status` is non-null and valid for writing an
                // `FfiStatus`; the previous `FfiStatus::ok()` owns no heap message.
                unsafe {
                    ptr::write(status, st);
                }
            }
            Err(FFI_PANIC)
        }
    }
}

/// Pointer-level tests of the firewall and of status message ownership. Pure
/// and thread-free, so the nightly Miri job runs them.
#[cfg(test)]
mod tests {
    use super::*;
    use crate::ffi::gusset_status_free;
    use crate::ffi::status::FFI_BAD_ARG;

    fn msg_of(st: &FfiStatus) -> String {
        if st.msg.is_null() {
            return String::new();
        }
        // SAFETY: `st.msg` is checked non-null and points to `st.msg_len` live
        // bytes allocated by `FfiStatus::new_err` and not yet freed.
        let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
        String::from_utf8_lossy(bytes).into_owned()
    }

    #[test]
    fn the_code_survives_a_null_status() {
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r: Result<(), i32> = unsafe {
            ffi_guard_code(ptr::null_mut(), || {
                Err(FfiError {
                    code: FFI_BAD_ARG,
                    msg: "x".to_string(),
                    file: None,
                    line: 0,
                })
            })
        };
        assert_eq!(r, Err(FFI_BAD_ARG));
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r: Result<(), i32> =
            unsafe { ffi_guard_code(ptr::null_mut(), || -> Result<(), FfiError> { panic!("p") }) };
        assert_eq!(r, Err(FFI_PANIC));
        // SAFETY: `ffi_guard_code` explicitly accepts a null `status` pointer.
        let r = unsafe { ffi_guard_code(ptr::null_mut(), || Ok(7u8)) };
        assert_eq!(r, Ok(7));
    }

    #[test]
    fn a_status_message_is_freed_once_and_a_second_free_is_a_no_op() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let r: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || Err(FfiError::from("engine said no"))) };
        assert_eq!(r, Err(FFI_ERR));
        assert_eq!(st.code, FFI_ERR);
        assert_eq!(msg_of(&st), "engine said no");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
        assert!(st.msg.is_null());
        assert_eq!(st.msg_len, 0);
        // Miri reports a double free here if the first call left the pointer.
        // SAFETY: `st` was cleared to null/0 by the first `gusset_status_free`.
        unsafe { gusset_status_free(&mut st) };
        // SAFETY: `gusset_status_free` explicitly accepts a null pointer.
        unsafe { gusset_status_free(ptr::null_mut()) };
    }

    #[test]
    fn non_string_and_self_destructing_payloads_are_contained() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(7u8)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "Unknown Rust panic payload");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        struct Bomb;
        impl Drop for Bomb {
            fn drop(&mut self) {
                panic!("payload destructor");
            }
        }
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(Bomb)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    #[test]
    fn an_error_message_is_capped_on_a_char_boundary() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                Err(FfiError::from("€".repeat(20_000)))
            })
        };
        // SAFETY: `ffi_guard_code` populated `st.msg` with `st.msg_len` live bytes.
        let bytes = unsafe { std::slice::from_raw_parts(st.msg, st.msg_len) };
        assert!(bytes.len() <= MAX_PANIC_PAYLOAD_BYTES + "... [truncated]".len());
        assert!(std::str::from_utf8(bytes).is_ok());
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    /// A status names a source location only when it has a real one. Engine
    /// errors, bad arguments and poison used to carry `gusset.rs`, `ffi.rs` and
    /// `handle.rs` — none of which exist — and Go printed "(at gusset.rs:204)".
    #[test]
    fn only_a_caught_panic_carries_a_source_location() {
        fn assert_no_location(st: &FfiStatus, what: &str) {
            assert!(st.file.is_null(), "{what}: file must be null");
            assert_eq!(st.file_len, 0, "{what}: file_len");
            assert_eq!(st.line, 0, "{what}: line");
        }

        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || Err(FfiError::from("engine said no"))) };
        assert_eq!(st.code, FFI_ERR);
        assert_no_location(&st, "engine error");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        let mut st = FfiStatus::bad_arg("handle is null");
        assert_no_location(&st, "bad_arg");
        // SAFETY: `st` was constructed by `FfiStatus::bad_arg`.
        unsafe { gusset_status_free(&mut st) };

        let mut st = FfiStatus::poisoned("handle is poisoned");
        assert_no_location(&st, "poisoned");
        // SAFETY: `st` was constructed by `FfiStatus::poisoned`.
        unsafe { gusset_status_free(&mut st) };

        // The panic path still reports where it happened: this file.
        install_panic_hook();
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> =
            unsafe { ffi_guard_code(&mut st, || -> Result<(), FfiError> { panic!("located") }) };
        assert_eq!(st.code, FFI_PANIC);
        assert!(!st.file.is_null(), "a caught panic must keep its location");
        // SAFETY: `st.file` was asserted non-null and points to a `'static`
        // interned UTF-8 string of length `st.file_len`.
        let file = unsafe { std::slice::from_raw_parts(st.file, st.file_len) };
        let file = String::from_utf8_lossy(file);
        assert!(file.ends_with("ffi/guard.rs"), "panic location: {file}");
        assert!(st.line > 0);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    #[test]
    fn panic_payload_broadened_types_and_nested_bombs() {
        let mut st = FfiStatus::ok();

        // 1. Box<str>
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(Box::<str>::from("boxed str payload"))
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "boxed str payload");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        // 2. i32
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(42i32)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        assert_eq!(msg_of(&st), "panic payload (i32): 42");
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };

        // 3. Double-panic destructor bomb with non-string secondary payload
        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("inner bomb panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let _: Result<(), i32> = unsafe {
            ffi_guard_code(&mut st, || -> Result<(), FfiError> {
                std::panic::panic_any(RecursiveBomb)
            })
        };
        assert_eq!(st.code, FFI_PANIC);
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    /// Integer overflow must panic even under `--release` (`overflow-checks = true`
    /// in `[profile.release]`) and stay contained by the R2 panic firewall.
    #[test]
    fn integer_overflow_panics_and_is_contained_by_firewall() {
        let mut st = FfiStatus::ok();
        // SAFETY: `&mut st` is a valid, writable stack `FfiStatus`.
        let res = unsafe {
            ffi_guard_code(&mut st, || -> Result<u64, FfiError> {
                let x = std::hint::black_box(u64::MAX);
                let y = std::hint::black_box(1u64);
                Ok(x + y)
            })
        };
        assert_eq!(
            res,
            Err(FFI_PANIC),
            "integer overflow must panic and be caught by ffi_guard_code (not wrap silently)"
        );
        assert_eq!(st.code, FFI_PANIC);
        let msg = msg_of(&st);
        assert!(
            msg.contains("overflow"),
            "expected overflow panic message, got: {msg}"
        );
        // SAFETY: `st` was initialized by `ffi_guard_code` above.
        unsafe { gusset_status_free(&mut st) };
    }

    fn drain_all_logs() -> String {
        let mut drained = Vec::new();
        loop {
            let mut buf = vec![0u8; 65536];
            let mut written = 0usize;
            // SAFETY: `buf` is writable for `buf.len()` bytes and `written` is a valid out pointer.
            unsafe { crate::ffi::gusset_drain_logs(buf.as_mut_ptr(), buf.len(), &mut written) };
            if written == 0 {
                break;
            }
            drained.extend_from_slice(&buf[..written]);
        }
        String::from_utf8_lossy(&drained).into_owned()
    }

    #[test]
    fn guard_ffi_init_forwards_return_code_and_contains_panics() {
        assert_eq!(guard_ffi_init(|| FFI_OK), FFI_OK);
        assert_eq!(guard_ffi_init(|| -1), -1);
        assert_eq!(guard_ffi_init(|| 42), 42);

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        let rc = guard_ffi_init(|| -> i32 {
            panic!("ordinary init panic");
        });
        assert_eq!(rc, FFI_PANIC);

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi init panicked: ordinary init panic")),
            "expected init panic diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn guard_ffi_init_contains_drop_bomb_and_nested_bombs() {
        struct DropBomb;
        impl Drop for DropBomb {
            fn drop(&mut self) {
                panic!("drop bomb destructor panic");
            }
        }

        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("inner bomb destructor panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        let rc = guard_ffi_init(|| -> i32 {
            std::panic::panic_any(DropBomb);
        });
        assert_eq!(rc, FFI_PANIC);

        let rc = guard_ffi_init(|| -> i32 {
            std::panic::panic_any(RecursiveBomb);
        });
        assert_eq!(rc, FFI_PANIC);

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi init panicked: ")),
            "expected DropBomb diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn guard_ffi_void_runs_closure_and_contains_panics_and_drop_bombs() {
        let mut ran = false;
        guard_ffi_void(|| {
            ran = true;
        });
        assert!(ran);

        struct DropBomb;
        impl Drop for DropBomb {
            fn drop(&mut self) {
                panic!("void drop bomb destructor panic");
            }
        }

        struct RecursiveBomb;
        impl Drop for RecursiveBomb {
            fn drop(&mut self) {
                struct InnerBomb;
                impl Drop for InnerBomb {
                    fn drop(&mut self) {
                        panic!("void inner bomb destructor panic");
                    }
                }
                std::panic::panic_any(InnerBomb);
            }
        }

        let _drain = crate::ffi::LOG_RING_DRAIN_LOCK
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let _ = drain_all_logs();

        guard_ffi_void(|| {
            panic!("ordinary void panic");
        });
        guard_ffi_void(|| {
            std::panic::panic_any(DropBomb);
        });
        guard_ffi_void(|| {
            std::panic::panic_any(RecursiveBomb);
        });

        let logs = drain_all_logs();
        assert!(
            logs.lines()
                .any(|l| l.contains("gusset: ffi void entry point panicked: ordinary void panic")),
            "expected void panic diagnostic in log ring, got: {logs:?}"
        );
    }

    #[test]
    fn panic_location_fast_path_tracks_set_overwrite_and_take() {
        // Normal path returns None without leaving an entry behind.
        let _ = take_panic_location();
        assert!(take_panic_location().is_none());

        // Set, overwrite (must not double-count), and take.
        let id = thread::current().id();
        let first = PanicLocation {
            file: "first.rs",
            line: 10,
        };
        let second = PanicLocation {
            file: "second.rs",
            line: 20,
        };
        let before = panic_location_count();
        record_panic_location(id, first);
        let after_first = panic_location_count();
        assert!(after_first >= 1);
        record_panic_location(id, second);
        let got = take_panic_location();
        assert!(got.is_some());
        if let Some(loc) = got {
            assert_eq!(loc.file, "second.rs");
            assert_eq!(loc.line, 20);
        }
        assert!(take_panic_location().is_none());
        // Count stays in sync with the underlying table.
        let table_len = PANIC_LOCATIONS
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .len();
        assert!(table_len <= MAX_PANIC_LOCATIONS);
        let _ = (before, after_first);
    }

    #[test]
    fn static_file_interner_deduplicates_and_handles_overflow_gracefully() {
        static SMALL_ARENA_COUNT: FileStringArena<64> = FileStringArena::new();
        let mut by_count = FileInternTable::<2>::new();
        assert_eq!(by_count.intern(&SMALL_ARENA_COUNT, ""), "");
        let a1 = by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs");
        let a2 = by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs");
        assert_eq!(a1, "src/a.rs");
        assert_eq!(a1.as_ptr(), a2.as_ptr());
        let b = by_count.intern(&SMALL_ARENA_COUNT, "src/b.rs");
        assert_eq!(b, "src/b.rs");
        // Entry table full: degrades gracefully to "unknown_file".
        assert_eq!(
            by_count.intern(&SMALL_ARENA_COUNT, "src/c.rs"),
            "unknown_file"
        );
        // Already-interned entries remain valid and deduplicated.
        assert_eq!(
            by_count.intern(&SMALL_ARENA_COUNT, "src/a.rs").as_ptr(),
            a1.as_ptr()
        );

        static SMALL_ARENA_BYTES: FileStringArena<10> = FileStringArena::new();
        let mut by_bytes = FileInternTable::<8>::new();
        let first = by_bytes.intern(&SMALL_ARENA_BYTES, "123456");
        assert_eq!(first, "123456");
        // Exceeds remaining 4 bytes in static arena: degrades gracefully.
        assert_eq!(by_bytes.intern(&SMALL_ARENA_BYTES, "78901"), "unknown_file");
        // Fits in remaining 4 bytes.
        assert_eq!(by_bytes.intern(&SMALL_ARENA_BYTES, "7890"), "7890");
    }

    #[test]
    fn static_panic_location_table_evicts_oldest_on_overflow() {
        let mut table = PanicLocationTable::<2>::new();
        let id = thread::current().id();
        let loc1 = PanicLocation {
            file: "a.rs",
            line: 1,
        };
        let loc2 = PanicLocation {
            file: "b.rs",
            line: 2,
        };
        table.record(id, loc1);
        assert_eq!(table.len(), 1);
        // Same thread updates in place without consuming a second slot.
        table.record(id, loc2);
        assert_eq!(table.len(), 1);
        let taken = table.take(id);
        assert!(taken.is_some());
        if let Some(l) = taken {
            assert_eq!(l.file, "b.rs");
            assert_eq!(l.line, 2);
        }
        assert_eq!(table.len(), 0);
        assert!(table.take(id).is_none());

        // Overflow across distinct thread ids (skipped under Miri to stay fast/pure).
        #[cfg(not(miri))]
        {
            let t1 = match thread::spawn(|| thread::current().id()).join() {
                Ok(t) => t,
                Err(_) => panic!("helper thread panicked"),
            };
            let t2 = match thread::spawn(|| thread::current().id()).join() {
                Ok(t) => t,
                Err(_) => panic!("helper thread panicked"),
            };
            let t3 = match thread::spawn(|| thread::current().id()).join() {
                Ok(t) => t,
                Err(_) => panic!("helper thread panicked"),
            };
            table.record(
                t1,
                PanicLocation {
                    file: "t1.rs",
                    line: 10,
                },
            );
            table.record(
                t2,
                PanicLocation {
                    file: "t2.rs",
                    line: 20,
                },
            );
            table.record(
                t3,
                PanicLocation {
                    file: "t3.rs",
                    line: 30,
                },
            );
            assert_eq!(table.len(), 2);
            assert!(table.take(t1).is_none(), "oldest entry must be evicted");
            assert_eq!(table.take(t2).map(|l| l.line), Some(20));
            assert_eq!(table.take(t3).map(|l| l.line), Some(30));
            assert_eq!(table.len(), 0);
        }
    }
}
