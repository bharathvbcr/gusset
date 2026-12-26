//! Completion records: building, writing and publishing them (I4).

use super::{Handle, JobError, JobResult, StoredResult, lock_recover, ring, sys};
use crate::ffi::{LogContext, LogLevel, log_structured};
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::{Arc, Mutex};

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
#[cfg(test)]
pub(super) fn write_completion(
    lock: &Mutex<()>,
    fd: &AtomicI32,
    closed: &AtomicBool,
    ticket: u64,
    record: &[u8],
) -> Result<(), WriteEnd> {
    let ctx = LogContext {
        ticket: Some(ticket),
        ..Default::default()
    };
    write_completion_with_ctx(lock, fd, closed, ticket, record, &ctx)
}

fn write_completion_with_ctx(
    lock: &Mutex<()>,
    fd: &AtomicI32,
    closed: &AtomicBool,
    ticket: u64,
    record: &[u8],
    log_ctx: &LogContext,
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
                    log_structured(
                        LogLevel::Warn,
                        &format!(
                            "gusset: completion pipe full for {:?}; reader is not draining \
                             (ticket {} still waiting)",
                            sys::WRITE_TICKET_TIMEOUT,
                            ticket
                        ),
                        log_ctx,
                    );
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
pub const INLINE_RESULT_MAX: usize = 80;

/// Set on a record's first word when an inline result follows. Tickets stay
/// below 2^62 (`ID_CEILING`), so the bit never collides with a ticket.
pub const INLINE_RECORD_FLAG: u64 = 1 << 63;

/// Set with [`INLINE_RECORD_FLAG`] when the record carries an engine error
/// rather than a result. `ID_CEILING` keeps tickets clear of this bit too.
pub const INLINE_ERROR_FLAG: u64 = 1 << 62;

const _: () = assert!(super::ID_CEILING == INLINE_ERROR_FLAG);

/// Which completion-delivery options a job's caller opted into via `CallHeader::flags`.
#[derive(Clone, Copy)]
pub(super) struct InlineWants {
    result: bool,
    error: bool,
    take_copy_out: bool,
}

impl InlineWants {
    /// Every outcome is stored for `take` (without copy-out) and announced by a bare ticket.
    pub(super) const NONE: Self = Self {
        result: false,
        error: false,
        take_copy_out: false,
    };

    /// The wants a submission's `flags` declare.
    pub(super) fn from_flags(flags: u32) -> Self {
        Self {
            result: flags & crate::header::GUSSET_FLAG_INLINE_COMPLETION != 0,
            error: flags & crate::header::GUSSET_FLAG_INLINE_ERROR != 0,
            take_copy_out: flags & crate::header::GUSSET_FLAG_TAKE_COPY_OUT != 0,
        }
    }
}

/// Largest completion record the pipe carries: ticket word, length word, payload
/// padded to 8.
pub const INLINE_RECORD_MAX: usize = 16 + INLINE_RESULT_MAX;

/// Inline length-word sentinel for a job cancelled explicitly (`CancelReason::Explicit`).
pub const INLINE_CANCEL_EXPLICIT: u64 = (1 << 63) | 1;

/// Inline length-word sentinel for a job cancelled by deadline (`CancelReason::DeadlineExceeded`).
pub const INLINE_CANCEL_DEADLINE: u64 = (1 << 63) | 2;

/// Inline length-word sentinel for a job cancelled by `gusset_shutdown`.
pub const INLINE_CANCEL_SHUTDOWN: u64 = (1 << 63) | 3;

/// Largest completion record a ring slot holds. Its own constant, because a slot
/// can grow without the pipe's atomic write growing with it: a record that spills
/// from a full ring and exceeds [`INLINE_RECORD_MAX`] is stored for `take`
/// instead of being written.
pub const RING_RECORD_MAX: usize = INLINE_RECORD_MAX;

const _: () = assert!(RING_RECORD_MAX >= INLINE_RECORD_MAX);

/// Maps a cancellation reason to its inline length-word sentinel, matching
/// `gusset_take`'s shutdown classification.
fn inline_cancel_tag(reason: crate::header::CancelReason) -> u64 {
    match reason {
        crate::header::CancelReason::Explicit => {
            if super::is_shutting_down() {
                INLINE_CANCEL_SHUTDOWN
            } else {
                INLINE_CANCEL_EXPLICIT
            }
        }
        crate::header::CancelReason::DeadlineExceeded => INLINE_CANCEL_DEADLINE,
    }
}

/// Builds a 16-byte inline cancel record (ticket word + cancel tag, no payload).
fn inline_tag_record(buf: &mut [u8; RING_RECORD_MAX], ticket: u64, tag: u64) -> usize {
    buf[..8].copy_from_slice(&(ticket | INLINE_RECORD_FLAG).to_ne_bytes());
    buf[8..16].copy_from_slice(&tag.to_ne_bytes());
    16
}

/// Builds an inline completion record into `buf`, returning its length.
///
/// Layout, native-endian u64 words: `ticket | INLINE_RECORD_FLAG`, `len`, then
/// `len` bytes zero-padded to a multiple of 8.
fn inline_record(buf: &mut [u8; RING_RECORD_MAX], ticket: u64, data: &[u8]) -> usize {
    fill_record(buf, ticket | INLINE_RECORD_FLAG, data.len() as u64, data)
}

/// Builds an inline error record into `buf`, returning its length.
///
/// Word 0 is `ticket | INLINE_RECORD_FLAG | INLINE_ERROR_FLAG`; word 1 holds
/// `domain_code` in its high 32 bits and the message length in its low 32. The
/// message follows, zero-padded to a multiple of 8.
fn inline_error_record(buf: &mut [u8; RING_RECORD_MAX], ticket: u64, err: &JobError) -> usize {
    let msg = err.message.as_bytes();
    fill_record(
        buf,
        ticket | INLINE_RECORD_FLAG | INLINE_ERROR_FLAG,
        (u64::from(err.domain_code) << 32) | msg.len() as u64,
        msg,
    )
}

fn fill_record(buf: &mut [u8; RING_RECORD_MAX], word0: u64, word1: u64, data: &[u8]) -> usize {
    buf[..8].copy_from_slice(&word0.to_ne_bytes());
    buf[8..16].copy_from_slice(&word1.to_ne_bytes());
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
///
/// Linux never splits a write below `PIPE_BUF` across two of the pipe's pages
/// (`page` bytes each), so a page holds only whole records and the rest of it
/// is lost: 42 maximum-length records in 4 KiB. Tickets divide a page exactly,
/// and a BSD pipe is one flat buffer, so those two are sized by bytes.
pub(super) fn size_completion_pipe(
    pool_size: usize,
    page: usize,
    can_grow: bool,
    grow: impl Fn(usize) -> Result<(), String>,
) -> Result<bool, String> {
    if !can_grow {
        grow(pool_size.saturating_mul(8))?;
        return Ok(pool_size.saturating_mul(INLINE_RECORD_MAX) <= 16 * 1024);
    }
    let pages = pool_size.div_ceil(page / INLINE_RECORD_MAX);
    if grow(pages.saturating_mul(page)).is_ok() {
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

    /// Hands a finished job's outcome to the reader (see [`Handle::complete_tracked`]).
    #[cfg(all(test, not(loom)))]
    pub(super) fn complete(
        &self,
        ticket: u64,
        result: JobResult,
        wants_inline: bool,
        take_copy_out: bool,
        log_ctx: &LogContext,
    ) {
        let published = AtomicBool::new(false);
        let wants = InlineWants {
            result: wants_inline,
            error: false,
            take_copy_out,
        };
        self.complete_tracked(ticket, result, wants, None, log_ctx, &published);
    }

    /// Hands a finished job's outcome to the reader: in the ring if one is
    /// attached and has room, else through the pipe. A success or an engine
    /// error small enough, for a caller that asked for it inline, travels in
    /// the record and is never stored; anything else is stored for `take` and
    /// announced by a bare ticket. Panics are never inline; cancellations
    /// travel as 16-byte inline tag records when the caller opted into inline
    /// completions.
    ///
    /// Sets `published` once the completion record has landed in the ring or
    /// pipe so panic guards know whether a fallback panic completion is needed.
    ///
    /// `telemetry` carries the timings of a job whose caller set
    /// `GUSSET_FLAG_TELEMETRY`. Its outcome bits are derived here, from the
    /// result that is announced: the worker's own view is stale once a large
    /// result has become a buffer, or a fault has replaced it. Such a job must
    /// always pass `Some`, because the reader takes the fields of every ring
    /// slot it reads and a slot keeps those of the job before it.
    pub(super) fn complete_tracked(
        &self,
        ticket: u64,
        result: JobResult,
        wants: InlineWants,
        telemetry: Option<ring::SlotTelemetry>,
        log_ctx: &LogContext,
        published: &AtomicBool,
    ) {
        let ring = self.ring.get();
        let mut telemetry = telemetry.map(|t| ring::SlotTelemetry {
            outcome_flags: ring::outcome_flags(&result),
            ..t
        });
        let mut record = [0u8; RING_RECORD_MAX];
        // A ring slot holds a full record whatever the pipe could, so the ring
        // does not depend on inline_ok; only its overflow does.
        let records = self.inline_ok || ring.is_some();
        let inline_len = match result {
            JobResult::Ok(ref data)
                if records && wants.result && data.len() <= INLINE_RESULT_MAX =>
            {
                Some(inline_record(&mut record, ticket, data))
            }
            JobResult::Err(ref err)
                if records && wants.error && err.message.len() <= INLINE_RESULT_MAX =>
            {
                Some(inline_error_record(&mut record, ticket, err))
            }
            JobResult::Cancelled(reason) if records && wants.result => {
                let tag = inline_cancel_tag(reason);
                Some(inline_tag_record(&mut record, ticket, tag))
            }
            _ => None,
        };
        let (len, stored) = if let Some(len) = inline_len {
            if let Some(ref mut t) = telemetry {
                t.outcome_flags |= ring::TELEMETRY_OUTCOME_INLINE;
            }
            (len, Some(result))
        } else {
            lock_recover(&self.results).insert(
                ticket,
                StoredResult {
                    result,
                    take_copy_out: wants.take_copy_out,
                },
            );
            record[..8].copy_from_slice(&ticket.to_ne_bytes());
            (8, None)
        };
        let Some(r) = ring else {
            if self.publish_completion(ticket, &record[..len], log_ctx) {
                published.store(true, Ordering::Release);
            }
            return;
        };
        if r.try_publish(&record[..len], telemetry) {
            published.store(true, Ordering::Release);
            if r.take_waiter() {
                // Ticket 0 is never issued: the reader drops it as a wake.
                // If the pipe write fails (closed or hard error), record the
                // failed wake in bits 1..31 of `waiting` so the Go reader does
                // not leave `tokensOwed` permanently positive.
                if !self.publish_completion(ticket, &0u64.to_ne_bytes(), log_ctx) {
                    r.note_failed_wake();
                }
            }
            return;
        }
        // Full, which the Go side's permits rule out: fall back to the pipe.
        // An inline record the pipe was not sized for, or that only a slot can
        // hold, becomes a stored result. The pipe carries no telemetry, and the
        // Go side reports it as unavailable for that call.
        let landed = if len > 8 && (!self.inline_ok || len > INLINE_RECORD_MAX) {
            if let Some(res) = stored {
                lock_recover(&self.results).insert(
                    ticket,
                    StoredResult {
                        result: res,
                        take_copy_out: wants.take_copy_out,
                    },
                );
            }
            self.publish_completion(ticket, &ticket.to_ne_bytes(), log_ctx)
        } else {
            self.publish_completion(ticket, &record[..len], log_ctx)
        };
        // Counted only once the record is in the pipe. The reader polls,
        // rather than parks, while the counter is ahead of what it has read,
        // so a spill abandoned on close (or lost to a hard error) counted here
        // kept it spinning until the descriptor was finally closed.
        if landed {
            published.store(true, Ordering::Release);
            r.note_overflow();
        }
    }

    /// Writes a completion ticket (see [`write_completion`] for the retry rule).
    ///
    /// Returns whether the record reached the pipe.
    fn publish_completion(&self, ticket: u64, record: &[u8], log_ctx: &LogContext) -> bool {
        match write_completion_with_ctx(
            &self.pipe_write_lock,
            &self.pipe_write_fd,
            &self.closed,
            ticket,
            record,
            log_ctx,
        ) {
            Ok(()) => true,
            // Closing: the waiter is told "closed" by Go.
            Err(WriteEnd::Closed) => false,
            Err(WriteEnd::Failed(e)) => {
                log_structured(
                    LogLevel::Error,
                    &format!(
                        "gusset: completion write failed for ticket {}: {}",
                        ticket, e
                    ),
                    log_ctx,
                );
                // EPIPE/EBADF: the reader is gone for good. Refuse new work
                // instead of accepting jobs whose completions cannot be delivered.
                self.poisoned.store(true, Ordering::Release);
                false
            }
        }
    }
}
