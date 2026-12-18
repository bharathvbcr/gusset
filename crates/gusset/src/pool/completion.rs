//! Completion records: building, writing and publishing them (I4).

use super::{lock_recover, ring, sys, Handle, JobResult};
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::{Arc, Mutex};

/// Internal completion destination for a [`Handle`] (I4).
///
/// Production handles always write to an OS pipe via [`PipeWriter`]; unit tests
/// can supply an in-memory sink via [`Handle::open_with_sink`] so core pool
/// lifecycle paths run under Miri without `pipe(2)` or `fcntl(2)`.
pub(super) trait CompletionSink: Send + Sync {
    /// Writes a single completion record (bare ticket, inline record, or wake
    /// token), blocking/retrying on transient backpressure until it lands, the
    /// handle closes, or a hard error occurs.
    fn write_record(&self, record: &[u8]) -> Result<(), WriteEnd>;
    /// Releases the underlying completion resource once all workers have exited.
    fn close(&self);
    /// Signals that the handle has begun closing so a blocked writer can abort
    /// its retry loop before workers are joined.
    fn mark_closing(&self) {}
}

/// Production [`CompletionSink`] backed by an OS pipe write descriptor.
///
/// Preserves the single-ownership swap semantics of `pipe_write_fd` and
/// serializes descriptor reads against [`PipeWriter::release_with`] via
/// `pipe_write_lock`.
pub(super) struct PipeWriter {
    pipe_write_fd: AtomicI32,
    pipe_write_lock: Mutex<()>,
    closed: AtomicBool,
}

impl PipeWriter {
    pub(super) fn new() -> Self {
        Self {
            pipe_write_fd: AtomicI32::new(-1),
            pipe_write_lock: Mutex::new(()),
            closed: AtomicBool::new(false),
        }
    }

    pub(super) fn publish_fd(&self, fd: i32) {
        self.pipe_write_fd.store(fd, Ordering::Release);
    }

    pub(super) fn release_with(&self, close: impl FnOnce(i32)) {
        let _w = lock_recover(&self.pipe_write_lock);
        let fd = self.pipe_write_fd.swap(-1, Ordering::AcqRel);
        close(fd);
    }

    #[cfg(test)]
    pub(super) fn swap_fd(&self, new_fd: i32) -> i32 {
        self.pipe_write_fd.swap(new_fd, Ordering::AcqRel)
    }

    #[cfg(test)]
    pub(super) fn store_fd(&self, fd: i32) {
        self.pipe_write_fd.store(fd, Ordering::Release);
    }
}

impl CompletionSink for PipeWriter {
    fn write_record(&self, record: &[u8]) -> Result<(), WriteEnd> {
        let ticket = if record.len() >= 8 {
            let mut w = [0u8; 8];
            w.copy_from_slice(&record[..8]);
            u64::from_ne_bytes(w) & !INLINE_RECORD_FLAG
        } else {
            0
        };
        write_completion(
            &self.pipe_write_lock,
            &self.pipe_write_fd,
            &self.closed,
            ticket,
            record,
        )
    }

    fn close(&self) {
        self.release_with(sys::close_fd);
    }

    fn mark_closing(&self) {
        self.closed.store(true, Ordering::Release);
    }
}

/// Zero-overhead completion target: in non-test builds this is a single-variant
/// enum wrapping [`PipeWriter`], incurring no dynamic dispatch or heap
/// allocation on the completion hot path.
pub(super) enum CompletionTarget {
    Pipe(PipeWriter),
    #[cfg(test)]
    Sink(Arc<dyn CompletionSink>),
}

impl CompletionTarget {
    pub(super) fn write_record(&self, record: &[u8]) -> Result<(), WriteEnd> {
        match self {
            Self::Pipe(p) => p.write_record(record),
            #[cfg(test)]
            Self::Sink(s) => s.write_record(record),
        }
    }

    pub(super) fn mark_closing(&self) {
        match self {
            Self::Pipe(p) => p.mark_closing(),
            #[cfg(test)]
            Self::Sink(s) => s.mark_closing(),
        }
    }

    pub(super) fn close(&self) {
        match self {
            Self::Pipe(p) => p.close(),
            #[cfg(test)]
            Self::Sink(s) => s.close(),
        }
    }

    #[cfg(test)]
    pub(super) fn release_pipe_with(&self, close: impl FnOnce(i32)) {
        match self {
            Self::Pipe(p) => p.release_with(close),
            Self::Sink(s) => s.close(),
        }
    }

    pub(super) fn publish_fd(&self, fd: i32) {
        match self {
            Self::Pipe(p) => p.publish_fd(fd),
            #[cfg(test)]
            Self::Sink(_) => {}
        }
    }

    #[cfg(all(test, miri))]
    pub(super) fn is_sink(&self) -> bool {
        matches!(self, Self::Sink(_))
    }

    #[cfg(test)]
    pub(super) fn as_pipe(&self) -> Option<&PipeWriter> {
        match self {
            Self::Pipe(p) => Some(p),
            Self::Sink(_) => None,
        }
    }
}

#[cfg(test)]
#[derive(Default)]
struct MemorySinkState {
    bytes: std::collections::VecDeque<u8>,
    full: bool,
    closing: bool,
    closed: bool,
}

/// In-memory [`CompletionSink`] for unit tests that do not need OS pipe fds.
#[cfg(test)]
pub(super) struct MemorySink {
    state: Mutex<MemorySinkState>,
    cvar: std::sync::Condvar,
}

#[cfg(test)]
impl MemorySink {
    pub(super) fn new() -> Arc<Self> {
        Arc::new(Self {
            state: Mutex::new(MemorySinkState::default()),
            cvar: std::sync::Condvar::new(),
        })
    }

    /// Blocks until at least `n` bytes are buffered and returns them.
    pub(super) fn read_exact(&self, n: usize) -> Vec<u8> {
        let mut st = lock_recover(&self.state);
        let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
        while st.bytes.len() < n {
            if st.closed {
                panic!(
                    "memory sink closed before {n} bytes arrived (had {})",
                    st.bytes.len()
                );
            }
            let left = deadline.saturating_duration_since(std::time::Instant::now());
            if left.is_zero() {
                panic!(
                    "timed out waiting for {n} bytes from memory sink (had {})",
                    st.bytes.len()
                );
            }
            let (guard, _) = self
                .cvar
                .wait_timeout(st, left)
                .unwrap_or_else(|e| e.into_inner());
            st = guard;
        }
        st.bytes.drain(..n).collect()
    }

    /// Blocks until an 8-byte ticket word is available and returns it.
    pub(super) fn read_ticket(&self) -> u64 {
        let b = self.read_exact(8);
        let mut w = [0u8; 8];
        w.copy_from_slice(&b);
        u64::from_ne_bytes(w)
    }

    /// Waits up to `timeout` for at least one byte to be buffered.
    pub(super) fn wait_ready(&self, timeout: std::time::Duration) -> bool {
        let mut st = lock_recover(&self.state);
        let deadline = std::time::Instant::now() + timeout;
        while st.bytes.is_empty() && !st.closed {
            let left = deadline.saturating_duration_since(std::time::Instant::now());
            if left.is_zero() {
                return false;
            }
            let (guard, _) = self
                .cvar
                .wait_timeout(st, left)
                .unwrap_or_else(|e| e.into_inner());
            st = guard;
        }
        !st.bytes.is_empty()
    }

    /// Non-blocking drain of all currently buffered bytes.
    pub(super) fn drain_into(&self, dst: &mut Vec<u8>) {
        let mut st = lock_recover(&self.state);
        dst.extend(st.bytes.drain(..));
    }

    /// Reports whether no bytes are currently buffered.
    pub(super) fn is_empty(&self) -> bool {
        lock_recover(&self.state).bytes.is_empty()
    }

    /// Simulates a full pipe: `write_record` blocks until `set_full(false)` or
    /// handle close.
    pub(super) fn set_full(&self, full: bool) {
        let mut st = lock_recover(&self.state);
        st.full = full;
        self.cvar.notify_all();
    }
}

#[cfg(test)]
impl CompletionSink for MemorySink {
    fn write_record(&self, record: &[u8]) -> Result<(), WriteEnd> {
        let mut st = lock_recover(&self.state);
        while st.full && !st.closing && !st.closed {
            st = self.cvar.wait(st).unwrap_or_else(|e| e.into_inner());
        }
        if st.closing || st.closed {
            return Err(WriteEnd::Closed);
        }
        st.bytes.extend(record);
        self.cvar.notify_all();
        Ok(())
    }

    fn close(&self) {
        let mut st = lock_recover(&self.state);
        st.closed = true;
        self.cvar.notify_all();
    }

    fn mark_closing(&self) {
        let mut st = lock_recover(&self.state);
        st.closing = true;
        self.cvar.notify_all();
    }
}

/// Why [`write_completion`] stopped without delivering a record.
#[derive(Debug)]
pub(super) enum WriteEnd {
    /// The handle is closing (its descriptor is released, or `closed` is set
    /// while the pipe is full). Not a fault: Go tells the waiter "closed".
    Closed,
    /// The descriptor reported an error of its own, whatever its kind. An OS
    /// `ENOTCONN` lands here: only [`WriteEnd::Closed`] means closing.
    Failed(std::io::Error),
}

/// Writes a completion ticket, sleeping on a full pipe outside the exclusivity lock.
///
/// Retries until the write lands, the handle closes, or the pipe reports a hard
/// error (EPIPE, EBADF). It used to give up after 10 s and set the ticket aside
/// for a later submit or completion to retry, but Go holds a pool permit until
/// each ticket is delivered: once every permit was stranded that way, no submit
/// could reach Rust and no completion was left to retry them, so the waiters
/// hung forever even after the reader recovered. The worker holding the ticket
/// is the one thing guaranteed to still be there, so it keeps trying; `close`
/// sets `closed` first, so it never waits on this loop for longer than one
/// backoff step.
///
/// The descriptor is read under `lock` on every attempt, and `close` swaps it to
/// -1 and closes it under the same lock: a write can never land on a number
/// `close` has already released and the process has reused for another file.
pub(super) fn write_completion(
    lock: &Mutex<()>,
    fd: &AtomicI32,
    closed: &AtomicBool,
    ticket: u64,
    record: &[u8],
) -> Result<(), WriteEnd> {
    let started = std::time::Instant::now();
    let mut warned = false;
    let mut backoff = std::time::Duration::from_micros(50);
    loop {
        let attempt = {
            let _guard = lock_recover(lock);
            match fd.load(Ordering::Acquire) {
                -1 => return Err(WriteEnd::Closed),
                raw => sys::write_record_attempt(raw, record),
            }
        };
        match attempt {
            Ok(()) => return Ok(()),
            Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {
                if closed.load(Ordering::Acquire) {
                    return Err(WriteEnd::Closed);
                }
                if !warned && started.elapsed() >= sys::WRITE_TICKET_TIMEOUT {
                    warned = true;
                    crate::ffi::log_event(&format!(
                        "gusset: completion pipe full for {:?}; reader is not draining \
                         (ticket {} still waiting)",
                        sys::WRITE_TICKET_TIMEOUT,
                        ticket
                    ));
                }
                std::thread::sleep(backoff);
                backoff = (backoff * 2).min(sys::WRITE_TICKET_MAX_BACKOFF);
            }
            Err(err) => return Err(WriteEnd::Failed(err)),
        }
    }
}

/// Largest successful result carried inline in the completion pipe
/// (see `GUSSET_FLAG_INLINE_COMPLETION`). With the ticket and length words a
/// record is at most [`INLINE_RECORD_MAX`] bytes, far below `PIPE_BUF`, so a
/// record is written atomically and records never interleave.
pub const INLINE_RESULT_MAX: usize = 48;

/// Set on a record's first word when an inline result follows. Tickets stay
/// below 2^63 (`ID_CEILING`), so the bit never collides with a ticket.
pub const INLINE_RECORD_FLAG: u64 = 1 << 63;

/// Largest completion record: ticket word, length word, payload padded to 8.
pub const INLINE_RECORD_MAX: usize = 16 + INLINE_RESULT_MAX;

/// Builds an inline completion record into `buf`, returning its length.
///
/// Layout, native-endian u64 words: `ticket | INLINE_RECORD_FLAG`, `len`, then
/// `len` bytes zero-padded to a multiple of 8.
fn inline_record(buf: &mut [u8; INLINE_RECORD_MAX], ticket: u64, data: &[u8]) -> usize {
    buf[..8].copy_from_slice(&(ticket | INLINE_RECORD_FLAG).to_ne_bytes());
    buf[8..16].copy_from_slice(&(data.len() as u64).to_ne_bytes());
    let padded = data.len().div_ceil(8) * 8;
    buf[16..16 + data.len()].copy_from_slice(data);
    buf[16 + data.len()..16 + padded].fill(0);
    16 + padded
}

/// Sizes the completion pipe for `pool_size` unread completions and reports
/// whether inline records fit (`Ok(true)`) or only bare tickets do.
///
/// `grow` makes the pipe hold at least the given number of bytes. Where the
/// capacity can be queried and grown (`can_grow`, Linux), records are tried
/// first and tickets are the fallback; only a pipe too small for tickets is an
/// error. Elsewhere nothing can be grown, and every BSD-derived pipe holds at
/// least 16 KiB, so records are allowed only while they fit there.
pub(super) fn size_completion_pipe(
    pool_size: usize,
    can_grow: bool,
    grow: impl Fn(usize) -> Result<(), String>,
) -> Result<bool, String> {
    let records = pool_size.saturating_mul(INLINE_RECORD_MAX);
    if !can_grow {
        grow(pool_size.saturating_mul(8))?;
        return Ok(records <= 16 * 1024);
    }
    if grow(records).is_ok() {
        return Ok(true);
    }
    grow(pool_size.saturating_mul(8))?;
    Ok(false)
}

impl Handle {
    /// Attaches the shared-memory completion ring (see [`ring`]). From here
    /// on completions are published there, and the pipe carries only wake
    /// tokens and overflow. Refused if a ring is already attached: there is
    /// exactly one reader.
    pub fn attach_ring(&self) -> Result<Arc<ring::Ring>, String> {
        let r = Arc::new(ring::Ring::new(self.pool_size));
        self.ring
            .set(Arc::clone(&r))
            .map_err(|_| "a completion ring is already attached".to_string())?;
        Ok(r)
    }

    /// Hands a finished job's outcome to the reader: in the ring if one is
    /// attached and has room, else through the pipe. A success small enough,
    /// for a caller that asked for inline records, travels in the record and
    /// is never stored; anything else is stored for `take` and announced by
    /// a bare ticket.
    pub(super) fn complete(&self, ticket: u64, result: JobResult, wants_inline: bool) {
        let ring = self.ring.get();
        let mut record = [0u8; INLINE_RECORD_MAX];
        let (len, stored) = match result {
            // A ring slot holds a full record whatever the pipe could, so the
            // ring does not depend on inline_ok; only its overflow does.
            JobResult::Ok(ref data)
                if wants_inline
                    && (self.inline_ok || ring.is_some())
                    && data.len() <= INLINE_RESULT_MAX =>
            {
                (inline_record(&mut record, ticket, data), Some(result))
            }
            other => {
                lock_recover(&self.results).insert(ticket, other);
                record[..8].copy_from_slice(&ticket.to_ne_bytes());
                (8, None)
            }
        };
        let Some(r) = ring else {
            self.publish_completion(ticket, &record[..len]);
            return;
        };
        if r.try_publish(&record[..len]) {
            if r.take_waiter() {
                // Ticket 0 is never issued: the reader drops it as a wake.
                self.publish_completion(ticket, &0u64.to_ne_bytes());
            }
            return;
        }
        // Full, which the Go side's permits rule out: fall back to the pipe.
        // An inline record the pipe was not sized for becomes a stored result.
        let landed = if len > 8 && !self.inline_ok {
            if let Some(res) = stored {
                lock_recover(&self.results).insert(ticket, res);
            }
            self.publish_completion(ticket, &ticket.to_ne_bytes())
        } else {
            self.publish_completion(ticket, &record[..len])
        };
        // Counted only once the record is in the pipe. The reader polls,
        // rather than parks, while the counter is ahead of what it has read,
        // so a spill abandoned on close (or lost to a hard error) counted here
        // kept it spinning until the descriptor was finally closed.
        if landed {
            r.note_overflow();
        }
    }

    /// Writes a completion ticket (see [`write_completion`] for the retry rule).
    ///
    /// Returns whether the record reached the completion target.
    fn publish_completion(&self, ticket: u64, record: &[u8]) -> bool {
        match self.completion.write_record(record) {
            Ok(()) => true,
            // Closing: the waiter is told "closed" by Go.
            Err(WriteEnd::Closed) => false,
            Err(WriteEnd::Failed(e)) => {
                crate::ffi::log_event(&format!(
                    "gusset: completion write failed for ticket {}: {}",
                    ticket, e
                ));
                // EPIPE/EBADF: the reader is gone for good. Refuse new work
                // instead of accepting jobs whose completions cannot be delivered.
                self.poisoned.store(true, Ordering::Release);
                false
            }
        }
    }
}
