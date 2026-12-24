//! Worker threads: running a unit behind its firewall, and respawning (I2, I4, I5).

use super::buffers::materialize_result;
use super::engine::{default_dispatch, lookup_async_dispatch, OpenedStream};
use super::{
    join_ignoring_panic, lock_recover, sys, Handle, JobOutput, JobResult, StreamEntry, TaskPayload,
    WorkKind,
};
use crate::ffi::guard::{extract_panic_payload, take_panic_location};
use crate::header::{CancelReason, JobContext};
use std::future::Future;
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::pin::Pin;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Weak};
use std::task::{Context, Poll};
use std::thread;

/// Explicit worker stack size (R8).
///
/// cgo-created threads inherit the pthread default, which is 128 KiB on musl. Heavy
/// work runs here, not on the caller's g0 stack, so the size is set explicitly
/// rather than inherited.
pub const WORKER_STACK_SIZE: usize = 8 * 1024 * 1024;

/// How long a spawner waits for a new worker to report that its startup
/// protections are in place. Startup is a few syscalls; this only bounds a
/// pathologically starved scheduler, and a timeout proceeds (logged) rather
/// than refusing a pool that is merely slow.
const WORKER_READY_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(10);

/// A spawned worker whose startup report has not been collected yet.
pub(super) struct Startup {
    thread: thread::ThreadId,
    worker_id: u64,
    ready: std::sync::mpsc::Receiver<Result<(), String>>,
}

#[cfg(feature = "tracing")]
fn encode_hex<const N: usize, const M: usize>(bytes: &[u8; N]) -> [u8; M] {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = [0u8; M];
    for (i, &b) in bytes.iter().enumerate() {
        out[2 * i] = HEX[(b >> 4) as usize];
        out[2 * i + 1] = HEX[(b & 0x0f) as usize];
    }
    out
}

/// Converts a successful [`JobOutput`] into a [`JobResult`], enforcing R16
/// buffer-ownership rules (refusing id 0, the input buffer, or any already-claimed
/// buffer).
fn convert_job_output(weak: &Weak<Handle>, output: JobOutput, input_buffer_id: u64) -> JobResult {
    match output {
        JobOutput::Bytes(out) => JobResult::Ok(out),
        // An engine that returns its *input* buffer as its output aliases memory
        // the caller still owns. Go frees a take buffer once it has copied the
        // result out, so the caller's live `*Buffer` would be released underneath
        // it and its `Bytes()` slice left pointing at freed pages — a
        // use-after-free an adopter engine can open by writing the obvious echo.
        // Refusing it turns that into a returned error.
        //
        // Id 0 is refused for the same reason it can never be valid: ids start at
        // 1, so a zero here is an engine returning a default rather than a buffer
        // it allocated.
        JobOutput::Buffer(buf_id) if buf_id == 0 || buf_id == input_buffer_id => {
            JobResult::Err(format!(
                "engine returned buffer id {} as its output: {}; \
                 allocate a new buffer for the result",
                buf_id,
                if buf_id == 0 {
                    "id 0 is never a live buffer"
                } else {
                    "that is the input buffer, which the caller still owns"
                }
            ))
        }
        JobOutput::Allocated(out) => match weak.upgrade() {
            Some(h) => h.adopt_output(out),
            None => JobResult::Err("handle is closed".to_string()),
        },
        JobOutput::Buffer(buf_id) => match weak.upgrade() {
            Some(h) => {
                let live: &Handle = &h;
                match live.claim_output(buf_id) {
                    Ok(()) => JobResult::Buffer(buf_id),
                    Err(e) => JobResult::Err(e),
                }
            }
            None => JobResult::Err("handle is closed".to_string()),
        },
    }
}

/// Maps an engine `Result<JobOutput, String>` to a [`JobResult`], giving
/// runtime cancellation precedence over the engine's own error string (I3).
fn map_engine_outcome(
    weak: &Weak<Handle>,
    ctx: &JobContext,
    outcome: Result<JobOutput, String>,
    input_buffer_id: u64,
) -> JobResult {
    match outcome {
        Ok(output) => convert_job_output(weak, output, input_buffer_id),
        // An engine that stops because `ctx.check()` failed reports it in its
        // own words ("deadline exceeded"), and Go classifies a cancel only by the
        // runtime's exact message. Re-checking here makes the runtime, not the
        // engine's wording, decide: the documented I3 pattern now surfaces as
        // context.DeadlineExceeded / context.Canceled. An unrelated engine error
        // that lands after the deadline is reported as the deadline — the
        // caller's deadline had passed either way, and Go's ctx says the same.
        Err(err) => match ctx.check() {
            Err(reason) => JobResult::Cancelled(reason),
            Ok(()) => JobResult::Err(err),
        },
    }
}

/// Runs one synchronous job unit to a result: early cancellation, the engine
/// call behind its panic firewall, and the refusal of aliased output buffers.
///
/// The worker calls this under a second `catch_unwind`, so the payload it owns
/// is consumed and dropped in here, inside that firewall.
fn execute_sync_job(
    weak: &Weak<Handle>,
    ctx: &JobContext,
    payload: TaskPayload,
    input_buffer_id: u64,
) -> JobResult {
    let slice: &[u8] = match &payload {
        TaskPayload::Small { len, bytes } => &bytes[..*len as usize],
        TaskPayload::Inline(vec) => vec.as_slice(),
        TaskPayload::Shared(buf) => buf.as_slice(),
    };

    // Discard any location a previous, already-handled panic left for this
    // thread. Entries are keyed by thread id only, and a panic propagated with
    // `resume_unwind` (rayon, cross-thread joins) never runs the hook, so the
    // stale entry was reported as this job's panic site.
    let _ = take_panic_location();
    let dispatch_res = catch_unwind(AssertUnwindSafe(|| {
        #[cfg(feature = "tracing")]
        let _span = {
            let trace_id_buf = encode_hex::<16, 32>(&ctx.trace_id());
            let span_id_buf = encode_hex::<8, 16>(&ctx.span_id());
            let trace_id = std::str::from_utf8(&trace_id_buf).unwrap_or("");
            let span_id = std::str::from_utf8(&span_id_buf).unwrap_or("");
            tracing::info_span!(
                "gusset.job",
                opcode = ctx.opcode(),
                trace_id = trace_id,
                span_id = span_id,
                trace_flags = ctx.trace_flags(),
                sampled = ctx.is_sampled(),
            )
            .entered()
        };
        default_dispatch(ctx, slice)
    }));

    match dispatch_res {
        Ok(outcome) => map_engine_outcome(weak, ctx, outcome, input_buffer_id),
        Err(payload) => caught_panic(weak, payload, |msg| msg),
    }
}

/// Releases `in_flight` and `active_cancel` on a [`StreamEntry`] whenever a
/// pull finishes, panics, or is dropped mid-poll.
struct StreamPullGuard {
    weak: Weak<Handle>,
    stream_id: u64,
    entry: Arc<StreamEntry>,
    returned_to_entry: bool,
}

impl StreamPullGuard {
    fn new(weak: Weak<Handle>, stream_id: u64, entry: Arc<StreamEntry>) -> Self {
        Self {
            weak,
            stream_id,
            entry,
            returned_to_entry: false,
        }
    }

    fn finish_keep(&mut self, stream: OpenedStream) {
        if !self.entry.closed.load(Ordering::Acquire) {
            *lock_recover(&self.entry.inner) = Some(stream);
            // Re-check closed after storing so a racing `stream_close` /
            // `drop_all_streams` cannot miss the stream we just returned.
            if self.entry.closed.load(Ordering::Acquire) {
                let _ = self.entry.cancel_and_drop_idle();
            } else {
                self.returned_to_entry = true;
            }
        } else {
            drop(stream);
        }
    }
}

impl Drop for StreamPullGuard {
    fn drop(&mut self) {
        *lock_recover(&self.entry.active_cancel) = None;
        if !self.returned_to_entry {
            self.entry.closed.store(true, Ordering::Release);
            if let Some(h) = self.weak.upgrade() {
                lock_recover(&h.streams).remove(&self.stream_id);
            }
        }
        self.entry.in_flight.store(false, Ordering::Release);
    }
}

/// Decrements `active_async` and wakes `Handle::close` when the last detached
/// async task finishes.
fn finish_async_task(weak: &Weak<Handle>) {
    if let Some(h) = weak.upgrade() {
        let prev = h.active_async.fetch_sub(1, Ordering::AcqRel);
        if prev == 1 {
            let _lock = lock_recover(&h.async_done.0);
            h.async_done.1.notify_all();
        }
    }
}

/// Panic-catching future adapter wrapping every async job and async stream pull
/// spawned onto an external [`crate::pool::AsyncSpawner`].
///
/// Guarantees:
/// - Every `Future::poll` (and `Drop` of the inner future) runs under
///   `catch_unwind`, poisoning the handle and dropping all active streams on
///   panic (I2).
/// - Completion always calls `deliver` and removes the cancel state.
/// - Even if the external runtime drops the future before readiness, the
///   ticket is completed and `active_async` is decremented so `Handle::close`
///   and Go waiters never hang (I4).
struct CatchUnwindFuture {
    inner: Option<Pin<Box<dyn Future<Output = JobResult> + Send + 'static>>>,
    weak: Weak<Handle>,
    ticket: u64,
    wants_inline: bool,
    #[cfg(test)]
    trace: [u8; 16],
    completed: bool,
}

impl CatchUnwindFuture {
    fn new(
        inner: Pin<Box<dyn Future<Output = JobResult> + Send + 'static>>,
        weak: Weak<Handle>,
        ticket: u64,
        wants_inline: bool,
        #[cfg(test)] trace: [u8; 16],
    ) -> Self {
        Self {
            inner: Some(inner),
            weak,
            ticket,
            wants_inline,
            #[cfg(test)]
            trace,
            completed: false,
        }
    }

    fn complete_once(&mut self, result: JobResult) {
        if self.completed {
            return;
        }
        self.completed = true;
        deliver_guarded(
            &self.weak,
            self.ticket,
            result,
            self.wants_inline,
            #[cfg(test)]
            self.trace,
        );
        finish_async_task(&self.weak);
    }

    fn drop_inner_safely(&mut self) -> Option<JobResult> {
        if let Some(fut) = self.inner.take() {
            let _ = take_panic_location();
            if let Err(payload) = catch_unwind(AssertUnwindSafe(|| drop(fut))) {
                return Some(caught_panic(&self.weak, payload, |msg| {
                    format!("async future destructor panicked: {}", msg)
                }));
            }
        }
        None
    }
}

impl Future for CatchUnwindFuture {
    type Output = ();

    fn poll(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<()> {
        let this = self.get_mut();
        if this.completed {
            return Poll::Ready(());
        }
        let Some(fut) = this.inner.as_mut() else {
            this.complete_once(JobResult::Cancelled(CancelReason::Explicit));
            return Poll::Ready(());
        };
        let _ = take_panic_location();
        match catch_unwind(AssertUnwindSafe(|| fut.as_mut().poll(cx))) {
            Ok(Poll::Pending) => Poll::Pending,
            Ok(Poll::Ready(result)) => {
                let drop_panic = this.drop_inner_safely();
                this.complete_once(drop_panic.unwrap_or(result));
                Poll::Ready(())
            }
            Err(payload) => {
                let panic_res = caught_panic(&this.weak, payload, |msg| msg);
                // Dropping the torn inner future may also panic; contain it.
                let _ = this.drop_inner_safely();
                this.complete_once(panic_res);
                Poll::Ready(())
            }
        }
    }
}

impl Drop for CatchUnwindFuture {
    fn drop(&mut self) {
        let drop_panic = self.drop_inner_safely();
        if !self.completed {
            let res = drop_panic.unwrap_or(JobResult::Cancelled(CancelReason::Explicit));
            self.complete_once(res);
        }
    }
}

/// The result for a panic caught on a worker or async poll: the handle is
/// poisoned (I2), all live streams are dropped, and the panic is reported where
/// it happened, its message worded by `describe`.
///
/// Location first: disposing of the payload can panic again and record the
/// destructor's location over the original's.
fn caught_panic(
    weak: &Weak<Handle>,
    payload: Box<dyn std::any::Any + Send>,
    describe: impl FnOnce(String) -> String,
) -> JobResult {
    let loc = take_panic_location();
    let msg = extract_panic_payload(payload);
    if let Some(h) = weak.upgrade() {
        h.poison();
        h.drop_all_streams();
    }
    JobResult::Panic {
        msg: describe(msg),
        file: loc.map(|l| l.file),
        line: loc.map(|l| l.line).unwrap_or(0),
    }
}

/// Calls [`deliver`] under a third panic firewall so a fault during publication
/// or `Handle::drop` never unwinds out of a worker or async executor.
fn deliver_guarded(
    weak: &Weak<Handle>,
    ticket: u64,
    result: JobResult,
    wants_inline: bool,
    #[cfg(test)] trace: [u8; 16],
) {
    let delivered = catch_unwind(AssertUnwindSafe(|| {
        deliver(
            weak,
            ticket,
            result,
            wants_inline,
            #[cfg(test)]
            trace,
        )
    }));
    if let Err(payload) = delivered {
        if let JobResult::Panic { msg, .. } = caught_panic(weak, payload, |msg| msg) {
            crate::ffi::log_event(&format!(
                "gusset: panic delivering the completion for ticket {}: \
                 {}; the handle is poisoned",
                ticket, msg
            ));
        }
        // `deliver` may not have reached its own removal.
        if let Some(h) = weak.upgrade() {
            lock_recover(&h.cancel_flags).remove(&ticket);
        }
    }
}

/// Stores a finished unit's result, announces it, and takes the unit out of
/// flight (I2, I4).
///
/// Each step that can unwind is guarded, so the guarantee the worker loop
/// states holds here too:
///
/// - Storing the result (`materialize_result` allocates and takes locks): a
///   panic there is nothing published yet, so the ticket is completed with a
///   panic result instead and the handle is poisoned.
/// - Publishing (`complete`): a panic here may have stored the result or
///   written part of the record already, so a second completion could
///   duplicate the ticket. It is not retried: the handle is poisoned and the
///   fault logged, which is the loudest signal available once publication
///   itself is the thing that failed.
///
/// The cancel flag is removed whatever happened above, so `gusset_shutdown`'s
/// drain never waits on a unit that can no longer finish. It is removed only
/// after the completion write: removing it first let a drain report clean
/// while a worker still sat in the up-to-10 s write backoff.
fn deliver(
    weak: &Weak<Handle>,
    ticket: u64,
    result: JobResult,
    wants_inline: bool,
    #[cfg(test)] trace: [u8; 16],
) {
    let Some(h) = weak.upgrade() else {
        return;
    };
    let stored = catch_unwind(AssertUnwindSafe(|| {
        #[cfg(test)]
        if trace == super::tests::POST_ENGINE_PANIC_TRACE {
            panic!("injected post-engine panic (test)");
        }
        materialize_result(&h, result)
    }));
    let result = match stored {
        Ok(r) => r,
        Err(payload) => caught_panic(weak, payload, |msg| {
            format!("worker fault storing the result: {}", msg)
        }),
    };
    if let Err(payload) = catch_unwind(AssertUnwindSafe(|| {
        h.complete(ticket, result, wants_inline)
    })) {
        if let JobResult::Panic { msg, .. } = caught_panic(weak, payload, |msg| msg) {
            crate::ffi::log_event(&format!(
                "gusset: panic while publishing the completion for ticket {}: {}; \
                 the handle is poisoned and the ticket may have no completion",
                ticket, msg
            ));
        }
    }
    // Test-only: a fault in `deliver` itself, past both inner guards.
    #[cfg(test)]
    if trace == super::tests::DELIVER_PANIC_TRACE {
        panic!("injected deliver panic (test)");
    }
    lock_recover(&h.cancel_flags).remove(&ticket);
}

impl Handle {
    /// Spawns `count` workers and waits for each to report that its startup
    /// protections are in place.
    ///
    /// The `workers` lock is held only while threads are created, never across
    /// the wait: `close` takes the same lock outside its join budget, and the
    /// wait is bounded by one shared deadline for the whole batch, not one per
    /// worker (a pool of 1024 would otherwise serialise 1024 thread start-ups).
    pub(super) fn spawn_workers(&self, count: usize) -> Result<(), String> {
        let mut starting = Vec::with_capacity(count);
        {
            let mut workers = lock_recover(&self.workers);
            self.spawn_workers_locked(&mut workers, count, &mut starting)?;
        }
        self.await_ready(starting)
    }

    /// Collects the startup reports of `starting` against one deadline.
    ///
    /// A worker that could not protect itself reported why and exited. It is
    /// taken out of `workers` and joined here, and its exit, already counted in
    /// `exited`, is uncounted: leaving it would let an immediate retry see a
    /// "live" slot that is about to finish and queue work behind no thread.
    /// Only the one that removes an entry from `workers` uncounts it, so a
    /// concurrent reap that got there first is not subtracted twice. A failed
    /// worker leaves `respawn_pending` raised so the next submit retries.
    ///
    /// A worker that has not reported when the deadline passes is let through
    /// (logged): a starved scheduler is not a failed protection.
    pub(super) fn await_ready(&self, starting: Vec<Startup>) -> Result<(), String> {
        let deadline = std::time::Instant::now() + WORKER_READY_TIMEOUT;
        let mut first_err: Option<String> = None;
        for s in starting {
            let left = deadline.saturating_duration_since(std::time::Instant::now());
            let outcome = match s.ready.recv_timeout(left) {
                Ok(r) => r,
                Err(std::sync::mpsc::RecvTimeoutError::Timeout) => {
                    crate::ffi::log_event(&format!(
                        "gusset: worker gusset-w{} did not report ready within {:?}; \
                         continuing without confirmation of its sigaltstack",
                        s.worker_id, WORKER_READY_TIMEOUT
                    ));
                    Ok(())
                }
                Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => Err(format!(
                    "worker gusset-w{} exited during startup",
                    s.worker_id
                )),
            };
            let Err(msg) = outcome else { continue };
            #[cfg(test)]
            super::tests::injected_delay(&super::tests::DELAY_BEFORE_REMOVE);
            let removed = {
                let mut workers = lock_recover(&self.workers);
                workers
                    .iter()
                    .position(|h| h.thread().id() == s.thread)
                    .map(|at| workers.swap_remove(at))
            };
            if let Some(h) = removed {
                join_ignoring_panic(h);
                self.exited.fetch_sub(1, Ordering::AcqRel);
            }
            self.respawn_pending.store(true, Ordering::Release);
            first_err.get_or_insert(format!("gusset: {}", msg));
        }
        first_err.map_or(Ok(()), Err)
    }

    fn spawn_workers_locked(
        &self,
        workers: &mut Vec<thread::JoinHandle<()>>,
        count: usize,
        starting: &mut Vec<Startup>,
    ) -> Result<(), String> {
        let weak_handle = lock_recover(&self.self_weak).clone();
        starting.reserve(count);

        for _ in 0..count {
            // Deterministic trigger for the failure path below. The fd-ownership
            // fix has no natural reproducer — a real spawn failure needs the OS to
            // be out of threads — so without injection the regression test could
            // only assert the success path and would pass against the pre-fix code.
            #[cfg(test)]
            if super::tests::spawn_should_fail() {
                return Err("gusset: injected spawn failure (test)".to_string());
            }

            // Test-only: whether this worker must behave as if its sigaltstack
            // could not be installed. Decided here, on the spawning thread, so
            // the injection is scoped to the test that armed it.
            #[cfg(test)]
            let fail_altstack = super::tests::sigaltstack_should_fail();

            // Test-only: how long this worker lingers after counting its exit.
            // Read here for the same reason as `fail_altstack`.
            #[cfg(test)]
            let exit_delay_ms = super::tests::injected_delay_ms(&super::tests::DELAY_AFTER_EXIT);

            let weak_clone = weak_handle.clone();
            let exited = Arc::clone(&self.exited);
            let receiver_clone = super::sync::Arc::clone(&self.receiver);
            // Monotonic, so a respawned worker never reuses a retired worker's name
            // in a thread dump (workers.len() shrinks when dead entries are reaped).
            let worker_id = self.next_worker_id.fetch_add(1, Ordering::Relaxed);

            // The worker reports whether its sigaltstack installed (see below).
            let (ready_tx, ready_rx) = std::sync::mpsc::sync_channel::<Result<(), String>>(1);

            let builder = thread::Builder::new()
                .name(format!("gusset-w{}", worker_id))
                .stack_size(WORKER_STACK_SIZE);

            let join_handle = builder
                .spawn(move || {
                    // Counted on any exit, unwinding included, so a dead worker
                    // is always noticed by the next submit.
                    struct ExitMark(Arc<AtomicUsize>, #[cfg(test)] u64);
                    impl Drop for ExitMark {
                        fn drop(&mut self) {
                            self.0.fetch_add(1, Ordering::Release);
                            #[cfg(test)]
                            std::thread::sleep(std::time::Duration::from_millis(self.1));
                        }
                    }
                    let _exit_mark = ExitMark(
                        exited,
                        #[cfg(test)]
                        exit_delay_ms,
                    );
                    // A write to a pipe whose read end is gone raises SIGPIPE on
                    // the writing thread. On a thread Go did not create, Go's
                    // handler re-raises it with the default action and the whole
                    // process exits (status 141) — from a completion write, or
                    // from the panic hook printing to a closed stderr. Blocked
                    // here, the write returns EPIPE and is handled as an error.
                    if !sys::block_sigpipe_on_this_thread() {
                        crate::ffi::log_event(&format!(
                            "gusset: worker gusset-w{} could not block SIGPIPE; a write to a \
                             closed pipe from this thread will terminate the process",
                            worker_id
                        ));
                    }

                    // I5/R8: a staticlib never runs std::rt::init, so nothing has
                    // installed an alternate signal stack for this thread. Go
                    // requires one on threads it did not create: without it, a
                    // signal arriving while this thread's stack is nearly used up
                    // has nowhere to run Go's handler. (An overflow is still fatal
                    // either way; see sys::sigaltstack_size.) A failure here is a
                    // real loss of protection: the worker refuses to start and
                    // reports why to the spawner, so `open` fails and a respawn
                    // surfaces as a submit error instead of a pool that runs
                    // unprotected and logs once.
                    #[cfg(test)]
                    let altstack = if fail_altstack {
                        None
                    } else {
                        sys::install_sigaltstack()
                    };
                    #[cfg(not(test))]
                    let altstack = sys::install_sigaltstack();
                    let _sig_guard = match altstack {
                        Some(g) => g,
                        None => {
                            let msg = format!(
                                "worker gusset-w{} could not install its sigaltstack (mmap, \
                                 mprotect or sigaltstack failed); refusing to run without it \
                                 (I5/R8)",
                                worker_id
                            );
                            crate::ffi::log_event(&format!("gusset: {}", msg));
                            #[cfg(test)]
                            std::thread::sleep(std::time::Duration::from_millis(
                                super::tests::FAILING_WORKER_MS.load(Ordering::Acquire),
                            ));
                            // The spawner may have given up waiting; nothing to do then.
                            let _ = ready_tx.send(Err(msg));
                            return;
                        }
                    };
                    let _ = ready_tx.send(Ok(()));

                    // I5/R8: `Builder::stack_size` is a request. A platform that
                    // rounded it down, or a future refactor that dropped the call,
                    // would leave heavy work running on whatever the pthread default
                    // happens to be — 128 KiB on musl — and nothing would say so
                    // until a deep engine blew the stack in production.
                    match sys::current_thread_stack_size() {
                        Some(got) if got < WORKER_STACK_SIZE => {
                            crate::ffi::log_event(&format!(
                                "gusset: worker gusset-w{} has a {} byte stack, below the \
                                 requested {} bytes; deep engine recursion may overflow (I5/R8)",
                                worker_id, got, WORKER_STACK_SIZE
                            ));
                        }
                        Some(_) => {}
                        None => {
                            crate::ffi::log_event(&format!(
                                "gusset: worker gusset-w{} could not read back its stack size; \
                                 the 8 MiB guarantee is unverified on this platform (I5/R8)",
                                worker_id
                            ));
                        }
                    }

                    loop {
                        // Spin briefly, then park (see pool::queue). None once
                        // the handle closed and the queue is drained.
                        let mut unit = match receiver_clone.pop() {
                            Some(u) => u,
                            None => break,
                        };
                        let ticket = unit.ticket;
                        #[cfg(test)]
                        let kill_me = unit.ctx.header().trace_id == super::tests::KILL_TRACE;
                        #[cfg(test)]
                        let trace = unit.ctx.header().trace_id;
                        let wants_inline = unit.ctx.header().flags
                            & crate::header::GUSSET_FLAG_INLINE_COMPLETION
                            != 0;

                        unit.ctx.mark_dequeued();

                        match unit.kind {
                            WorkKind::Job {
                                payload,
                                input_buffer_id,
                            } => {
                                if let Err(reason) = unit.ctx.check() {
                                    deliver_guarded(
                                        &weak_clone,
                                        ticket,
                                        JobResult::Cancelled(reason),
                                        wants_inline,
                                        #[cfg(test)]
                                        trace,
                                    );
                                } else {
                                    let slice: &[u8] = match &payload {
                                        TaskPayload::Small { len, bytes } => {
                                            &bytes[..*len as usize]
                                        }
                                        TaskPayload::Inline(vec) => vec.as_slice(),
                                        TaskPayload::Shared(buf) => buf.as_slice(),
                                    };
                                    let async_dispatch = lookup_async_dispatch(&unit.ctx, slice);
                                    match async_dispatch {
                                        Some((spawner, async_fn)) => {
                                            // Spawn onto the runtime-agnostic AsyncSpawner without
                                            // blocking this 8 MiB worker thread.
                                            let upgraded = weak_clone.upgrade();
                                            if let Some(h) = upgraded {
                                                let input_vec = slice.to_vec();
                                                drop(payload);
                                                h.active_async.fetch_add(1, Ordering::AcqRel);
                                                let weak_for_fut = weak_clone.clone();
                                                let ctx = unit.ctx;
                                                let inner_fut = async move {
                                                    let outcome =
                                                        async_fn(ctx.clone(), input_vec).await;
                                                    map_engine_outcome(
                                                        &weak_for_fut,
                                                        &ctx,
                                                        outcome,
                                                        input_buffer_id,
                                                    )
                                                };
                                                let wrapped = CatchUnwindFuture::new(
                                                    Box::pin(inner_fut),
                                                    weak_clone.clone(),
                                                    ticket,
                                                    wants_inline,
                                                    #[cfg(test)]
                                                    trace,
                                                );
                                                let _ = take_panic_location();
                                                if let Err(panic_payload) =
                                                    catch_unwind(AssertUnwindSafe(move || {
                                                        spawner.spawn(Box::pin(wrapped));
                                                    }))
                                                {
                                                    let _ = caught_panic(
                                                        &weak_clone,
                                                        panic_payload,
                                                        |msg| {
                                                            format!(
                                                                "async spawner panicked: {}",
                                                                msg
                                                            )
                                                        },
                                                    );
                                                }
                                            }
                                        }
                                        None => {
                                            let result = match catch_unwind(AssertUnwindSafe(|| {
                                                execute_sync_job(
                                                    &weak_clone,
                                                    &unit.ctx,
                                                    payload,
                                                    input_buffer_id,
                                                )
                                            })) {
                                                Ok(r) => r,
                                                Err(panic_payload) => {
                                                    caught_panic(&weak_clone, panic_payload, |msg| {
                                                        format!(
                                                            "worker fault outside the engine call: {}",
                                                            msg
                                                        )
                                                    })
                                                }
                                            };
                                            deliver_guarded(
                                                &weak_clone,
                                                ticket,
                                                result,
                                                wants_inline,
                                                #[cfg(test)]
                                                trace,
                                            );
                                        }
                                    }
                                }
                            }
                            WorkKind::StreamNext { stream_id, entry } => {
                                if let Err(reason) = unit.ctx.check() {
                                    *lock_recover(&entry.active_cancel) = None;
                                    entry.in_flight.store(false, Ordering::Release);
                                    deliver_guarded(
                                        &weak_clone,
                                        ticket,
                                        JobResult::Cancelled(reason),
                                        wants_inline,
                                        #[cfg(test)]
                                        trace,
                                    );
                                } else {
                                    let taken = lock_recover(&entry.inner).take();
                                    match taken {
                                        None => {
                                            *lock_recover(&entry.active_cancel) = None;
                                            entry.in_flight.store(false, Ordering::Release);
                                            deliver_guarded(
                                                &weak_clone,
                                                ticket,
                                                JobResult::StreamEof,
                                                wants_inline,
                                                #[cfg(test)]
                                                trace,
                                            );
                                        }
                                        Some(OpenedStream::Sync(mut stream)) => {
                                            let result =
                                                match catch_unwind(AssertUnwindSafe(|| {
                                                    let mut guard = StreamPullGuard::new(
                                                        weak_clone.clone(),
                                                        stream_id,
                                                        Arc::clone(&entry),
                                                    );
                                                    let _ = take_panic_location();
                                                    let next_res =
                                                        catch_unwind(AssertUnwindSafe(|| {
                                                            stream.next(&unit.ctx)
                                                        }));
                                                    match next_res {
                                                        Ok(Ok(Some(out))) => {
                                                            let job_res = convert_job_output(
                                                                &weak_clone,
                                                                out,
                                                                0,
                                                            );
                                                            if matches!(job_res, JobResult::Err(_))
                                                            {
                                                                drop(stream);
                                                            } else {
                                                                guard.finish_keep(
                                                                    OpenedStream::Sync(stream),
                                                                );
                                                            }
                                                            job_res
                                                        }
                                                        Ok(Ok(None)) => {
                                                            drop(stream);
                                                            JobResult::StreamEof
                                                        }
                                                        Ok(Err(err)) => {
                                                            drop(stream);
                                                            match unit.ctx.check() {
                                                                Err(reason) => {
                                                                    JobResult::Cancelled(reason)
                                                                }
                                                                Ok(()) => JobResult::Err(err),
                                                            }
                                                        }
                                                        Err(panic_payload) => {
                                                            let res = caught_panic(
                                                                &weak_clone,
                                                                panic_payload,
                                                                |msg| msg,
                                                            );
                                                            let _ = catch_unwind(AssertUnwindSafe(
                                                                || drop(stream),
                                                            ));
                                                            res
                                                        }
                                                    }
                                                })) {
                                                    Ok(r) => r,
                                                    Err(panic_payload) => caught_panic(
                                                        &weak_clone,
                                                        panic_payload,
                                                        |msg| {
                                                            format!(
                                                                "worker fault polling stream: {}",
                                                                msg
                                                            )
                                                        },
                                                    ),
                                                };
                                            deliver_guarded(
                                                &weak_clone,
                                                ticket,
                                                result,
                                                wants_inline,
                                                #[cfg(test)]
                                                trace,
                                            );
                                        }
                                        Some(OpenedStream::Async {
                                            spawner,
                                            mut stream,
                                        }) => {
                                            let upgraded = weak_clone.upgrade();
                                            match upgraded {
                                                Some(h) => {
                                                    h.active_async.fetch_add(1, Ordering::AcqRel);
                                                    let weak_for_fut = weak_clone.clone();
                                                    let ctx = unit.ctx;
                                                    let spawner_for_return = Arc::clone(&spawner);
                                                    let inner_fut = async move {
                                                        let mut guard = StreamPullGuard::new(
                                                            weak_for_fut.clone(),
                                                            stream_id,
                                                            Arc::clone(&entry),
                                                        );
                                                        let item = std::future::poll_fn(|cx| {
                                                            Pin::new(stream.as_mut())
                                                                .poll_next(cx, &ctx)
                                                        })
                                                        .await;
                                                        match item {
                                                            Ok(Some(out)) => {
                                                                let job_res = convert_job_output(
                                                                    &weak_for_fut,
                                                                    out,
                                                                    0,
                                                                );
                                                                if matches!(
                                                                    job_res,
                                                                    JobResult::Err(_)
                                                                ) {
                                                                    drop(stream);
                                                                } else {
                                                                    guard.finish_keep(
                                                                        OpenedStream::Async {
                                                                            spawner:
                                                                                spawner_for_return,
                                                                            stream,
                                                                        },
                                                                    );
                                                                }
                                                                job_res
                                                            }
                                                            Ok(None) => {
                                                                drop(stream);
                                                                JobResult::StreamEof
                                                            }
                                                            Err(err) => {
                                                                drop(stream);
                                                                match ctx.check() {
                                                                    Err(reason) => {
                                                                        JobResult::Cancelled(reason)
                                                                    }
                                                                    Ok(()) => JobResult::Err(err),
                                                                }
                                                            }
                                                        }
                                                    };
                                                    let wrapped = CatchUnwindFuture::new(
                                                        Box::pin(inner_fut),
                                                        weak_clone.clone(),
                                                        ticket,
                                                        wants_inline,
                                                        #[cfg(test)]
                                                        trace,
                                                    );
                                                    let _ = take_panic_location();
                                                    if let Err(panic_payload) =
                                                        catch_unwind(AssertUnwindSafe(move || {
                                                            spawner.spawn(Box::pin(wrapped));
                                                        }))
                                                    {
                                                        let _ = caught_panic(
                                                            &weak_clone,
                                                            panic_payload,
                                                            |msg| {
                                                                format!(
                                                                    "async spawner panicked: {}",
                                                                    msg
                                                                )
                                                            },
                                                        );
                                                    }
                                                }
                                                None => {
                                                    *lock_recover(&entry.active_cancel) = None;
                                                    entry.closed.store(true, Ordering::Release);
                                                    entry.in_flight.store(false, Ordering::Release);
                                                    drop(stream);
                                                }
                                            }
                                        }
                                    }
                                }
                            }
                        }

                        // Test-only worker death (see tests::KILL_TRACE):
                        // the worker that ran a marked unit exits once it
                        // has delivered the completion.
                        #[cfg(test)]
                        if kill_me {
                            break;
                        }
                    }
                })
                .map_err(|e| format!("failed to spawn worker thread: {}", e))?;

            // Registered at once, so close and drop join it whatever happens
            // to the wait below; the caller collects the startup reports after
            // it has let go of the `workers` lock.
            starting.push(Startup {
                thread: join_handle.thread().id(),
                worker_id,
                ready: ready_rx,
            });
            workers.push(join_handle);
        }

        Ok(())
    }

    /// Verifies worker health and respawns replacement workers if any died (I5).
    pub(super) fn ensure_workers(&self) -> Result<(), String> {
        // Fast path: no worker has exited and no earlier respawn fell short,
        // so there is nothing to reap or replace.
        if self.exited.load(Ordering::Acquire) == 0 && !self.respawn_pending.load(Ordering::Acquire)
        {
            return Ok(());
        }
        // One respawn at a time, across the wait for startup reports too. The
        // condition is re-read once the lock is held: whoever held it before
        // may have finished the job (or failed it and left it pending).
        let _respawn = lock_recover(&self.respawn_lock);
        if self.exited.load(Ordering::Acquire) == 0 && !self.respawn_pending.load(Ordering::Acquire)
        {
            return Ok(());
        }
        let mut workers = lock_recover(&self.workers);
        // Re-check under the lock: close drains this vec and then joins. A spawn
        // that raced past a pre-lock closed check would leave JoinHandles nobody
        // joins, detaching OS threads on a handle that is already shut down.
        if self.closed.load(Ordering::Acquire) {
            return Ok(());
        }
        // Raised before `exited` is consumed and cleared only once the pool
        // is whole again. A spawn that returns Err or unwinds partway leaves
        // it set, so the next submit retries instead of trusting a fast path
        // that reads `exited == 0`. Raised ahead of the fetch_sub (AcqRel), a
        // concurrent fast path that sees the decremented count sees this too.
        self.respawn_pending.store(true, Ordering::Release);
        // Join finished workers rather than dropping their JoinHandles. A
        // worker that died with a panic payload whose destructor panics would
        // otherwise hit std's "thread result panicked on drop" abort here, on
        // the submitting (Go) thread; joining routes the payload through the
        // same containment close uses.
        let (done, live): (Vec<_>, Vec<_>) = workers.drain(..).partition(|h| h.is_finished());
        *workers = live;
        // Only the reaped ones: an exit racing this reap stays counted and is
        // picked up by the next submit.
        self.exited.fetch_sub(done.len(), Ordering::AcqRel);
        for h in done {
            join_ignoring_panic(h);
        }

        // `exited` still counts workers whose `ExitMark` ran but whose thread
        // has not ended, so `is_finished` did not reap them. They are in
        // `live` and will never take another unit: leaving them out of the
        // count is what keeps a lone submit from queueing a unit with no
        // thread to run it. They are reaped by a later submit, for `exited`
        // stays non-zero until then. (Holding `respawn_lock`, every counted
        // exit is of a worker still in the vec.)
        let dying = self.exited.load(Ordering::Acquire).min(workers.len());
        let running = workers.len() - dying;
        let mut starting = Vec::new();
        let spawn_err = if running < self.pool_size {
            let needed = self.pool_size - running;
            self.spawn_workers_locked(&mut workers, needed, &mut starting)
                .err()
        } else {
            None
        };
        // Not across the wait: close takes this lock outside its join budget.
        // Always await startup reports for any already-spawned workers even if a
        // later spawn failed, so unverified or failed-sigaltstack threads are
        // never left in `workers`.
        drop(workers);
        let ready_err = self.await_ready(starting).err();
        if let Some(err) = spawn_err.or(ready_err) {
            return Err(err);
        }
        #[cfg(test)]
        super::tests::injected_delay(&super::tests::DELAY_BEFORE_CLEAR);
        // Whole again only if no exit is left to reap; otherwise it stays
        // raised until the dying workers have been joined.
        if self.exited.load(Ordering::Acquire) == 0 {
            self.respawn_pending.store(false, Ordering::Release);
        }

        Ok(())
    }
}
