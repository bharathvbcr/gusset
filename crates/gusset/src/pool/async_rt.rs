//! Lightweight std-only async executor for built-in diagnostic modes and tests.
//!
//! Keeps `crates/gusset` free of any Tokio or async-runtime dependency (R14,
//! Miri) while allowing Go concurrency soak, panic-zoo, close-race, and
//! streaming benchmarks to exercise real detached `Future::poll` execution on
//! a background async runtime thread without blocking the 8 MiB worker pool.

use super::engine::{AsyncJobStream, AsyncSpawner};
use super::{JobOutput, MAX_BUFFER_BYTES};
use crate::header::{CancelReason, JobContext};
use std::cmp::Ordering as CmpOrdering;
use std::collections::{BinaryHeap, VecDeque};
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, OnceLock};
use std::task::{Context, Poll, Wake, Waker};
use std::thread;
use std::time::{Duration, Instant};

/// Diagnostic async mode 19: non-blocking async sleep that honours
/// `JobContext::cancelled()` immediately without pinning a worker thread.
///
/// Payload: `[19]` (default 50 ms) or `[19, delay_lo, delay_hi]` (u16 LE ms,
/// capped at 30_000 ms).
pub const DIAG_MODE_ASYNC_SLEEP: u8 = 19;

/// Diagnostic async mode 20: yields once on the async runtime thread and then
/// panics inside `Future::poll`.
///
/// Payload: `[20]` (plain panic) or `[20, 2]` (panic with embedded NUL byte).
pub const DIAG_MODE_ASYNC_PANIC: u8 = 20;

/// Diagnostic async mode 21: echoes input asynchronously on the async runtime
/// thread without blocking a worker thread.
pub const DIAG_MODE_ASYNC_ECHO: u8 = 21;

/// Returns `true` when `input` selects one of the built-in diagnostic async
/// modes (only ever consulted when `GUSSET_FLAG_DIAGNOSTIC_ENGINE` is set).
pub(super) fn is_diagnostic_async_mode(input: &[u8]) -> bool {
    matches!(
        input.first().copied(),
        Some(DIAG_MODE_ASYNC_SLEEP | DIAG_MODE_ASYNC_PANIC | DIAG_MODE_ASYNC_ECHO)
    )
}

struct TimerEntry {
    deadline: Instant,
    waker: Waker,
}

impl PartialEq for TimerEntry {
    fn eq(&self, other: &Self) -> bool {
        self.deadline == other.deadline
    }
}

impl Eq for TimerEntry {}

impl PartialOrd for TimerEntry {
    fn partial_cmp(&self, other: &Self) -> Option<CmpOrdering> {
        Some(self.cmp(other))
    }
}

impl Ord for TimerEntry {
    fn cmp(&self, other: &Self) -> CmpOrdering {
        // Min-heap by earliest deadline.
        other.deadline.cmp(&self.deadline)
    }
}

struct ExecutorState {
    ready: VecDeque<Arc<Task>>,
    timers: BinaryHeap<TimerEntry>,
}

/// Single-threaded pure-`std` async executor + timer queue for diagnostic modes.
pub(super) struct DiagnosticAsyncRuntime {
    state: Mutex<ExecutorState>,
    cv: Condvar,
}

struct Task {
    future: Mutex<Option<Pin<Box<dyn Future<Output = ()> + Send + 'static>>>>,
    queued: AtomicBool,
    runtime: Arc<DiagnosticAsyncRuntime>,
}

impl Wake for Task {
    fn wake(self: Arc<Self>) {
        if !self.queued.swap(true, Ordering::AcqRel) {
            let mut st = self.runtime.state.lock().unwrap_or_else(|e| e.into_inner());
            st.ready.push_back(Arc::clone(&self));
            self.runtime.cv.notify_one();
        }
    }

    fn wake_by_ref(self: &Arc<Self>) {
        if !self.queued.swap(true, Ordering::AcqRel) {
            let mut st = self.runtime.state.lock().unwrap_or_else(|e| e.into_inner());
            st.ready.push_back(Arc::clone(self));
            self.runtime.cv.notify_one();
        }
    }
}

impl DiagnosticAsyncRuntime {
    fn start() -> Arc<Self> {
        let rt = Arc::new(Self {
            state: Mutex::new(ExecutorState {
                ready: VecDeque::new(),
                timers: BinaryHeap::new(),
            }),
            cv: Condvar::new(),
        });
        let bg = Arc::clone(&rt);
        let _ = thread::Builder::new()
            .name("gusset-diag-async".to_string())
            .spawn(move || bg.run_loop());
        rt
    }

    fn run_loop(self: Arc<Self>) {
        loop {
            let task = {
                let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
                loop {
                    let now = Instant::now();
                    let mut expired = Vec::new();
                    while let Some(top) = st.timers.peek() {
                        if top.deadline <= now {
                            if let Some(entry) = st.timers.pop() {
                                expired.push(entry.waker);
                            }
                        } else {
                            break;
                        }
                    }
                    if !expired.is_empty() {
                        drop(st);
                        for waker in expired {
                            waker.wake();
                        }
                        st = self.state.lock().unwrap_or_else(|e| e.into_inner());
                    }
                    if let Some(t) = st.ready.pop_front() {
                        break t;
                    }
                    if let Some(next_dl) = st.timers.peek().map(|e| e.deadline) {
                        let wait = next_dl.saturating_duration_since(Instant::now());
                        if wait.is_zero() {
                            continue;
                        }
                        let (guard, _) = self
                            .cv
                            .wait_timeout(st, wait)
                            .unwrap_or_else(|e| e.into_inner());
                        st = guard;
                    } else {
                        st = self.cv.wait(st).unwrap_or_else(|e| e.into_inner());
                    }
                }
            };

            // Clear queued flag BEFORE polling so any wake triggered during
            // poll re-enqueues the task without losing the wakeup.
            task.queued.store(false, Ordering::Release);
            let mut fut_slot = task.future.lock().unwrap_or_else(|e| e.into_inner());
            if let Some(fut) = fut_slot.as_mut() {
                let waker = Waker::from(Arc::clone(&task));
                let mut cx = Context::from_waker(&waker);
                if fut.as_mut().poll(&mut cx).is_ready() {
                    *fut_slot = None;
                }
            }
        }
    }

    fn register_timer(&self, deadline: Instant, waker: Waker) {
        let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
        st.timers.push(TimerEntry { deadline, waker });
        self.cv.notify_one();
    }
}

impl AsyncSpawner for DiagnosticAsyncRuntime {
    fn spawn(&self, future: Pin<Box<dyn Future<Output = ()> + Send + 'static>>) {
        let rt = diagnostic_runtime();
        let task = Arc::new(Task {
            future: Mutex::new(Some(future)),
            queued: AtomicBool::new(true),
            runtime: Arc::clone(&rt),
        });
        let mut st = rt.state.lock().unwrap_or_else(|e| e.into_inner());
        st.ready.push_back(task);
        rt.cv.notify_one();
    }
}

/// Returns the lazily-started process-wide diagnostic async runtime.
pub(super) fn diagnostic_runtime() -> Arc<DiagnosticAsyncRuntime> {
    static RT: OnceLock<Arc<DiagnosticAsyncRuntime>> = OnceLock::new();
    Arc::clone(RT.get_or_init(DiagnosticAsyncRuntime::start))
}

/// Future that sleeps until `deadline` or until `ctx.cancelled()` fires.
struct CancellableSleep {
    ctx: JobContext,
    deadline: Instant,
    armed: bool,
}

impl Future for CancellableSleep {
    type Output = Result<(), CancelReason>;

    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Self::Output> {
        let mut cancelled = self.ctx.cancelled();
        if let Poll::Ready(reason) = Pin::new(&mut cancelled).poll(cx) {
            return Poll::Ready(Err(reason));
        }
        if Instant::now() >= self.deadline {
            return Poll::Ready(Ok(()));
        }
        if !self.armed {
            self.armed = true;
            diagnostic_runtime().register_timer(self.deadline, cx.waker().clone());
        }
        Poll::Pending
    }
}

/// Future that yields `Poll::Pending` once (re-scheduling itself immediately)
/// so the subsequent poll runs on the async executor thread.
struct YieldOnce(bool);

impl Future for YieldOnce {
    type Output = ();

    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Self::Output> {
        if self.0 {
            Poll::Ready(())
        } else {
            self.0 = true;
            cx.waker().wake_by_ref();
            Poll::Pending
        }
    }
}

/// Builds the future for a built-in diagnostic async mode (19, 20, 21).
pub(super) fn diagnostic_async_future(
    ctx: JobContext,
    input: Vec<u8>,
) -> Pin<Box<dyn Future<Output = Result<JobOutput, String>> + Send + 'static>> {
    match input.first().copied() {
        Some(DIAG_MODE_ASYNC_SLEEP) => {
            let delay_ms = if input.len() >= 3 {
                u16::from_le_bytes([input[1], input[2]]) as u64
            } else if input.len() >= 2 {
                (input[1] as u64) * 10
            } else {
                50
            }
            .min(30_000);
            let deadline = Instant::now() + Duration::from_millis(delay_ms);
            Box::pin(async move {
                CancellableSleep {
                    ctx,
                    deadline,
                    armed: false,
                }
                .await
                .map_err(String::from)?;
                Ok(JobOutput::Bytes(vec![DIAG_MODE_ASYNC_SLEEP]))
            })
        }
        Some(DIAG_MODE_ASYNC_PANIC) => {
            let sub = input.get(1).copied().unwrap_or(0);
            Box::pin(async move {
                YieldOnce(false).await;
                if sub == 2 {
                    panic!("async future panic with embedded NUL \0 byte");
                }
                panic!("async future poll panic");
            })
        }
        _ => Box::pin(async move {
            ctx.check().map_err(String::from)?;
            Ok(JobOutput::Bytes(input))
        }),
    }
}

/// Built-in diagnostic async stream for testing and benchmarking pull streams
/// without external crates.
///
/// Input payload:
/// - `input[0]`: stream mode
///   - `0`: emit `chunk_count` chunks of `chunk_size` bytes (optional `delay_ms`)
///   - `1`: emit 1 chunk, then panic on the 2nd poll on the async runtime thread
///   - `2`: slow cancellable stream (emits up to `chunk_count` chunks with `delay_ms`)
///   - `3`: emit one empty 0-byte chunk, one non-empty chunk, then EOF
/// - `input[1..3]`: `chunk_count` (u16 LE, default 4, capped at 10_000)
/// - `input[3..7]`: `chunk_size` (u32 LE, default 16, capped at 4 MiB)
/// - `input[7..9]`: `delay_ms` (u16 LE, default 0 for mode 0, 500 for mode 2)
pub(super) struct DiagnosticStream {
    mode: u8,
    emitted: u32,
    total_chunks: u32,
    chunk_size: usize,
    delay_ms: u64,
    pending_deadline: Option<Instant>,
    armed_timer: bool,
    yielded_for_panic: bool,
}

impl DiagnosticStream {
    pub(super) fn open(input: &[u8]) -> Result<Self, String> {
        let mode = input.first().copied().unwrap_or(0);
        let total_chunks = if input.len() >= 3 {
            u16::from_le_bytes([input[1], input[2]]) as u32
        } else {
            4
        }
        .min(10_000);
        let chunk_size = if input.len() >= 7 {
            u32::from_le_bytes([input[3], input[4], input[5], input[6]]) as usize
        } else {
            16
        };
        if chunk_size > MAX_BUFFER_BYTES.min(4 * 1024 * 1024) {
            return Err(format!(
                "diagnostic stream chunk_size {} exceeds 4 MiB limit",
                chunk_size
            ));
        }
        let delay_ms = if input.len() >= 9 {
            u16::from_le_bytes([input[7], input[8]]) as u64
        } else if mode == 2 {
            500
        } else {
            0
        }
        .min(30_000);

        Ok(Self {
            mode,
            emitted: 0,
            total_chunks,
            chunk_size,
            delay_ms,
            pending_deadline: None,
            armed_timer: false,
            yielded_for_panic: false,
        })
    }

    fn build_chunk(&self, seq: u32) -> Result<JobOutput, String> {
        if self.chunk_size > super::MAX_INLINE_INPUT {
            let mut out: Vec<u8, crate::alloc::BufferAlloc> =
                Vec::new_in(crate::alloc::BufferAlloc);
            out.try_reserve(self.chunk_size)
                .map_err(|e| e.to_string())?;
            let seed = (seq & 0xFF) as u8;
            out.resize(self.chunk_size, seed);
            if !out.is_empty() {
                out[0] = seed;
            }
            return Ok(JobOutput::Allocated(out));
        }
        let seed = (seq & 0xFF) as u8;
        let out = vec![seed; self.chunk_size];
        Ok(JobOutput::Bytes(out))
    }
}

impl AsyncJobStream for DiagnosticStream {
    fn poll_next(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        job_ctx: &JobContext,
    ) -> Poll<Result<Option<JobOutput>, String>> {
        let mut cancelled = job_ctx.cancelled();
        if let Poll::Ready(reason) = Pin::new(&mut cancelled).poll(cx) {
            return Poll::Ready(Err(String::from(reason)));
        }

        match self.mode {
            // Mode 1: emit 1 chunk, then yield once and panic on the 2nd pull.
            1 => {
                if self.emitted == 0 {
                    self.emitted = 1;
                    return Poll::Ready(Ok(Some(JobOutput::Bytes(vec![1, 2, 3]))));
                }
                if !self.yielded_for_panic {
                    self.yielded_for_panic = true;
                    cx.waker().wake_by_ref();
                    return Poll::Pending;
                }
                panic!("async stream poll panic");
            }
            // Mode 3: empty 0-byte chunk, then non-empty chunk, then EOF.
            3 => match self.emitted {
                0 => {
                    self.emitted = 1;
                    Poll::Ready(Ok(Some(JobOutput::Bytes(Vec::new()))))
                }
                1 => {
                    self.emitted = 2;
                    Poll::Ready(Ok(Some(JobOutput::Bytes(b"after-empty".to_vec()))))
                }
                _ => Poll::Ready(Ok(None)),
            },
            // Modes 0 & 2: emit total_chunks chunks with optional async delay.
            _ => {
                if self.emitted >= self.total_chunks {
                    return Poll::Ready(Ok(None));
                }
                if self.delay_ms > 0 {
                    let dl = match self.pending_deadline {
                        Some(d) => d,
                        None => {
                            let d = Instant::now() + Duration::from_millis(self.delay_ms);
                            self.pending_deadline = Some(d);
                            self.armed_timer = false;
                            d
                        }
                    };
                    if Instant::now() < dl {
                        if !self.armed_timer {
                            self.armed_timer = true;
                            diagnostic_runtime().register_timer(dl, cx.waker().clone());
                        }
                        return Poll::Pending;
                    }
                    self.pending_deadline = None;
                    self.armed_timer = false;
                }
                let seq = self.emitted;
                self.emitted += 1;
                Poll::Ready(self.build_chunk(seq).map(Some))
            }
        }
    }
}
