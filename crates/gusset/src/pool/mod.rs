//! Worker pool and Handle lifecycle with bounded concurrency and signal protection (I4, I5).

// The types every part of the pool shares live here: `Handle`, the work unit
// and its results, and the id space. Each concern is a private child module
// adding its own `impl Handle` block, so all of them see the handle's private
// fields: `worker` (threads and the engine firewall), `completion` (records to
// the reader), `buffers` (the buffer registry), `engine` and `diagnostic`
// (dispatch), and `lifecycle` (shutdown and close). Their public items are
// re-exported below, so every `gusset::pool::` path is the one it always was.

mod buffers;
mod completion;
mod diagnostic;
mod engine;
mod lifecycle;
pub mod queue;
pub mod ring;
pub(crate) mod sync;
pub mod sys;
mod worker;

pub use completion::{
    INLINE_CANCEL_DEADLINE, INLINE_CANCEL_EXPLICIT, INLINE_CANCEL_SHUTDOWN, INLINE_ERROR_FLAG,
    INLINE_RECORD_FLAG, INLINE_RECORD_MAX, INLINE_RESULT_MAX, RING_RECORD_MAX,
};
pub use diagnostic::{DIAG_MODE_ALLOCATED, DIAG_MODE_TYPED_ERROR, diagnostic_dispatch};
pub use engine::{
    EngineFn, clear_engine_handlers, default_dispatch, has_engine_handler, register_engine,
    register_typed_engine, set_engine_handler, set_typed_engine_handler,
};
pub use lifecycle::{begin_shutdown, is_shutting_down, rearm, shutdown, total_in_flight};
pub use worker::WORKER_STACK_SIZE;

use crate::continuation::ContinuationStore;
use crate::ffi::guard::{drop_panic_payload, install_panic_hook};
use crate::header::{CallHeader, CancelReason, GUSSET_FLAGS_KNOWN, JobContext};
use buffers::BufferSlot;
use completion::size_completion_pipe;
use lifecycle::LIVE_HANDLES;
use queue::{JobQueue, PushError, QueueSender};
use std::collections::HashMap;
use std::hash::{BuildHasherDefault, Hasher};
use std::sync::atomic::{AtomicBool, AtomicI32, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, Weak};
use std::thread;
use sys::RawBuffer;

/// Why a pool call refused, classified for the C ABI's status code.
///
/// The public methods return `Err(String)` and keep doing so. The
/// `*_classified` forms the exports call say which refusals are the caller's
/// argument (the pool size, the completion descriptor, unknown flag bits, a
/// buffer length): those cross the boundary as `FFI_BAD_ARG`, so a C host can
/// tell "you called me wrong" from "the engine or the runtime failed"
/// (`DECISIONS.md` 2026-10-24).
#[derive(Debug)]
pub(crate) enum PoolError {
    /// A caller-supplied argument was refused: `FFI_BAD_ARG`.
    BadArg(String),
    /// The runtime is shutting down: `FFI_ERR` with `FFI_KIND_SHUTDOWN`.
    ShuttingDown(String),
    /// Anything else, including a state refusal (poisoned, closed) and an
    /// unknown buffer id: `FFI_ERR` with `FFI_KIND_ENGINE`.
    Failed(String),
}

impl From<String> for PoolError {
    fn from(msg: String) -> Self {
        Self::Failed(msg)
    }
}

impl PoolError {
    /// The message alone, which is all the `String`-returning forms report.
    fn into_message(self) -> String {
        match self {
            Self::BadArg(msg) | Self::ShuttingDown(msg) | Self::Failed(msg) => msg,
        }
    }
}

/// Hasher for ids Gusset assigns itself (tickets, buffer ids, opcodes).
///
/// std's default SipHash-1-3 exists to resist HashDoS, and it cost ~470
/// instructions of a ~3,900-instruction round trip (callgrind) across the
/// results/cancel-flag inserts, lookups and removes each call makes. The keys
/// here are not attacker-chosen: tickets and buffer ids come from Rust's own
/// counters, and Go can only look them up. A Fibonacci multiply spreads
/// sequential ids across hashbrown's high control bits and low bucket bits.
#[derive(Default, Clone, Copy)]
pub(crate) struct IdHasher(u64);

impl Hasher for IdHasher {
    #[inline]
    fn finish(&self) -> u64 {
        self.0
    }
    #[inline]
    fn write(&mut self, bytes: &[u8]) {
        // Not used by u64/u32 keys; a correct fallback for anything else.
        for &b in bytes {
            self.0 = (self.0.rotate_left(8) ^ b as u64).wrapping_mul(0x9E37_79B9_7F4A_7C15);
        }
    }
    #[inline]
    fn write_u64(&mut self, n: u64) {
        self.0 = n.wrapping_mul(0x9E37_79B9_7F4A_7C15);
    }
    #[inline]
    fn write_u32(&mut self, n: u32) {
        self.write_u64(n as u64);
    }
}

/// A map keyed by a Gusset-assigned id.
pub(crate) type IdMap<K, V> = HashMap<K, V, BuildHasherDefault<IdHasher>>;

/// Largest input carried inside the work unit itself, with no heap allocation.
///
/// Request/response payloads are usually tiny (an opcode, a key, a few
/// fields); each used to cost a `to_vec` malloc on submit and a free on the
/// worker, ~600 instructions of allocator work per call with the result's.
const SMALL_INPUT: usize = 56;

/// Task payload for work units (R16 zero-copy guarantee).
enum TaskPayload {
    /// Up to SMALL_INPUT bytes, copied into the unit: no allocation.
    Small { len: u8, bytes: [u8; SMALL_INPUT] },
    /// Inlined payload for small inputs (<= 4 KiB).
    Inline(Vec<u8>),
    /// Reference-counted shared buffer for large inputs (> 4 KiB).
    Shared(Arc<RawBuffer>),
}

/// Work unit sent to worker threads.
struct WorkUnit {
    ticket: u64,
    ctx: JobContext,
    payload: TaskPayload,
    /// Buffer id this unit's input came from, or 0 for an inline payload.
    ///
    /// Carried so the worker can refuse an engine that returns its own input as
    /// its output. `TaskPayload::Shared` holds an `Arc`, not the id, and the id
    /// is what Go frees.
    input_buffer_id: u64,
}

/// Output produced by an engine execution.
///
/// `#[non_exhaustive]` so a new variant is not a breaking change for an
/// adopter's exhaustive `match`. (`Allocated` was once compiler-dependent; it is
/// unconditional since the 1.100 floor, and the attribute stays as public API.)
#[derive(Debug, Clone)]
#[non_exhaustive]
pub enum JobOutput {
    /// Standard vector of output bytes.
    Bytes(Vec<u8>),
    /// Pre-allocated or engine-allocated Rust buffer ID for zero-copy egress (R16).
    Buffer(u64),
    /// Output built directly in buffer memory (stable `Allocator`, Rust 1.100).
    ///
    /// Adopted as the result buffer without a copy: the bytes Go reads are the
    /// ones the engine wrote. See [`crate::alloc::BufferAlloc`].
    Allocated(Vec<u8, crate::alloc::BufferAlloc>),
}

impl From<Vec<u8, crate::alloc::BufferAlloc>> for JobOutput {
    fn from(v: Vec<u8, crate::alloc::BufferAlloc>) -> Self {
        JobOutput::Allocated(v)
    }
}

impl From<Vec<u8>> for JobOutput {
    fn from(v: Vec<u8>) -> Self {
        JobOutput::Bytes(v)
    }
}

impl From<u64> for JobOutput {
    fn from(buf_id: u64) -> Self {
        JobOutput::Buffer(buf_id)
    }
}

/// Domain error returned by an engine handler.
///
/// Carries a caller-defined `domain_code` (`u32`, `0` for untyped `String`
/// errors) and a UTF-8 `message`. Both reach the caller in `FfiStatus`, whose
/// code is `FFI_ERR` whatever the `domain_code`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct JobError {
    /// Caller-defined domain error code (`0` for untyped errors).
    pub domain_code: u32,
    /// UTF-8 error message (may be empty for code-only errors).
    pub message: String,
}

impl JobError {
    /// Constructs a `JobError` with a domain code and message.
    pub fn new(domain_code: u32, message: impl Into<String>) -> Self {
        Self {
            domain_code,
            message: message.into(),
        }
    }

    /// Constructs a code-only `JobError` with an empty message.
    pub fn code(domain_code: u32) -> Self {
        Self {
            domain_code,
            message: String::new(),
        }
    }
}

impl std::fmt::Display for JobError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.message.is_empty() {
            write!(f, "domain error {}", self.domain_code)
        } else if self.domain_code == 0 {
            write!(f, "{}", self.message)
        } else {
            write!(f, "[{}] {}", self.domain_code, self.message)
        }
    }
}

impl std::error::Error for JobError {}

impl From<String> for JobError {
    fn from(message: String) -> Self {
        Self {
            domain_code: 0,
            message,
        }
    }
}

impl From<&str> for JobError {
    fn from(message: &str) -> Self {
        Self::from(message.to_string())
    }
}

impl From<CancelReason> for JobError {
    fn from(reason: CancelReason) -> Self {
        Self::from(String::from(reason))
    }
}

/// Result of job execution.
#[derive(Debug)]
pub enum JobResult {
    /// Succeeded with output bytes.
    Ok(Vec<u8>),
    /// Succeeded with a Rust-owned buffer id (zero-copy egress, R16).
    Buffer(u64),
    /// Returned error.
    Err(JobError),
    /// Panic caught by firewall with source location.
    Panic {
        /// Panic message string.
        msg: String,
        /// Source file path where panic occurred.
        file: Option<&'static str>,
        /// Source line number where panic occurred.
        line: u32,
    },
    /// Job cancelled or timed out.
    Cancelled(CancelReason),
}

/// Completed result stored until `take`, paired with per-ticket take options.
pub(crate) struct StoredResult {
    pub(crate) result: JobResult,
    pub(crate) take_copy_out: bool,
}

/// Locks one of this module's mutexes, recovering from poisoning.
///
/// Every mutex here guards a plain collection, so a panic while one is held leaves
/// the collection structurally valid. *Skipping* the guarded operation does not:
/// a dropped result leaves the Go caller waiting on that ticket forever, a skipped
/// `cancel_all` leaves `close` blocked in `join`, and a lost cancel flag disables
/// cancellation without telling anyone. Recovering is strictly safer than treating
/// "could not lock" the same as "done".
fn lock_recover<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

/// Joins a thread, disposing of any panic payload without letting its
/// destructor unwind.
pub(super) fn join_ignoring_panic(handle: thread::JoinHandle<()>) {
    if let Err(payload) = handle.join() {
        drop_panic_payload(payload);
    }
}

/// Represents an active Gusset runtime handle (I4).
pub struct Handle {
    id: u64,
    pool_size: usize,
    /// Completion-pipe write descriptor, or -1 when this handle does not own one.
    ///
    /// Held as an atomic so ownership transfers at a single point: `open` publishes
    /// the descriptor only after the handle is fully constructed, and `close` takes
    /// it back with a swap. A handle that fails to open therefore never closes a
    /// descriptor the caller is still responsible for, and no descriptor is closed
    /// twice — which would otherwise shut an unrelated file that reused the number.
    pipe_write_fd: AtomicI32,
    pipe_write_lock: Mutex<()>,
    poisoned: AtomicBool,
    closed: AtomicBool,
    /// No mutex of its own: `close` closes the queue, whose push refuses a
    /// closed queue under the queue's lock. Wrapping it in one serialized every
    /// submit behind the cancel-flag and queue locks it held, and under
    /// parallel load that was most of the time Rust threads waited on a mutex.
    sender: QueueSender<WorkUnit>,
    results: Mutex<IdMap<u64, StoredResult>>,
    cancel_flags: Mutex<IdMap<u64, Arc<AtomicBool>>>,
    buffers: Mutex<IdMap<u64, BufferSlot>>,
    next_worker_id: AtomicU64,
    workers: Mutex<Vec<thread::JoinHandle<()>>>,
    receiver: sync::Arc<JobQueue<WorkUnit>>,
    self_weak: Mutex<Weak<Handle>>,
    /// Workers that have exited since the last reap. Bumped by a drop guard
    /// in each worker (normal exit or unwind), read by `ensure_workers` so the
    /// common case — every worker alive — costs one atomic load per submit
    /// instead of a mutex, a scan of every JoinHandle and two Vec allocations.
    exited: Arc<AtomicUsize>,
    /// Set while the pool may hold fewer than `pool_size` workers for a reason
    /// `exited` no longer records: a respawn that failed (thread limit) or
    /// unwound partway. The reap consumes `exited` before it spawns, so without
    /// this the fast path in `ensure_workers` saw 0 and never retried; with no
    /// workers left, every later submission queued and never ran (I4).
    respawn_pending: AtomicBool,
    /// Serialises the whole slow path of `ensure_workers`, the wait for new
    /// workers' startup reports included. The `workers` lock is released across
    /// that wait (so `close` never queues behind it), which let a second submit
    /// see a pool that counted a not-yet-confirmed worker as whole, clear
    /// `respawn_pending` after the first found that worker failed, and leave a
    /// pool with no worker and no retry (I4). `close` never takes this lock.
    respawn_lock: Mutex<()>,
    /// Whether the completion pipe holds `pool_size` inline records. If it
    /// could only be sized for bare tickets, inline completions are off and
    /// every caller gets tickets, whatever it asked for.
    inline_ok: bool,
    /// The shared-memory completion ring, once a reader attaches one
    /// (`gusset_handle_ring`). Until then, and for any host that never does,
    /// completions go through the pipe.
    ring: std::sync::OnceLock<Arc<ring::Ring>>,
    /// Handle-scoped table of suspended yield-resume continuations.
    /// Cleared deterministically on handle poison or close.
    continuations: Arc<ContinuationStore>,
}

/// Default worker count when the caller passes 0.
pub const DEFAULT_POOL_SIZE: usize = 4;

/// R16 copy ceiling: inputs this size and under are memcpy'd during submit.
/// Larger inputs must arrive as a Rust-owned Buffer. Copying a megabyte on the
/// cgo thread is the long call the submit-and-return contract forbids.
pub const MAX_INLINE_INPUT: usize = 4096;

/// Re-export of the per-buffer ceiling enforced at allocation (R16).
pub const MAX_BUFFER_BYTES: usize = sys::MAX_BUFFER_BYTES;

/// Hard ceiling on workers per handle.
///
/// Each worker is a real OS thread with an 8 MiB stack, so an unbounded pool size
/// is an unbounded thread and address-space request driven straight from a caller
/// argument. It also bounds the number of completion tickets that can be in flight
/// behind the completion pipe, which is what keeps `write_completion` from ever facing
/// a full pipe under the documented bounded-concurrency contract (I4, R11).
pub const MAX_POOL_SIZE: usize = 1024;

/// High-bit flag ORed into `pool_size` on `Handle::open` / `gusset_handle_open`
/// to disable the Rust worker pool's spin-before-park polling loop (`SpinLowCPU`).
pub const OPEN_FLAG_NO_SPIN: u32 = 1 << 31;

/// Tickets and buffer ids occupy the low 62 bits and start at 1. Bit 63 marks an
/// inline result or an owned buffer; bit 62 of a record's ticket word is reserved
/// for an inline error.
///
/// Zero means "no buffer" on the submit header. Both bit 63
/// (`TAKE_OWNED_FLAG` / `INLINE_RECORD_FLAG`) and bit 62 (an inline error)
/// are reserved as wire flags, so ids stay strictly below `1 << 62` (~146,000
/// years at a million submissions a second). A counter that wraps, or that
/// advances while refusing, later reissues an id that is still live.
const ID_CEILING: u64 = 1 << 62;

/// Set on `gusset_take`'s buffer id when that id is the result's own buffer,
/// which the caller frees once consumed (`GUSSET_TAKE_OWNED_FLAG`). Every id is
/// below `ID_CEILING`, so the flag never collides.
pub const TAKE_OWNED_FLAG: u64 = 1 << 63;

/// Ticket counter shared by every handle in the process.
///
/// Per-handle counters all started at 1, so two handles issued the same ticket
/// numbers. Go keys its bookkeeping by ticket per handle, and `Wait` on handle
/// B with a ticket from handle A found B's own ticket of that number: B's
/// result went to A's caller with a nil error, and B's real waiter then got
/// `ErrUnknownTicket`. Unique tickets make a foreign ticket unknown everywhere
/// but its own handle, which is what `ErrUnknownTicket` promises. 2^62 tickets
/// is ~146,000 years at a million submissions a second.
static NEXT_TICKET: AtomicU64 = AtomicU64::new(1);

/// Handle-id counter shared by every handle in the process for structured log attribution.
static NEXT_HANDLE_ID: AtomicU64 = AtomicU64::new(1);

/// Buffer-id counter shared by every handle in the process.
///
/// The engine registry is process-global, so a Rust host's engine can hold a
/// buffer id minted by handle A and return it while running on handle B. With
/// per-handle counters B usually had a buffer of that number too: B claimed
/// its own buffer as the output, B's caller received B's bytes with no error,
/// and A's buffer was never handed back. Unique ids make a foreign id unknown
/// on every handle but the one that minted it, so `claim_output` refuses it.
static NEXT_BUFFER_ID: AtomicU64 = AtomicU64::new(1);

/// Reserves the next id, or refuses without advancing once the space is exhausted.
fn reserve_id(counter: &AtomicU64) -> Result<u64, String> {
    loop {
        let cur = counter.load(Ordering::Relaxed);
        if cur == 0 || cur >= ID_CEILING {
            return Err(
                "id space exhausted; refusing to wrap onto a live ticket or buffer".to_string(),
            );
        }
        match counter.compare_exchange_weak(cur, cur + 1, Ordering::Relaxed, Ordering::Relaxed) {
            Ok(_) => return Ok(cur),
            Err(_) => continue,
        }
    }
}

#[cfg(kani)]
mod kani_proofs {
    use super::*;

    #[kani::proof]
    #[kani::unwind(3)]
    fn verify_reserve_id_ceiling() {
        let initial: u64 = kani::any();
        let counter = AtomicU64::new(initial);
        let res = reserve_id(&counter);

        if initial == 0 || initial >= ID_CEILING {
            assert!(res.is_err());
            assert_eq!(counter.load(Ordering::Relaxed), initial);
        } else {
            let Ok(id) = res else {
                panic!("valid id below ceiling must succeed");
            };
            assert_eq!(id, initial);
            assert!(id >= 1 && id < ID_CEILING);
            assert_eq!(id & TAKE_OWNED_FLAG, 0);
            assert_eq!(id & INLINE_RECORD_FLAG, 0);
            assert_eq!(counter.load(Ordering::Relaxed), initial + 1);
        }
    }
}

impl Handle {
    /// Opens a new handle with a dedicated worker pool of pool_size threads.
    ///
    /// Returns `Err` for a pool size above [`MAX_POOL_SIZE`] rather than attempting
    /// the spawn: refusing loudly beats discovering the ceiling as a partial spawn
    /// failure halfway through creating thousands of threads.
    ///
    /// `pipe_write_fd` stays the caller's until `open` succeeds. A refusal closes
    /// nothing and leaves its status flags as they were, with one exception on
    /// Darwin: if `F_SETNOSIGPIPE` fails and the `F_SETFL` that restores the
    /// saved flags fails too, `O_NONBLOCK` stays set, and the error names both
    /// failures (`sys::set_nonblocking`). On success Gusset owns it and has made
    /// it non-blocking (and NOSIGPIPE on Darwin).
    pub fn open(pool_size: u32, pipe_write_fd: i32) -> Result<Arc<Self>, String> {
        Self::open_classified(pool_size, pipe_write_fd).map_err(PoolError::into_message)
    }

    /// [`Handle::open`] with the refusal classified: a pool size over the
    /// ceiling, a negative descriptor and a descriptor that is not the write
    /// end of a pipe are [`PoolError::BadArg`].
    pub(crate) fn open_classified(
        pool_size: u32,
        pipe_write_fd: i32,
    ) -> Result<Arc<Self>, PoolError> {
        install_panic_hook();

        let no_spin = (pool_size & OPEN_FLAG_NO_SPIN) != 0;
        let raw_pool_size = pool_size & !OPEN_FLAG_NO_SPIN;
        let pool_size = if raw_pool_size == 0 {
            DEFAULT_POOL_SIZE
        } else {
            raw_pool_size as usize
        };

        // Every argument is checked before anything changes. The descriptor is
        // the caller's until the pool is up, so a refusal must leave it exactly
        // as it was handed in: set_nonblocking used to run first, and an open
        // refused for its pool size still left the caller's pipe O_NONBLOCK
        // (and NOSIGPIPE on Darwin).
        if pipe_write_fd < 0 {
            return Err(PoolError::BadArg(
                "pipe_write_fd must be non-negative".to_string(),
            ));
        }
        if pool_size > MAX_POOL_SIZE {
            return Err(PoolError::BadArg(format!(
                "pool_size {} exceeds maximum {} (each worker is an OS thread with an 8 MiB stack)",
                pool_size, MAX_POOL_SIZE
            )));
        }
        sys::check_pipe_write_end(pipe_write_fd).map_err(|e| {
            PoolError::BadArg(format!(
                "pipe write fd {} is not the write end of an open pipe: {}",
                pipe_write_fd, e
            ))
        })?;
        // I4 keeps unread tickets at or under pool_size, which is only a
        // "the pipe never fills" guarantee if the pipe holds that many. Linux
        // shrinks new pipes to one page (512 tickets) once a user passes
        // pipe-user-pages-soft, so a 1024-worker pool could stall its
        // completions for the 10 s write timeout and then drop them. Grow the
        // pipe to fit, or refuse the pool size instead of discovering it later.
        //
        // Inline completion records (up to INLINE_RECORD_MAX bytes each) need
        // room for pool_size of those, in whole pages. When the pipe cannot grow that far, fall back to
        // 8-byte tickets for every result rather than refuse the pool.
        //
        // Growing the pipe is the one change made before the pool is up. It only
        // ever adds capacity, so a later failure leaves the caller a pipe that
        // holds more, never one that behaves differently.
        let inline_ok = size_completion_pipe(
            pool_size,
            sys::page_size(),
            cfg!(target_os = "linux"),
            |bytes| sys::ensure_pipe_capacity(pipe_write_fd, bytes),
        )?;
        #[cfg(test)]
        let inline_ok = inline_ok && !tests::force_ticket_only();

        let (worker_spin, worker_spin_hot) = if no_spin {
            (std::time::Duration::ZERO, std::time::Duration::ZERO)
        } else {
            (queue::WORKER_SPIN, queue::WORKER_SPIN_HOT)
        };
        let (sender, receiver) = JobQueue::with_spin(pool_size * 2, worker_spin, worker_spin_hot);

        let handle = Arc::new(Self {
            id: NEXT_HANDLE_ID.fetch_add(1, Ordering::Relaxed),
            pool_size,
            // Not owned yet: published below, only once the pool is fully up.
            pipe_write_fd: AtomicI32::new(-1),
            pipe_write_lock: Mutex::new(()),
            poisoned: AtomicBool::new(false),
            closed: AtomicBool::new(false),
            sender,
            results: Mutex::new(IdMap::default()),
            cancel_flags: Mutex::new(IdMap::default()),
            buffers: Mutex::new(IdMap::default()),
            next_worker_id: AtomicU64::new(0),
            workers: Mutex::new(Vec::with_capacity(pool_size)),
            receiver,
            self_weak: Mutex::new(Weak::new()),
            exited: Arc::new(AtomicUsize::new(0)),
            respawn_pending: AtomicBool::new(false),
            respawn_lock: Mutex::new(()),
            inline_ok,
            ring: std::sync::OnceLock::new(),
            continuations: Arc::new(ContinuationStore::default()),
        });

        // Store weak self reference for worker threads. If this were skipped the
        // workers could never upgrade, so every result would be computed and then
        // silently discarded.
        *lock_recover(&handle.self_weak) = Arc::downgrade(&handle);

        // Spawn pool worker threads. Workers park in recv() until the first submit,
        // which cannot happen before this function returns, so publishing the
        // descriptor after the spawn cannot race a completion write.
        let pool: &Handle = &handle;
        pool.spawn_workers(pool_size)?;

        // Only now that nothing else can fail does the descriptor change mode.
        // Workers write it only after the store below, so nothing writes it
        // blocking in between. Should this fail, dropping `handle` joins the
        // workers and closes nothing: the descriptor is not published yet.
        sys::set_nonblocking(pipe_write_fd)
            .map_err(|e| format!("failed to set non-blocking on pipe write fd: {}", e))?;

        // Take ownership of the completion pipe only now that opening has
        // succeeded. On any error path above, the descriptor stays the caller's and
        // Drop closes nothing.
        handle.pipe_write_fd.store(pipe_write_fd, Ordering::Release);

        // Register for gusset_shutdown. Registered last so a handle that failed to
        // open never appears, and pruned here so the list cannot grow without bound
        // across many open/close cycles.
        {
            let mut registry = lock_recover(&LIVE_HANDLES);
            registry.retain(|w| w.strong_count() > 0);
            registry.push(Arc::downgrade(&handle));
        }

        Ok(handle)
    }

    /// Work units queued or running on this handle.
    ///
    /// A cancel flag is registered at submit and removed by the worker once the
    /// result is stored, so the flag count is exactly the in-flight count.
    pub fn in_flight(&self) -> usize {
        lock_recover(&self.cancel_flags).len()
    }

    /// Submits a task to the pool (R16 zero-copy for buffers).
    pub fn submit(&self, header: CallHeader, input: &[u8], buffer_id: u64) -> Result<u64, String> {
        self.submit_classified(header, input, buffer_id)
            .map_err(PoolError::into_message)
    }

    /// [`Handle::submit`] with the refusal classified: unknown flag bits are
    /// [`PoolError::BadArg`]. The state refusals still come first, so a call on
    /// a poisoned, closed or shutting-down handle reports that, not its flags.
    pub(crate) fn submit_classified(
        &self,
        header: CallHeader,
        input: &[u8],
        buffer_id: u64,
    ) -> Result<u64, PoolError> {
        if self.poisoned.load(Ordering::Acquire) {
            return Err("handle is poisoned".to_string().into());
        }
        if self.closed.load(Ordering::Acquire) {
            return Err("handle is closed".to_string().into());
        }
        if is_shutting_down() {
            return Err(PoolError::ShuttingDown(
                "gusset runtime is shutting down".to_string(),
            ));
        }

        // Reject unknown flag bits instead of ignoring them, so a caller built
        // against a newer header cannot believe a flag took effect here.
        let unknown = header.flags & !GUSSET_FLAGS_KNOWN;
        if unknown != 0 {
            return Err(PoolError::BadArg(format!(
                "unknown CallHeader flag bits set: {:#010x} (known mask {:#010x})",
                unknown, GUSSET_FLAGS_KNOWN
            )));
        }

        // Auto-respawn replacement workers if any died (I5)
        self.ensure_workers()?;

        // R16: inputs up to 4 KiB copied during submit; larger inputs live in Buffer.
        // Shared buffers are passed as Arc<RawBuffer> without extra byte copy.
        let payload = if buffer_id > 0 {
            let buffers = lock_recover(&self.buffers);
            let rec = buffers
                .get(&buffer_id)
                .ok_or_else(|| format!("buffer id {} not found", buffer_id))?;
            TaskPayload::Shared(Arc::clone(&rec.buf))
        } else if input.len() > MAX_INLINE_INPUT {
            return Err(format!(
                "inline input {} bytes exceeds {}-byte copy limit; use a Buffer",
                input.len(),
                MAX_INLINE_INPUT
            )
            .into());
        } else {
            if input.len() <= SMALL_INPUT {
                let mut bytes = [0u8; SMALL_INPUT];
                bytes[..input.len()].copy_from_slice(input);
                TaskPayload::Small {
                    len: input.len() as u8,
                    bytes,
                }
            } else {
                TaskPayload::Inline(input.to_vec())
            }
        };

        let ticket = reserve_id(&NEXT_TICKET)?;
        let cancel_flag = Arc::new(AtomicBool::new(false));

        let mut ctx = JobContext::with_continuations(
            header,
            Arc::clone(&cancel_flag),
            Arc::clone(&self.continuations),
        );
        ctx.set_ids(self.id, ticket);
        let unit = WorkUnit {
            ticket,
            ctx,
            payload,
            input_buffer_id: buffer_id,
        };

        // The flag goes in before the send, and comes out again if the send is
        // refused, so a failed submit leaves no flag for `in_flight` to count.
        // A queued unit's flag is therefore always registered, and `close`,
        // which closes the queue before `cancel_all`, cancels every unit that
        // made it in. A full queue is a contract break (the Go semaphore is the
        // bound): `try_send` refuses it rather than blocking the cgo thread.
        #[cfg(test)]
        tests::pause_before_cancel_flags_lock();

        {
            let mut flags = lock_recover(&self.cancel_flags);
            // `begin_shutdown` sets `SHUTTING_DOWN` and then calls `cancel_all`
            // under this lock before `shutdown` checks `total_in_flight()`. A
            // submit that passed the entry check before the store, then acquired
            // this lock after `cancel_all` ran, must refuse here instead of
            // inserting a flag and enqueueing work after a clean drain.
            if is_shutting_down() {
                return Err(PoolError::ShuttingDown(
                    "gusset runtime is shutting down".to_string(),
                ));
            }
            flags.insert(ticket, Arc::clone(&cancel_flag));
        }
        if let Err(err) = self.sender.try_send(unit) {
            lock_recover(&self.cancel_flags).remove(&ticket);
            return Err(match err {
                PushError::Full(_) => "submission queue is full".to_string(),
                PushError::Closed(_) => "handle is closed".to_string(),
            }
            .into());
        }

        Ok(ticket)
    }

    /// Moves out the result of a completed job (moves out exactly once).
    pub fn take(&self, ticket: u64) -> Result<JobResult, String> {
        self.take_stored(ticket).map(|stored| stored.result)
    }

    /// Moves out the stored result and its per-ticket take options.
    pub(crate) fn take_stored(&self, ticket: u64) -> Result<StoredResult, String> {
        let mut results = lock_recover(&self.results);
        results
            .remove(&ticket)
            .ok_or_else(|| format!("ticket {} not found or already taken", ticket))
    }

    /// Cancels a specific job by ticket (I3).
    ///
    /// Returns whether a live flag was found. A Rust caller that cancels an
    /// unknown or already-completed ticket learns so instead of being told
    /// nothing; the C export `gusset_cancel` does not pass the answer on.
    pub fn cancel(&self, ticket: u64) -> bool {
        let flags = lock_recover(&self.cancel_flags);
        match flags.get(&ticket) {
            Some(flag) => {
                flag.store(true, Ordering::Release);
                true
            }
            None => false,
        }
    }

    /// Cancels all currently pending jobs (I3).
    ///
    /// Returns how many flags were set. `close` relies on this actually running:
    /// a silently skipped cancel leaves cooperative jobs running while `close`
    /// waits for them in `join`.
    pub fn cancel_all(&self) -> usize {
        let flags = lock_recover(&self.cancel_flags);
        for flag in flags.values() {
            flag.store(true, Ordering::Release);
        }
        flags.len()
    }

    /// Latches the poison flag: a panic was caught on this handle's behalf (I2).
    /// Also closes and clears all handle-scoped continuations so suspended state
    /// never leaks after a panic during any turn.
    pub(crate) fn poison(&self) {
        self.poisoned.store(true, Ordering::Release);
        self.continuations.close_and_clear();
    }

    /// Returns a reference to this handle's continuation store.
    pub fn continuations(&self) -> &ContinuationStore {
        &self.continuations
    }

    /// Checks whether the handle is currently poisoned.
    pub fn is_poisoned(&self) -> bool {
        self.poisoned.load(Ordering::Acquire)
    }

    /// Returns pool size.
    pub fn pool_size(&self) -> usize {
        self.pool_size
    }
}

#[cfg(test)]
// These tests drive pipe(2)/read(2)/write(2) directly, because the descriptor
// ownership they check is only observable at the syscall level. The allow is
// scoped to the test module: `pool` itself stays under the crate-wide
// `deny(unsafe_code)`, with `pool::sys` the only module permitted unsafe.
#[allow(unsafe_code)]
#[cfg_attr(loom, allow(dead_code, unused_imports))]
mod tests;
