//! CallHeader and job context tracking trace context, timeout, and cancellation.

use crate::continuation::ContinuationStore;
use static_assertions::{assert_eq_align, assert_eq_size};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Weak};
use std::time::{Duration, Instant};

/// 40-byte call header passed from Go to Rust across FFI.
///
/// Contains trace ID, span ID, relative timeout in nanoseconds, flags, and reserved space.
#[repr(C)]
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct CallHeader {
    /// OpenTelemetry 16-byte trace ID (or zero if absent).
    pub trace_id: [u8; 16],
    /// OpenTelemetry 8-byte span ID (or zero if absent).
    pub span_id: [u8; 8],
    /// Relative timeout in nanoseconds from submission. 0 means no timeout.
    pub timeout_ns: u64,
    /// Bit flags for call options.
    pub flags: u32,
    /// Engine dispatch opcode (`WithOpcode` / `ContextWithOpcode`). Zero means
    /// the global handler. The field still pads the header to 40 bytes.
    pub reserved: u32,
}

// Invariant: CallHeader must be exactly 40 bytes with 8-byte alignment (R9).
assert_eq_size!(CallHeader, [u8; 40]);
assert_eq_align!(CallHeader, u64);

/// Header flag: the caller explicitly opts this submission into the built-in
/// diagnostic engine (the panic zoo and pitfall work units).
///
/// The diagnostic engine selects its behaviour from the first input byte, so it
/// must never be reachable from untrusted payload data. Gusset therefore runs it
/// only when the *caller* sets this bit in `CallHeader::flags` and no real engine
/// handler is registered. A production caller never sets it, so a hostile first
/// byte cannot steer a submission into a panic.
pub const GUSSET_FLAG_DIAGNOSTIC_ENGINE: u32 = 1 << 0;

/// The caller reads completion records, not bare tickets, from the pipe.
///
/// With this bit set, a successful result of at most
/// [`INLINE_RESULT_MAX`](crate::pool::INLINE_RESULT_MAX) bytes is written into
/// the completion pipe with its ticket, and never stored for `gusset_take`: the
/// caller skips two FFI calls (`gusset_take`, `gusset_buf_free`), a registry
/// buffer, and the results-map insert and remove. Any other outcome is a bare
/// ticket as before. The record format is in `gusset.h`. Go always sets it; a
/// C host that only understands 8-byte tickets leaves it clear and is
/// unaffected.
pub const GUSSET_FLAG_INLINE_COMPLETION: u32 = 1 << 1;

/// Header flag: the caller opened a streaming invocation (`Handle.Stream`) and
/// expects zero or more intermediate chunk frames before the final completion.
///
/// Leaving this bit clear preserves the single-shot `Handle.Call` /
/// `Handle.CallBuffer` contract with zero extra allocations; calling
/// [`JobContext::emit_chunk`] without this bit returns [`StreamError::NotStreaming`].
pub const GUSSET_FLAG_STREAMING: u32 = 1 << 2;

/// Bit offset of the 8-bit W3C Trace Context `trace-flags` field in
/// `CallHeader::flags` (bits 8 through 15).
pub const GUSSET_FLAG_TRACE_FLAGS_SHIFT: u32 = 8;

/// Mask of the 8-bit W3C Trace Context `trace-flags` field in
/// `CallHeader::flags` (bits 8 through 15; bit 8 is the W3C `sampled` bit).
pub const GUSSET_FLAG_TRACE_FLAGS_MASK: u32 = 255 << GUSSET_FLAG_TRACE_FLAGS_SHIFT;

/// Mask of every `flags` bit this ABI version understands.
///
/// A submission carrying an unknown bit is rejected rather than silently ignored,
/// so a newer caller cannot believe a flag took effect against an older library.
pub const GUSSET_FLAGS_KNOWN: u32 = GUSSET_FLAG_DIAGNOSTIC_ENGINE
    | GUSSET_FLAG_INLINE_COMPLETION
    | GUSSET_FLAG_STREAMING
    | GUSSET_FLAG_TRACE_FLAGS_MASK;

/// Cancellation or timeout reason.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CancelReason {
    /// Explicit cancellation requested by caller.
    Explicit,
    /// Deadline exceeded relative to submit instant.
    DeadlineExceeded,
}

/// The canonical message for a cancelled job: `cancelled: Explicit` or
/// `cancelled: DeadlineExceeded`.
///
/// Go maps exactly these strings to `context.Canceled` and
/// `context.DeadlineExceeded`. An engine that stops on a failed
/// [`JobContext::check`] can return `ctx.check()?` (through the `String`
/// conversion below) and get them for free; the runtime also reports any engine
/// error returned after a failed check as the cancel itself, so wording of the
/// engine's own is never what decides how Go classifies it.
impl std::fmt::Display for CancelReason {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let reason = match self {
            CancelReason::Explicit => "Explicit",
            CancelReason::DeadlineExceeded => "DeadlineExceeded",
        };
        write!(f, "cancelled: {}", reason)
    }
}

impl From<CancelReason> for String {
    fn from(reason: CancelReason) -> Self {
        reason.to_string()
    }
}

/// Error returned by [`JobContext::emit_chunk`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StreamError {
    /// The submission did not set [`GUSSET_FLAG_STREAMING`].
    NotStreaming,
    /// The job was cancelled or exceeded its deadline while emitting or waiting
    /// for backpressure credit.
    Cancelled(CancelReason),
    /// The handle was closed while emitting.
    Closed,
    /// The chunk payload violated runtime bounds (e.g. exceeded `MAX_BUFFER_BYTES`).
    InvalidArgument(String),
    /// Internal runtime or transport error.
    Transport(String),
}

impl std::fmt::Display for StreamError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            StreamError::NotStreaming => {
                write!(
                    f,
                    "stream error: call was not submitted with GUSSET_FLAG_STREAMING"
                )
            }
            StreamError::Cancelled(reason) => write!(f, "{}", reason),
            StreamError::Closed => write!(f, "stream error: handle is closed"),
            StreamError::InvalidArgument(msg) => write!(f, "stream error: {}", msg),
            StreamError::Transport(msg) => write!(f, "stream error: {}", msg),
        }
    }
}

impl std::error::Error for StreamError {}

impl From<StreamError> for String {
    fn from(err: StreamError) -> Self {
        err.to_string()
    }
}

/// Error returned by [`JobContext::host_call`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HostCallError {
    /// The job was cancelled or exceeded its deadline while waiting for Go to resume.
    Cancelled(CancelReason),
    /// The handle was closed while waiting for Go to resume.
    Closed,
    /// The Go host handler returned an error (or panicked and was recovered by Go).
    HostError(String),
    /// The payload violated runtime bounds (e.g. exceeded `MAX_BUFFER_BYTES`).
    InvalidArgument(String),
    /// No active runtime handle is attached to this `JobContext`.
    Unavailable(String),
}

impl std::fmt::Display for HostCallError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            HostCallError::Cancelled(reason) => write!(f, "{}", reason),
            HostCallError::Closed => write!(f, "host call error: handle is closed"),
            HostCallError::HostError(msg) => write!(f, "host call error: {}", msg),
            HostCallError::InvalidArgument(msg) => write!(f, "host call error: {}", msg),
            HostCallError::Unavailable(msg) => write!(f, "host call error: {}", msg),
        }
    }
}

impl std::error::Error for HostCallError {}

impl From<HostCallError> for String {
    fn from(err: HostCallError) -> Self {
        err.to_string()
    }
}

#[derive(Clone)]
struct RuntimeRef(Weak<crate::pool::Handle>);

impl std::fmt::Debug for RuntimeRef {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("RuntimeRef").finish()
    }
}

/// Context for a job executing in the worker pool.
#[derive(Debug, Clone)]
pub struct JobContext {
    header: CallHeader,
    submit_instant: Instant,
    deadline: Option<Instant>,
    cancel_flag: Arc<AtomicBool>,
    dequeued_at: Option<Instant>,
    ticket: u64,
    runtime: Option<RuntimeRef>,
    continuations: Arc<ContinuationStore>,
}

impl JobContext {
    /// Creates a new job context with submit instant and cancel flag.
    pub fn new(header: CallHeader, cancel_flag: Arc<AtomicBool>) -> Self {
        Self::with_continuations(header, cancel_flag, Arc::new(ContinuationStore::default()))
    }

    /// Creates a new job context bound to a handle-scoped [`ContinuationStore`].
    pub fn with_continuations(
        header: CallHeader,
        cancel_flag: Arc<AtomicBool>,
        continuations: Arc<ContinuationStore>,
    ) -> Self {
        let submit_instant = Instant::now();
        let deadline = resolve_deadline(submit_instant, header.timeout_ns);
        Self {
            header,
            submit_instant,
            deadline,
            cancel_flag,
            dequeued_at: None,
            ticket: 0,
            runtime: None,
            continuations,
        }
    }

    /// Returns the handle-scoped continuation store for yield-resume turns.
    pub fn continuations(&self) -> &ContinuationStore {
        &self.continuations
    }

    /// Attaches the executing ticket and handle reference so `emit_chunk` and
    /// `host_call` can publish frames and park on per-ticket condvars without
    /// allocating on the single-shot submit path.
    pub(crate) fn attach_runtime(&mut self, ticket: u64, handle: Weak<crate::pool::Handle>) {
        self.ticket = ticket;
        self.runtime = Some(RuntimeRef(handle));
    }

    /// Returns whether this job was submitted with [`GUSSET_FLAG_STREAMING`].
    pub fn is_streaming(&self) -> bool {
        self.header.flags & GUSSET_FLAG_STREAMING != 0
    }

    /// Returns the remaining time until this job's deadline, if any.
    pub(crate) fn remaining_deadline(&self) -> Option<Duration> {
        self.deadline
            .map(|dl| dl.saturating_duration_since(Instant::now()))
    }

    /// Emits an intermediate chunk frame to the Go consumer on a streaming call.
    ///
    /// Enforces bounded backpressure: if the Go consumer has not drained prior
    /// chunks, this call parks on a per-ticket condvar and wakes promptly on
    /// chunk consumption or cancellation (`ctx.check()`).
    pub fn emit_chunk(&self, data: &[u8]) -> Result<(), StreamError> {
        if !self.is_streaming() {
            return Err(StreamError::NotStreaming);
        }
        self.check().map_err(StreamError::Cancelled)?;
        let Some(ref rt) = self.runtime else {
            return Err(StreamError::Transport(
                "no active runtime attached to JobContext".to_string(),
            ));
        };
        let Some(handle) = rt.0.upgrade() else {
            return Err(StreamError::Closed);
        };
        handle.emit_chunk(self, self.ticket, data)
    }

    /// Invokes a Go host handler mid-job without re-entering Go via a function
    /// pointer (preserving `#cgo nocallback`, R5).
    ///
    /// Publishes a host-call frame onto the completion ring (or pipe fallback),
    /// parks this worker thread on a per-ticket condvar, and wakes when Go
    /// invokes `gusset_resume` or when this job is cancelled / timed out.
    pub fn host_call(&self, host_op: u32, payload: &[u8]) -> Result<Vec<u8>, HostCallError> {
        self.check().map_err(HostCallError::Cancelled)?;
        let Some(ref rt) = self.runtime else {
            return Err(HostCallError::Unavailable(
                "no active runtime attached to JobContext".to_string(),
            ));
        };
        let Some(handle) = rt.0.upgrade() else {
            return Err(HostCallError::Closed);
        };
        handle.host_call(self, self.ticket, host_op, payload)
    }

    /// Returns a reference to the call header.
    pub fn header(&self) -> &CallHeader {
        &self.header
    }

    /// Returns the engine dispatch opcode passed in CallHeader.reserved (R9).
    pub fn opcode(&self) -> u32 {
        self.header.reserved
    }

    /// Returns the 16-byte W3C/OpenTelemetry trace ID from the call header.
    pub fn trace_id(&self) -> [u8; 16] {
        self.header.trace_id
    }

    /// Returns the 8-byte W3C/OpenTelemetry span ID from the call header.
    pub fn span_id(&self) -> [u8; 8] {
        self.header.span_id
    }

    /// Returns the 8-bit W3C Trace Context `trace-flags` byte packed into
    /// `CallHeader::flags` bits 8 through 15.
    pub fn trace_flags(&self) -> u8 {
        ((self.header.flags & GUSSET_FLAG_TRACE_FLAGS_MASK) >> GUSSET_FLAG_TRACE_FLAGS_SHIFT) as u8
    }

    /// Returns whether the W3C Trace Context `sampled` flag (bit 0, `0x01`) is set.
    pub fn is_sampled(&self) -> bool {
        (self.trace_flags() & 0x01) != 0
    }

    /// Marks the instant when this job was dequeued by a worker thread.
    pub fn mark_dequeued(&mut self) {
        self.dequeued_at = Some(Instant::now());
    }

    /// Time spent waiting in the worker queue before execution began.
    pub fn queue_delay(&self) -> Option<Duration> {
        self.dequeued_at
            .map(|d| d.saturating_duration_since(self.submit_instant))
    }

    /// Time elapsed since the job was submitted, read now.
    ///
    /// An engine calls this while it runs, so it always measures up to the
    /// present: the job is not finished while anyone can still read it.
    pub fn total_duration(&self) -> Duration {
        Instant::now().saturating_duration_since(self.submit_instant)
    }

    /// Checks whether the job has been cancelled or exceeded its deadline (R9).
    pub fn check(&self) -> Result<(), CancelReason> {
        if self.cancel_flag.load(Ordering::Acquire) {
            return Err(CancelReason::Explicit);
        }
        if let Some(dl) = self.deadline {
            if Instant::now() >= dl {
                return Err(CancelReason::DeadlineExceeded);
            }
        }
        Ok(())
    }

    /// Returns the submission instant.
    pub fn submit_instant(&self) -> Instant {
        self.submit_instant
    }
}

/// Turns a relative `timeout_ns` into a Rust `Instant` deadline.
///
/// A non-zero timeout must never become "no deadline": `Instant::checked_add`
/// returns `None` when the duration cannot be represented, and treating that as
/// `None` would make the timeout mean "run forever". Overflow expires
/// immediately by using the submit instant. On Linux and macOS a `u64` of
/// nanoseconds (about 584 years) does fit, so there `u64::MAX` is a far-future
/// deadline; the fallback covers clocks where it does not.
fn resolve_deadline(submit_instant: Instant, timeout_ns: u64) -> Option<Instant> {
    if timeout_ns == 0 {
        None
    } else {
        Some(
            submit_instant
                .checked_add(Duration::from_nanos(timeout_ns))
                .unwrap_or(submit_instant),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicBool;

    /// What an engine reads mid-job: time since submit, growing while it runs.
    /// It used to prefer a finish instant that was only ever set after the
    /// engine had returned, so no reader could see that branch.
    #[test]
    fn total_duration_measures_up_to_now_while_the_job_runs() {
        let ctx = JobContext::new(CallHeader::default(), Arc::new(AtomicBool::new(false)));
        let first = ctx.total_duration();
        std::thread::sleep(Duration::from_millis(2));
        let second = ctx.total_duration();
        assert!(
            second >= first + Duration::from_millis(2),
            "total_duration stopped advancing: {first:?} then {second:?}"
        );
    }

    /// Miri runs these: they are pure, allocation-light, and free of FFI and
    /// threads. The nightly Miri job used to invoke `cargo miri test -p gusset
    /// --lib alloc header`, but the library carried no unit tests at all, so it
    /// reported success having checked nothing.
    #[test]
    fn header_layout_is_the_documented_40_bytes() {
        assert_eq!(core::mem::size_of::<CallHeader>(), 40);
        assert_eq!(core::mem::align_of::<CallHeader>(), 8);
        // `reserved` is the opcode, and a default header is still all zeros so an
        // unset field never reads as a set flag on the other side.
        let h = CallHeader::default();
        assert_eq!(h.flags, 0);
        assert_eq!(h.reserved, 0);
        assert_eq!(h.timeout_ns, 0);
        assert_eq!(h.trace_id, [0u8; 16]);
        assert_eq!(h.span_id, [0u8; 8]);
    }

    /// A C host reads `gusset.h`, not the Rust docs. Both sentences are the
    /// contract: `reserved` is the opcode (the name stays; it is ABI), and a
    /// flag bit this library does not know is refused rather than ignored.
    #[test]
    fn callheader_comment_names_the_opcode_and_refuses_unknown_flags() {
        let path =
            std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../internal/ffi/gusset.h");
        let src = match std::fs::read_to_string(&path) {
            Ok(s) => s,
            Err(e) => panic!("cannot read {}: {e}", path.display()),
        };
        for sentence in [
            "The field is named `reserved` but it is the engine dispatch opcode (0 = global handler).",
            "Unknown flag bits are refused.",
        ] {
            assert!(
                src.contains(sentence),
                "gusset.h lost the CallHeader sentence {sentence:?}"
            );
        }
    }

    /// A C host that leaves `GUSSET_FLAG_INLINE_COMPLETION` clear takes every
    /// result through `gusset_take`, and a result of 4 KiB or less arrives in a
    /// registry buffer without `GUSSET_TAKE_OWNED_FLAG`. The header is all it
    /// reads, so the free rule, the empty-result encoding and the pointer's
    /// lifetime must be in it.
    #[test]
    fn gusset_take_comment_states_the_ownership_contract() {
        let path =
            std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../internal/ffi/gusset.h");
        let src = match std::fs::read_to_string(&path) {
            Ok(s) => s,
            Err(e) => panic!("cannot read {}: {e}", path.display()),
        };
        for sentence in [
            "Every nonzero out_buf_id, flagged or not, is released with gusset_buf_free(id & ~GUSSET_TAKE_OWNED_FLAG).",
            "An out_buf_id of 0 with a NULL out_ptr means an empty result.",
            "The out_ptr stays valid until that free.",
        ] {
            assert!(
                src.contains(sentence),
                "gusset.h lost the gusset_take sentence {sentence:?}"
            );
        }
    }

    #[test]
    fn known_flags_are_exactly_the_documented_bits() {
        assert_eq!(GUSSET_FLAG_DIAGNOSTIC_ENGINE, 1);
        assert_eq!(GUSSET_FLAG_INLINE_COMPLETION, 2);
        assert_eq!(GUSSET_FLAG_STREAMING, 4);
        assert_eq!(GUSSET_FLAG_TRACE_FLAGS_SHIFT, 8);
        assert_eq!(GUSSET_FLAG_TRACE_FLAGS_MASK, 255 << 8);
        assert_eq!(
            GUSSET_FLAGS_KNOWN,
            GUSSET_FLAG_DIAGNOSTIC_ENGINE
                | GUSSET_FLAG_INLINE_COMPLETION
                | GUSSET_FLAG_STREAMING
                | GUSSET_FLAG_TRACE_FLAGS_MASK
        );
        // Anything outside the known mask must be detectable as unknown:
        // bits 3..=7 and bits 16..=31.
        for bit in (3..=7).chain(16..=31) {
            assert_ne!(
                (1u32 << bit) & !GUSSET_FLAGS_KNOWN,
                0,
                "bit {bit} must be outside GUSSET_FLAGS_KNOWN"
            );
        }
    }

    #[test]
    fn job_context_trace_accessors_round_trip() {
        let trace_id = [
            0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54,
            0x32, 0x10,
        ];
        let span_id = [0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88];

        for flags_byte in [0x00u8, 0x01, 0x02, 0x03, 0xfe, 0xff] {
            let header = CallHeader {
                trace_id,
                span_id,
                flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE
                    | GUSSET_FLAG_INLINE_COMPLETION
                    | (u32::from(flags_byte) << GUSSET_FLAG_TRACE_FLAGS_SHIFT),
                ..Default::default()
            };
            let ctx = JobContext::new(header, Arc::new(AtomicBool::new(false)));
            assert_eq!(ctx.trace_id(), trace_id);
            assert_eq!(ctx.span_id(), span_id);
            assert_eq!(ctx.trace_flags(), flags_byte);
            assert_eq!(ctx.is_sampled(), flags_byte & 0x01 != 0);
        }
    }

    #[test]
    fn zero_timeout_means_no_deadline() {
        let ctx = JobContext::new(CallHeader::default(), Arc::new(AtomicBool::new(false)));
        assert_eq!(ctx.check(), Ok(()));
        assert!(ctx.header().timeout_ns == 0);
    }

    #[test]
    fn expired_relative_timeout_reports_deadline_exceeded() {
        let header = CallHeader {
            timeout_ns: 1, // one nanosecond: expired by the time it is checked
            ..Default::default()
        };
        let ctx = JobContext::new(header, Arc::new(AtomicBool::new(false)));
        // Burn a little real time without sleeping, so this stays fast under Miri.
        for _ in 0..1000 {
            core::hint::black_box(());
        }
        assert_eq!(ctx.check(), Err(CancelReason::DeadlineExceeded));
    }

    #[test]
    fn cancel_flag_outranks_an_unexpired_deadline() {
        let flag = Arc::new(AtomicBool::new(false));
        let header = CallHeader {
            timeout_ns: 60_000_000_000, // 60s: nowhere near expiry
            ..Default::default()
        };
        let ctx = JobContext::new(header, Arc::clone(&flag));
        assert_eq!(ctx.check(), Ok(()));

        flag.store(true, Ordering::Release);
        assert_eq!(
            ctx.check(),
            Err(CancelReason::Explicit),
            "an explicit cancel must be reported as Explicit, not as a timeout"
        );
    }

    #[test]
    fn nonzero_timeout_always_installs_a_deadline() {
        // `Instant::checked_add` returning None used to be stored as "no
        // deadline", so a timeout the clock cannot represent ran forever.
        assert!(
            resolve_deadline(Instant::now(), 0).is_none(),
            "timeout_ns == 0 is the documented no-deadline encoding"
        );
        assert!(
            resolve_deadline(Instant::now(), 1).is_some(),
            "a one-nanosecond timeout must still be a deadline"
        );
        assert!(
            resolve_deadline(Instant::now(), u64::MAX).is_some(),
            "an unrepresentable timeout must expire, not disable the deadline"
        );

        let header = CallHeader {
            timeout_ns: u64::MAX,
            ..Default::default()
        };
        let ctx = JobContext::new(header, Arc::new(AtomicBool::new(false)));
        assert!(
            ctx.deadline.is_some(),
            "JobContext must not drop a non-zero timeout_ns on Instant overflow"
        );
    }
}
