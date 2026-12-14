//! Completion records: building, writing and publishing them (I4).

use super::{lock_recover, ring, sys, Handle, JobResult};
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};
use std::sync::{Arc, Mutex};

/// Internal completion-transport abstraction (I4).
///
/// Production builds (`#[cfg(not(test))]`) compile to a single zero-overhead OS
/// pipe descriptor with no enum tag, extra branch, or dynamic dispatch. Test
/// builds (`#[cfg(test)]`) add an in-memory channel sink so Miri can exercise
/// handle-bound FFI exports without unsupported OS syscalls (`pipe`, `fcntl`,
/// `sigaltstack`, `pthread`).
#[cfg(not(test))]
pub(super) struct CompletionSink {
    pipe_write_fd: AtomicI32,
    pipe_write_lock: Mutex<()>,
}

#[cfg(test)]
pub(super) enum CompletionSink {
    Pipe {
        pipe_write_fd: AtomicI32,
        pipe_write_lock: Mutex<()>,
    },
    InMemory {
        tx: Mutex<Option<std::sync::mpsc::Sender<Vec<u8>>>>,
    },
}

/// Test-only receiver paired with an in-memory [`CompletionSink`].
#[cfg(test)]
pub(crate) struct InMemoryCompletions {
    rx: std::sync::mpsc::Receiver<Vec<u8>>,
}

#[cfg(test)]
impl InMemoryCompletions {
    /// Blocks until the next completion record arrives, or returns `None` once
    /// the handle closes and releases the sink.
    pub(crate) fn recv_record(&self) -> Option<Vec<u8>> {
        self.rx.recv().ok()
    }
}

impl CompletionSink {
    /// Constructs a pipe sink that does not yet own a descriptor (`-1`).
    pub(super) fn new_pipe_unowned() -> Self {
        #[cfg(not(test))]
        {
            Self {
                pipe_write_fd: AtomicI32::new(-1),
                pipe_write_lock: Mutex::new(()),
            }
        }
        #[cfg(test)]
        {
            Self::Pipe {
                pipe_write_fd: AtomicI32::new(-1),
                pipe_write_lock: Mutex::new(()),
            }
        }
    }

    /// Constructs an in-memory completion sink and its matching receiver.
    #[cfg(test)]
    pub(super) fn new_in_memory() -> (Self, InMemoryCompletions) {
        let (tx, rx) = std::sync::mpsc::channel();
        (
            Self::InMemory {
                tx: Mutex::new(Some(tx)),
            },
            InMemoryCompletions { rx },
        )
    }

    /// Reports whether this sink is backed by the in-memory test channel.
    #[cfg(test)]
    pub(super) fn is_in_memory(&self) -> bool {
        matches!(self, Self::InMemory { .. })
    }

    /// Publishes ownership of `fd` once the pool is up.
    pub(super) fn store_fd(&self, fd: i32) {
        #[cfg(not(test))]
        {
            self.pipe_write_fd.store(fd, Ordering::Release);
        }
        #[cfg(test)]
        {
            if let Self::Pipe { pipe_write_fd, .. } = self {
                pipe_write_fd.store(fd, Ordering::Release);
            }
        }
    }

    /// Swaps the underlying descriptor for tests that inject a socket.
    #[cfg(test)]
    pub(super) fn swap_fd(&self, new_fd: i32) -> i32 {
        match self {
            Self::Pipe { pipe_write_fd, .. } => pipe_write_fd.swap(new_fd, Ordering::AcqRel),
            Self::InMemory { .. } => -1,
        }
    }

    /// Writes a completion record to the underlying transport.
    pub(super) fn write(
        &self,
        closed: &AtomicBool,
        ticket: u64,
        record: &[u8],
    ) -> Result<(), WriteEnd> {
        #[cfg(not(test))]
        {
            write_completion(
                &self.pipe_write_lock,
                &self.pipe_write_fd,
                closed,
                ticket,
                record,
            )
        }
        #[cfg(test)]
        match self {
            Self::Pipe {
                pipe_write_fd,
                pipe_write_lock,
            } => write_completion(pipe_write_lock, pipe_write_fd, closed, ticket, record),
            Self::InMemory { tx } => {
                if closed.load(Ordering::Acquire) {
                    return Err(WriteEnd::Closed);
                }
                let guard = lock_recover(tx);
                match guard.as_ref() {
                    Some(sender) => sender.send(record.to_vec()).map_err(|_| {
                        WriteEnd::Failed(std::io::Error::new(
                            std::io::ErrorKind::BrokenPipe,
                            "in-memory completion receiver dropped",
                        ))
                    }),
                    None => Err(WriteEnd::Closed),
                }
            }
        }
    }

    /// Releases the underlying transport once. For a pipe sink, swaps the fd
    /// to `-1` under the write lock and invokes `close`. For an in-memory sink,
    /// drops the sender so readers observe EOF.
    pub(super) fn release_with(&self, close: impl FnOnce(i32)) {
        #[cfg(not(test))]
        {
            let _w = lock_recover(&self.pipe_write_lock);
            let fd = self.pipe_write_fd.swap(-1, Ordering::AcqRel);
            close(fd);
        }
        #[cfg(test)]
        match self {
            Self::Pipe {
                pipe_write_fd,
                pipe_write_lock,
            } => {
                let _w = lock_recover(pipe_write_lock);
                let fd = pipe_write_fd.swap(-1, Ordering::AcqRel);
                close(fd);
            }
            Self::InMemory { tx } => {
                *lock_recover(tx) = None;
            }
        }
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
    /// Returns whether the record reached the sink.
    fn publish_completion(&self, ticket: u64, record: &[u8]) -> bool {
        match self.completion.write(&self.closed, ticket, record) {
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
