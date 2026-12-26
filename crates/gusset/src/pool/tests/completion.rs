use super::{FORCE_TICKET_ONLY, Must, make_pipe};
use crate::header::{CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE};
use crate::pool::completion::{WriteEnd, size_completion_pipe, write_completion};
use crate::pool::{
    Handle, INLINE_RECORD_FLAG, INLINE_RECORD_MAX, INLINE_RESULT_MAX, IdMap, JobResult,
    lock_recover, sys,
};
use std::sync::atomic::{AtomicBool, AtomicI32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

/// A non-blocking pipe whose buffer is full, returning `(read_fd, write_fd)`.
fn full_pipe() -> (i32, i32) {
    let (r, w) = make_pipe();
    sys::set_nonblocking(w).must("set_nonblocking");
    let filler = [0u8; 4096];
    // SAFETY: writing from a valid stack buffer until the kernel refuses.
    while unsafe { libc::write(w, filler.as_ptr() as *const libc::c_void, filler.len()) } > 0 {}
    (r, w)
}

/// A full completion pipe used to spin `yield_now()` forever, hanging
/// `Handle::close` in `join`. `write_completion` keeps retrying a live reader
/// by design, but `close` sets `closed` first, so a writer on a pipe nobody
/// will drain gives up within a backoff step of it.
///
/// Ported from `write_ticket_gives_up_on_a_permanently_full_pipe`, which
/// tested a bounded writer no production path used.
#[test]
#[cfg_attr(miri, ignore)]
fn write_completion_gives_up_on_a_full_pipe_once_the_handle_closes() {
    let (r, w) = full_pipe();
    let lock = Mutex::new(());
    let fd = AtomicI32::new(w);
    let closed = Arc::new(AtomicBool::new(false));

    // Before the spawn: the closer's 200 ms starts when it runs, which can be
    // before `spawn` returns here, so a clock started after it could read
    // less than 200 ms with the writer having waited the whole time.
    let started = Instant::now();
    let closer = {
        let closed = Arc::clone(&closed);
        thread::spawn(move || {
            thread::sleep(Duration::from_millis(200));
            closed.store(true, Ordering::Release);
        })
    };
    let result = write_completion(&lock, &fd, &closed, 42, &42u64.to_ne_bytes());
    let elapsed = started.elapsed();
    closer.join().must("closer");

    match result {
        Err(WriteEnd::Closed) => {}
        Err(WriteEnd::Failed(e)) => panic!("a closing handle was reported as a failed write: {e}"),
        Ok(()) => panic!("a full pipe nobody drains reported a delivered completion"),
    }
    assert!(
        elapsed >= Duration::from_millis(200),
        "gave up before the handle closed: a live reader would lose the ticket"
    );
    assert!(
        elapsed < Duration::from_secs(5),
        "still writing {elapsed:?} after close"
    );
    // SAFETY: both ends are owned by this test.
    unsafe {
        libc::close(r);
        libc::close(w);
    }
}

/// An OS `ENOTCONN` from the descriptor is a failed write, not a closing
/// handle: it logs and poisons. `write_completion` once told the two apart by
/// `io::ErrorKind::NotConnected` alone, so it swallowed this one quietly.
///
/// A never-connected stream socket stands in for the descriptor: writing to it
/// fails with `ENOTCONN` on Linux and macOS alike (a socketpair whose peer is
/// shut down fails with `EPIPE` instead, which poisons either way). `open`
/// refuses non-pipes, so the handle is opened on a pipe and the socket is
/// swapped in as its write descriptor.
#[test]
#[cfg_attr(miri, ignore)]
fn an_os_enotconn_on_the_completion_write_poisons_and_logs() {
    let (r, w) = make_pipe();
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    // SAFETY: creating a socket this test owns.
    let sock = unsafe { libc::socket(libc::AF_UNIX, libc::SOCK_STREAM, 0) };
    assert!(sock >= 0, "socket: {}", std::io::Error::last_os_error());
    sys::set_nonblocking(sock).must("set_nonblocking");
    let pipe_end = handle.pipe_write_fd.swap(sock, Ordering::AcqRel);
    assert_eq!(pipe_end, w);
    assert!(!handle.is_poisoned());

    // A ticket no other test in this binary issues, to find its log line.
    let ticket = 0x0E07_C0DE_u64;
    let _drain = lock_recover(&crate::ffi::LOG_RING_DRAIN_LOCK);
    handle.complete(
        ticket,
        JobResult::Ok(Vec::new()),
        false,
        false,
        &crate::ffi::LogContext {
            handle_id: Some(handle.id),
            ticket: Some(ticket),
            ..Default::default()
        },
    );

    assert!(
        handle.is_poisoned(),
        "an ENOTCONN from the descriptor was taken for a closing handle"
    );
    let want = format!("completion write failed for ticket {ticket}");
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
    let text = String::from_utf8_lossy(&drained);
    assert!(
        text.lines().any(|l| l.contains(&want)),
        "no log line for the failed write: {text:?}"
    );

    handle.pipe_write_fd.store(pipe_end, Ordering::Release);
    handle.close().must("close");
    // SAFETY: the read end and the socket are owned by this test.
    unsafe {
        libc::close(r);
        libc::close(sock);
    }
}

/// A slow-but-live reader is served: the retry path makes progress rather
/// than giving up, and the record arrives whole after the filler.
///
/// Ported from `write_ticket_succeeds_once_a_stalled_reader_drains`.
#[test]
#[cfg_attr(miri, ignore)]
fn write_completion_succeeds_once_a_stalled_reader_drains() {
    let (r, w) = full_pipe();
    let lock = Mutex::new(());
    let fd = AtomicI32::new(w);
    let closed = AtomicBool::new(false);

    let reader = thread::spawn(move || {
        thread::sleep(Duration::from_millis(200));
        let mut sink = vec![0u8; 1 << 20];
        let mut got = Vec::new();
        // Drain until the record lands behind the filler: every filler byte
        // is zero, so the ticket is the only nonzero word.
        while !got.ends_with(&7u64.to_ne_bytes()) {
            // SAFETY: reading into a valid heap buffer from our read end.
            let n = unsafe { libc::read(r, sink.as_mut_ptr() as *mut libc::c_void, sink.len()) };
            assert!(n > 0, "pipe read failed");
            got.extend_from_slice(&sink[..n as usize]);
        }
        r
    });

    let result = write_completion(&lock, &fd, &closed, 7, &7u64.to_ne_bytes());
    if let Err(e) = result {
        panic!("write must succeed once the reader drains, got {e:?}");
    }
    let r = reader.join().must("reader");
    // SAFETY: both ends are owned by this test.
    unsafe {
        libc::close(r);
        libc::close(w);
    }
}

#[test]
fn completion_pipe_sizing_falls_back_to_tickets_then_refuses() {
    let limit = |max: usize| {
        move |bytes: usize| {
            if bytes <= max {
                Ok(())
            } else {
                Err(format!("cannot grow to {bytes}"))
            }
        }
    };
    const PAGE: usize = 4096;
    // Whole pages of 42 records each: inline once they fit, tickets if not.
    for (pool, pages) in [(1, 1), (42, 1), (43, 2), (672, 16), (682, 17), (1024, 25)] {
        assert_eq!(
            size_completion_pipe(pool, PAGE, true, limit(pages * PAGE)),
            Ok(true),
            "pool {pool} in {pages} pages"
        );
        assert_eq!(
            size_completion_pipe(pool, PAGE, true, limit(pages * PAGE - 1)),
            Ok(false),
            "pool {pool} in under {pages} pages"
        );
    }
    // A larger page wastes less: 682 records fill one 64 KiB page.
    assert_eq!(
        size_completion_pipe(682, 65536, true, limit(65536)),
        Ok(true)
    );
    // Room for tickets but not records: tickets, not an error.
    assert_eq!(size_completion_pipe(4, PAGE, true, limit(4 * 8)), Ok(false));
    // Not even tickets: refused.
    assert!(size_completion_pipe(4, PAGE, true, limit(4 * 8 - 1)).is_err());
    // Cannot grow: records only while pool_size of them fit in 16 KiB.
    let any = |_: usize| Ok(());
    let max_in_16k = (16 * 1024) / INLINE_RECORD_MAX;
    assert_eq!(max_in_16k, 170);
    assert_eq!(size_completion_pipe(max_in_16k, PAGE, false, any), Ok(true));
    assert_eq!(
        size_completion_pipe(max_in_16k + 1, PAGE, false, any),
        Ok(false)
    );
}

/// A pipe sized for records takes `pool_size` of the longest ones with nobody
/// reading. Sized by bytes alone, pool 682 kept the default 64 KiB pipe, which
/// holds 672 of them in 4 KiB pages.
#[test]
#[cfg(target_os = "linux")]
#[cfg_attr(miri, ignore)]
fn a_pipe_sized_for_records_holds_pool_size_of_the_longest() {
    for pool in [1, 42, 43, 170, 672, 673, 682, 683, 1024] {
        let (r, w) = make_pipe();
        sys::set_nonblocking(w).must("set_nonblocking");
        assert_eq!(
            size_completion_pipe(pool, sys::page_size(), true, |bytes| {
                sys::ensure_pipe_capacity(w, bytes)
            }),
            Ok(true),
            "pool {pool}: the pipe could not be grown for records"
        );
        let record = [1u8; INLINE_RECORD_MAX];
        for i in 0..pool {
            if let Err(e) = sys::write_record_attempt(w, &record) {
                panic!("pool {pool}: record {i} did not fit: {e}");
            }
        }
        // SAFETY: both ends are owned by this test.
        unsafe {
            libc::close(r);
            libc::close(w);
        }
    }
}

/// With the pipe sized for tickets only, a caller that asks for inline
/// records still gets bare tickets, and every result is taken as before.
#[test]
#[cfg_attr(miri, ignore)]
fn ticket_only_pipe_ignores_the_inline_flag() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    let (r, w) = make_pipe();
    *lock_recover(&FORCE_TICKET_ONLY) = Some(std::thread::current().id());
    let opened = Handle::open(1, w);
    *lock_recover(&FORCE_TICKET_ONLY) = None;
    let handle = match opened {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    assert!(!handle.inline_ok);
    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };
    for input in [&[0u8][..], &[0, 1, 2, 3, 4, 5, 6, 7, 8]] {
        let ticket = match handle.submit(header, input, 0) {
            Ok(t) => t,
            Err(e) => panic!("submit failed: {}", e),
        };
        assert_eq!(word(&read_exact_fd(r, 8)), ticket, "expected a bare ticket");
        assert!(matches!(handle.take(ticket), Ok(JobResult::Ok(ref v)) if v == input));
    }
    handle.close().must("close");
    // SAFETY: the read end is still owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// Reads exactly `n` bytes from the pipe's read end.
fn read_exact_fd(r: i32, n: usize) -> Vec<u8> {
    let mut buf = vec![0u8; n];
    let mut got = 0usize;
    let start = std::time::Instant::now();
    while got < n {
        // SAFETY: reading into the unfilled tail of a valid buffer.
        let m = unsafe { libc::read(r, buf.as_mut_ptr().add(got) as *mut libc::c_void, n - got) };
        if m < 0 && std::io::Error::last_os_error().kind() == std::io::ErrorKind::WouldBlock {
            // A non-blocking read end: the write is on its way.
            assert!(
                start.elapsed() < std::time::Duration::from_secs(10),
                "timed out"
            );
            std::thread::yield_now();
            continue;
        }
        assert!(m > 0, "completion pipe read failed");
        got += m as usize;
    }
    buf
}

fn word(b: &[u8]) -> u64 {
    let mut w = [0u8; 8];
    w.copy_from_slice(&b[..8]);
    u64::from_ne_bytes(w)
}

/// GUSSET_FLAG_INLINE_COMPLETION: a success of up to INLINE_RESULT_MAX
/// bytes arrives in the record and is never stored; one byte more, an
/// error, or a caller without the flag gets a bare ticket and a take.
#[test]
#[cfg_attr(miri, ignore)]
fn inline_completion_records_carry_small_results_only_when_asked() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    let (r, w) = make_pipe();
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    assert!(
        handle.inline_ok,
        "a 1-worker pool always fits inline records"
    );
    let inline = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };
    let plain = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE,
        ..Default::default()
    };
    let submit = |h: CallHeader, input: &[u8]| match handle.submit(h, input, 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {}", e),
    };

    // Mode 0 echoes its input, mode byte included.
    for len in [1usize, 7, 8, 9, INLINE_RESULT_MAX - 1, INLINE_RESULT_MAX] {
        let mut input: Vec<u8> = (0..len as u8).collect();
        input[0] = 0;
        let ticket = submit(inline, &input);
        let head = read_exact_fd(r, 16);
        assert_eq!(word(&head), ticket | INLINE_RECORD_FLAG, "len {len}");
        assert_eq!(word(&head[8..]), len as u64);
        let body = read_exact_fd(r, len.div_ceil(8) * 8);
        assert_eq!(&body[..len], &input[..], "len {len}");
        assert!(body[len..].iter().all(|&b| b == 0), "padding is zeroed");
        assert!(
            handle.take(ticket).is_err(),
            "an inline result is not stored"
        );
    }

    let bare = |ticket: u64| {
        let rec = read_exact_fd(r, 8);
        assert_eq!(word(&rec), ticket, "expected a bare ticket");
    };
    // One byte over the limit: stored, bare ticket.
    let big = vec![0u8; INLINE_RESULT_MAX + 1];
    let t = submit(inline, &big);
    bare(t);
    assert!(matches!(handle.take(t), Ok(JobResult::Ok(ref v)) if v == &big));
    // Without the flag, even a one-byte result is a bare ticket.
    let t = submit(plain, &[0]);
    bare(t);
    assert!(matches!(handle.take(t), Ok(JobResult::Ok(ref v)) if v == &[0]));
    // A panic is never inlined (last: it poisons the handle).
    let t = submit(inline, &[1]);
    bare(t);
    assert!(matches!(handle.take(t), Ok(JobResult::Panic { .. })));

    handle.close().must("close");
    // SAFETY: the read end is still owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// With a ring attached, completions land in its slots and the pipe stays
/// silent; a full ring spills into the pipe and counts the overflow; a
/// reader that announced it is parking gets exactly one wake token.
#[test]
#[cfg_attr(miri, ignore)]
fn ring_carries_completions_spills_when_full_and_wakes_a_parked_reader() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    use std::sync::atomic::Ordering::SeqCst;
    let (r, w) = make_pipe();
    // SAFETY: fcntl on a descriptor this test owns.
    unsafe { libc::fcntl(r, libc::F_SETFL, libc::O_NONBLOCK) };
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    let ring = match handle.attach_ring() {
        Ok(r) => r,
        Err(e) => panic!("attach failed: {}", e),
    };
    assert!(handle.attach_ring().is_err(), "one reader, one ring");
    assert_eq!(ring.shared().capacity, 2, "pool 1 rounds up to 2 slots");
    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };
    let pipe_empty = || {
        let mut b = [0u8; 8];
        // SAFETY: non-blocking read into a valid stack buffer.
        let n = unsafe { libc::read(r, b.as_mut_ptr() as *mut libc::c_void, 8) };
        n < 0
    };
    let settle = |pred: &dyn Fn() -> bool| {
        let start = std::time::Instant::now();
        while !pred() {
            assert!(
                start.elapsed() < std::time::Duration::from_secs(10),
                "timed out"
            );
            std::thread::yield_now();
        }
    };

    // Three completions, none consumed: two fill the ring, the third
    // spills into the pipe.
    // One at a time: the worker's queue holds only two units. A unit's
    // cancel flag is removed once its completion is published.
    let t: Vec<u64> = (0..3u8)
        .map(|i| {
            let t = match handle.submit(header, &[0, i], 0) {
                Ok(t) => t,
                Err(e) => panic!("submit failed: {}", e),
            };
            settle(&|| lock_recover(&handle.cancel_flags).is_empty());
            t
        })
        .collect();
    assert_eq!(ring.shared().overflow.load(SeqCst), 1);
    let spilled = read_exact_fd(r, 24);
    assert_eq!(word(&spilled) & !INLINE_RECORD_FLAG, t[2]);
    let mut head = 0u64;
    for (i, &ticket) in t[..2].iter().enumerate() {
        let words = match ring.pop_for_test(&mut head) {
            Some(w) => w,
            None => panic!("ring slot {i} empty"),
        };
        assert_eq!(words[0], ticket | INLINE_RECORD_FLAG);
        assert_eq!(words[1], 2, "two-byte echo");
        assert_eq!(words[2].to_ne_bytes()[..2], [0, i as u8]);
    }
    assert!(pipe_empty(), "ring completions must not touch the pipe");

    // A reader that is about to park gets one token for the next publish.
    ring.shared().waiting.store(1, SeqCst);
    let t4 = match handle.submit(header, &[0], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {}", e),
    };
    assert_eq!(word(&read_exact_fd(r, 8)), 0, "wake token is ticket 0");
    assert_eq!(ring.shared().waiting.load(SeqCst), 0);
    let words = match ring.pop_for_test(&mut head) {
        Some(w) => w,
        None => panic!("woken reader found the ring empty"),
    };
    assert_eq!(words[0], t4 | INLINE_RECORD_FLAG);
    assert!(pipe_empty(), "one park, one token");

    // Bare tickets (a panic) use the ring too; the result is stored.
    let t5 = match handle.submit(header, &[1], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {}", e),
    };
    settle(&|| lock_recover(&handle.cancel_flags).is_empty());
    let words = match ring.pop_for_test(&mut head) {
        Some(w) => w,
        None => panic!("ring empty"),
    };
    assert_eq!(words[0], t5, "a panic is a bare ticket");
    assert!(matches!(handle.take(t5), Ok(JobResult::Panic { .. })));

    handle.close().must("close");
    // The ring outlives the handle for as long as the reader holds it.
    assert_eq!(ring.shared().capacity, 2);
    // SAFETY: the read end is still owned by this test.
    unsafe {
        libc::close(r);
    }
}

/// Stress: the whole completion path — queue, workers, ring, waiting flag
/// and wake tokens — against a reader that follows Go's `ticketReader`
/// (`next` / `waitRing` in handle.go): poll the ring, announce `waiting`,
/// re-check, park on the pipe, count owed tokens. Submitters hold one of
/// `pool_size` permits per job, returned when the reader delivers it, as
/// Go's semaphore does (I4). Every completion must arrive, and none may
/// sit unread behind a parked reader or wait in the queue beside idle
/// workers: the reader parks with a timeout, and a timeout with work
/// outstanding fails the test with the state it found.
#[test]
#[cfg_attr(miri, ignore)]
fn ring_reader_protocol_loses_and_strands_nothing_under_load() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    use std::sync::Condvar;
    use std::sync::atomic::Ordering::SeqCst;
    use std::time::{Duration, Instant};

    for &(pool, jobs, submitters) in &[(1usize, 3000u64, 2usize), (2, 6000, 4), (4, 8000, 8)] {
        let (r, w) = make_pipe();
        // SAFETY: fcntl on a descriptor this test owns.
        unsafe { libc::fcntl(r, libc::F_SETFL, libc::O_NONBLOCK) };
        let handle = match Handle::open(pool as u32, w) {
            Ok(h) => h,
            Err(e) => panic!("open failed: {}", e),
        };
        let ring = match handle.attach_ring() {
            Ok(r) => r,
            Err(e) => panic!("attach failed: {}", e),
        };
        let permits = Arc::new((Mutex::new(pool), Condvar::new()));
        let outstanding: Arc<Mutex<IdMap<u64, Instant>>> = Arc::new(Mutex::new(IdMap::default()));
        let submitted = Arc::new(AtomicU64::new(0));

        let workers: Vec<_> = (0..submitters)
            .map(|s| {
                let handle = Arc::clone(&handle);
                let permits = Arc::clone(&permits);
                let outstanding = Arc::clone(&outstanding);
                let submitted = Arc::clone(&submitted);
                thread::spawn(move || {
                    let mut i = s as u64;
                    loop {
                        let n = submitted.fetch_add(1, SeqCst);
                        if n >= jobs {
                            return;
                        }
                        {
                            let (m, cv) = &*permits;
                            let mut p = lock_recover(m);
                            while *p == 0 {
                                p = cv.wait(p).unwrap_or_else(|e| e.into_inner());
                            }
                            *p -= 1;
                        }
                        i = i
                            .wrapping_mul(6364136223846793005)
                            .wrapping_add(1442695040888963407);
                        // Mostly instant echoes, some 10 ms sleeps, some
                        // results that go through take (no inline flag).
                        let (input, inline): (&[u8], bool) = match (i >> 33) % 20 {
                            0 => (&[9, 1], true),
                            1 => (&[0, 7, 7], false),
                            _ => (&[0, 1], true),
                        };
                        let flags = GUSSET_FLAG_DIAGNOSTIC_ENGINE
                            | if inline {
                                GUSSET_FLAG_INLINE_COMPLETION
                            } else {
                                0
                            };
                        let header = CallHeader {
                            flags,
                            ..Default::default()
                        };
                        let mut out = lock_recover(&outstanding);
                        match handle.submit(header, input, 0) {
                            Ok(t) => {
                                out.insert(t, Instant::now());
                            }
                            Err(e) => panic!("submit failed: {}", e),
                        }
                    }
                })
            })
            .collect();

        // The reader, as in handle.go.
        let mut head = 0u64;
        let mut buf: Vec<u8> = Vec::new();
        let mut overflow_seen = 0u64;
        let mut tokens_owed = 0i64;
        let mut delivered = 0u64;
        let shared = ring.shared();
        let overflow_pending =
            |seen: u64| (shared.overflow.load(SeqCst).wrapping_sub(seen) as i64) > 0;
        let read_now = |buf: &mut Vec<u8>| {
            let mut tmp = [0u8; 512];
            // SAFETY: non-blocking read into a valid stack buffer.
            let n = unsafe { libc::read(r, tmp.as_mut_ptr() as *mut libc::c_void, tmp.len()) };
            if n > 0 {
                buf.extend_from_slice(&tmp[..n as usize]);
            }
        };
        let deliver = |ticket: u64, delivered: &mut u64| {
            if lock_recover(&outstanding).remove(&ticket).is_none() {
                // Taken results are stored; inline ones are not.
                panic!("completion for unknown or duplicate ticket {ticket}");
            }
            let _ = handle.take(ticket);
            *delivered += 1;
            let (m, cv) = &*permits;
            *lock_recover(m) += 1;
            cv.notify_one();
        };
        while delivered < jobs {
            if let Some(words) = ring.pop_for_test(&mut head) {
                deliver(words[0] & !INLINE_RECORD_FLAG, &mut delivered);
                continue;
            }
            // Whole records already read from the pipe.
            if buf.len() >= 8 {
                let w0 = word(&buf);
                let size = if w0 & INLINE_RECORD_FLAG == 0 {
                    8
                } else if buf.len() >= 16 {
                    16 + (word(&buf[8..]) as usize).div_ceil(8) * 8
                } else {
                    usize::MAX
                };
                if buf.len() >= size {
                    buf.drain(..size);
                    if w0 == 0 {
                        tokens_owed = (tokens_owed - 1).max(0);
                    } else {
                        overflow_seen += 1;
                        deliver(w0 & !INLINE_RECORD_FLAG, &mut delivered);
                    }
                    continue;
                }
            }
            if overflow_pending(overflow_seen) || tokens_owed > 0 {
                let before = buf.len();
                read_now(&mut buf);
                if buf.len() != before {
                    continue;
                }
            }
            // waitRing: announce, re-check, park.
            ring.announce_park_for_test();
            let mut popped = None;
            if let Some(words) = ring.pop_for_test(&mut head) {
                popped = Some(words);
            } else if !overflow_pending(overflow_seen) {
                let mut pfd = libc::pollfd {
                    fd: r,
                    events: libc::POLLIN,
                    revents: 0,
                };
                // SAFETY: one valid pollfd.
                let rc = unsafe { libc::poll(&mut pfd, 1, 5000) };
                if rc == 0 {
                    let out = lock_recover(&outstanding);
                    let oldest = out.values().map(|t| t.elapsed()).max();
                    panic!(
                        "pool {pool}: reader parked 5 s with {} job(s) outstanding (oldest {:?}); \
                             ring head ready: {}, waiting={}, overflow={} seen={}, in_flight={}",
                        out.len(),
                        oldest,
                        ring.pop_for_test(&mut head.clone()).is_some(),
                        shared.waiting.load(SeqCst),
                        shared.overflow.load(SeqCst),
                        overflow_seen,
                        handle.in_flight(),
                    );
                }
                read_now(&mut buf);
            }
            if shared.waiting.swap(0, SeqCst) == 0 {
                tokens_owed += 1;
            }
            if let Some(words) = popped {
                deliver(words[0] & !INLINE_RECORD_FLAG, &mut delivered);
            }
            // Nothing outstanding may be older than the slowest job by much.
            let max_age = lock_recover(&outstanding)
                .values()
                .map(|t| t.elapsed())
                .max();
            if let Some(age) = max_age {
                assert!(
                    age < Duration::from_secs(5),
                    "pool {pool}: a job has been outstanding for {age:?}"
                );
            }
        }
        for s in workers {
            if s.join().is_err() {
                panic!("submitter panicked");
            }
        }
        assert!(lock_recover(&outstanding).is_empty());
        handle.close().must("close");
        // SAFETY: the read end is still owned by this test.
        unsafe {
            libc::close(r);
        }
    }
}

/// The ring's overflow counter tells the reader how many records are in
/// the pipe for it. A spill that never reached the pipe must not count.
///
/// `complete` bumped the counter after every spill attempt, including one
/// abandoned because the handle closed while the pipe was full. Go's
/// reader then saw `overflowPending()` true with nothing to read: `next`
/// found no bytes, `waitRing` returned at once on the same check, and the
/// reader spun on non-blocking reads instead of parking, until `close`
/// finally closed the descriptor after joining every worker (unbounded
/// for an engine that never checks its cancel flag).
#[test]
#[cfg_attr(miri, ignore)]
fn overflow_counts_only_spills_that_reached_the_pipe() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    use std::sync::atomic::Ordering::SeqCst;
    let (r, w) = make_pipe();
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {}", e),
    };
    let ring = match handle.attach_ring() {
        Ok(r) => r,
        Err(e) => panic!("attach failed: {}", e),
    };
    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };
    let settle = |h: &Handle| {
        let start = std::time::Instant::now();
        while !lock_recover(&h.cancel_flags).is_empty() {
            assert!(
                start.elapsed() < std::time::Duration::from_secs(10),
                "timed out"
            );
            std::thread::yield_now();
        }
    };
    // Fill the ring (two slots for a pool of one); nobody consumes it.
    for i in 0..2u8 {
        if let Err(e) = handle.submit(header, &[0, i], 0) {
            panic!("submit failed: {}", e);
        }
        settle(&handle);
    }
    assert_eq!(ring.shared().overflow.load(SeqCst), 0);

    // Fill the pipe so a spilled record cannot be written. The write end
    // is non-blocking (open set it), so this stops at EAGAIN.
    let junk = [0u8; 4096];
    for chunk in [4096usize, 1] {
        loop {
            // SAFETY: writing from a valid buffer to a descriptor this
            // test created; the handle has not closed it yet.
            let n = unsafe { libc::write(w, junk.as_ptr() as *const libc::c_void, chunk) };
            if n < 0 {
                break;
            }
        }
    }

    // The third completion finds the ring and the pipe full, and retries.
    if let Err(e) = handle.submit(header, &[0, 2], 0) {
        panic!("submit failed: {}", e);
    }
    std::thread::sleep(std::time::Duration::from_millis(100));
    assert_eq!(
        lock_recover(&handle.cancel_flags).len(),
        1,
        "the worker should still be retrying the spill"
    );

    // Closing abandons the spill: nothing reached the pipe.
    handle.close().must("close");
    assert_eq!(
        ring.shared().overflow.load(SeqCst),
        0,
        "an abandoned spill was counted as a record in the pipe; the reader \
             would poll for it instead of parking"
    );
    // SAFETY: the read end is still owned by this test; close() took the write end.
    unsafe {
        libc::close(r);
    }
}

/// With GUSSET_FLAG_TELEMETRY clear, a real worker completing through the ring
/// must not write the slot's telemetry.
#[test]
#[cfg_attr(miri, ignore)]
fn worker_with_telemetry_flag_clear_leaves_slot_telemetry_untouched() {
    use crate::header::GUSSET_FLAG_INLINE_COMPLETION;
    use crate::pool::ring::SlotTelemetry;

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let ring = handle.attach_ring().must("attach_ring");

    let sentinel = SlotTelemetry {
        queue_delay_ns: 0xDEAD_BEEF_CAFE_BABE,
        exec_ns: 0x1122_3344_5566_7788,
        worker_id: 0xABCD_1234,
        outcome_flags: 0x5678_EF01,
    };
    ring.set_slot_telemetry_sentinel_for_test(0, sentinel);

    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };
    let ticket = handle.submit(header, &[0, 42], 0).must("submit");

    let mut head = 0u64;
    let start = std::time::Instant::now();
    let (words, got) = loop {
        if let Some(pair) = ring.pop_with_telemetry_for_test(&mut head) {
            break pair;
        }
        assert!(
            start.elapsed() < std::time::Duration::from_secs(5),
            "timed out waiting for ring completion"
        );
        std::thread::yield_now();
    };
    assert_eq!(words[0] & !INLINE_RECORD_FLAG, ticket);
    assert_eq!(
        got, sentinel,
        "worker must not write slot telemetry when GUSSET_FLAG_TELEMETRY is clear"
    );

    handle.close().must("close");
    // SAFETY: the read end is still owned by this test; close() took the write end.
    unsafe {
        libc::close(r);
    }
}

/// With GUSSET_FLAG_TELEMETRY set, a real worker writes queue_delay_ns,
/// exec_ns, worker_id, and outcome_flags into the slot.
#[test]
#[cfg_attr(miri, ignore)]
fn worker_with_telemetry_flag_set_populates_slot_telemetry() {
    use crate::header::{GUSSET_FLAG_INLINE_COMPLETION, GUSSET_FLAG_TELEMETRY};
    use crate::pool::ring::{
        SlotTelemetry, TELEMETRY_OUTCOME_ERR, TELEMETRY_OUTCOME_INLINE, TELEMETRY_OUTCOME_OK,
        TELEMETRY_OUTCOME_PANIC,
    };

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let ring = handle.attach_ring().must("attach_ring");

    let sentinel = SlotTelemetry {
        queue_delay_ns: u64::MAX,
        exec_ns: u64::MAX,
        worker_id: u32::MAX,
        outcome_flags: u32::MAX,
    };
    ring.set_slot_telemetry_sentinel_for_test(0, sentinel);

    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE
            | GUSSET_FLAG_INLINE_COMPLETION
            | GUSSET_FLAG_TELEMETRY,
        ..Default::default()
    };
    // Diagnostic mode 0 = echo (small inline success).
    let ticket_ok = handle.submit(header, &[0, 7], 0).must("submit ok");

    let mut head = 0u64;
    let start = std::time::Instant::now();
    let (words, tel_ok) = loop {
        if let Some(pair) = ring.pop_with_telemetry_for_test(&mut head) {
            break pair;
        }
        assert!(start.elapsed() < std::time::Duration::from_secs(5));
        std::thread::yield_now();
    };
    assert_eq!(words[0] & !INLINE_RECORD_FLAG, ticket_ok);
    assert_ne!(tel_ok.queue_delay_ns, u64::MAX);
    assert_ne!(tel_ok.exec_ns, u64::MAX);
    assert_eq!(tel_ok.worker_id, 0);
    assert_eq!(
        tel_ok.outcome_flags,
        TELEMETRY_OUTCOME_OK | TELEMETRY_OUTCOME_INLINE
    );

    // Unregistered nonzero opcode returns Err (non-inline, stored for take).
    let err_header = CallHeader {
        flags: GUSSET_FLAG_TELEMETRY,
        reserved: 99_999,
        ..Default::default()
    };
    let ticket_err = handle.submit(err_header, &[0], 0).must("submit err");
    let start = std::time::Instant::now();
    let (words_err, tel_err) = loop {
        if let Some(pair) = ring.pop_with_telemetry_for_test(&mut head) {
            break pair;
        }
        assert!(start.elapsed() < std::time::Duration::from_secs(5));
        std::thread::yield_now();
    };
    assert_eq!(words_err[0], ticket_err);
    assert_eq!(tel_err.worker_id, 0);
    assert_eq!(tel_err.outcome_flags, TELEMETRY_OUTCOME_ERR);

    // Diagnostic mode 1 = plain panic (non-inline, poisons handle).
    let ticket_panic = handle.submit(header, &[1], 0).must("submit panic");
    let start = std::time::Instant::now();
    let (words_panic, tel_panic) = loop {
        if let Some(pair) = ring.pop_with_telemetry_for_test(&mut head) {
            break pair;
        }
        assert!(start.elapsed() < std::time::Duration::from_secs(5));
        std::thread::yield_now();
    };
    assert_eq!(words_panic[0], ticket_panic);
    assert_eq!(tel_panic.worker_id, 0);
    assert_eq!(tel_panic.outcome_flags, TELEMETRY_OUTCOME_PANIC);

    handle.close().must("close");
    // SAFETY: the read end is still owned by this test; close() took the write end.
    unsafe {
        libc::close(r);
    }
}

/// Submits one telemetry-flagged job to a fresh one-worker handle whose slots
/// hold another job's telemetry, and returns what the reader would then see.
fn telemetry_of_one_job(trace_id: [u8; 16], input: &[u8]) -> crate::pool::ring::SlotTelemetry {
    use crate::header::{GUSSET_FLAG_INLINE_COMPLETION, GUSSET_FLAG_TELEMETRY};
    use crate::pool::ring::SlotTelemetry;

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let ring = handle.attach_ring().must("attach_ring");
    let stale = SlotTelemetry {
        queue_delay_ns: u64::MAX,
        exec_ns: u64::MAX,
        worker_id: u32::MAX,
        outcome_flags: u32::MAX,
    };
    for slot in 0..ring.shared().capacity as usize {
        ring.set_slot_telemetry_sentinel_for_test(slot, stale);
    }
    let header = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE
            | GUSSET_FLAG_INLINE_COMPLETION
            | GUSSET_FLAG_TELEMETRY,
        trace_id,
        ..Default::default()
    };
    let (id, _) = handle.buf_from_bytes(input).must("buf_from_bytes");
    let ticket = handle.submit(header, &[], id).must("submit");
    let mut head = 0u64;
    let start = std::time::Instant::now();
    let (words, got) = loop {
        if let Some(pair) = ring.pop_with_telemetry_for_test(&mut head) {
            break pair;
        }
        assert!(
            start.elapsed() < std::time::Duration::from_secs(30),
            "timed out waiting for the completion"
        );
        std::thread::yield_now();
    };
    assert_eq!(words[0] & !INLINE_RECORD_FLAG, ticket);
    handle.close().must("close");
    // SAFETY: the read end is still owned by this test; close() took the write end.
    unsafe {
        libc::close(r);
    }
    got
}

/// The worker returns bytes, and storing them makes a large result a buffer.
/// The outcome names what was announced, not what the engine returned.
#[test]
#[cfg_attr(miri, ignore)]
fn telemetry_outcome_names_the_announced_result() {
    use crate::pool::ring::TELEMETRY_OUTCOME_BUFFER;

    let got = telemetry_of_one_job([0; 16], &vec![0u8; crate::pool::MAX_INLINE_INPUT + 1]);
    assert_eq!(got.outcome_flags, TELEMETRY_OUTCOME_BUFFER);
}

/// A fault on the worker's delivery path completes the ticket from a panic
/// guard. That completion must carry telemetry too: the reader takes whatever
/// the slot holds, which is otherwise the previous job's.
#[test]
#[cfg_attr(miri, ignore)]
fn telemetry_survives_every_delivery_fault() {
    use super::{COMPLETE_PANIC_TRACE, DELIVER_PRE_COMPLETE_PANIC_TRACE, POST_ENGINE_PANIC_TRACE};
    use crate::pool::ring::TELEMETRY_OUTCOME_PANIC;

    for trace in [
        COMPLETE_PANIC_TRACE,
        DELIVER_PRE_COMPLETE_PANIC_TRACE,
        POST_ENGINE_PANIC_TRACE,
    ] {
        let got = telemetry_of_one_job(trace, &[0, 7]);
        let name = String::from_utf8_lossy(&trace);
        assert_eq!(got.outcome_flags, TELEMETRY_OUTCOME_PANIC, "{name}");
        assert_eq!(got.worker_id, 0, "{name}");
        assert_ne!(got.exec_ns, u64::MAX, "{name}: a stale slot was reported");
        assert_ne!(
            got.queue_delay_ns,
            u64::MAX,
            "{name}: a stale slot was reported"
        );
    }
}

/// GUSSET_FLAG_INLINE_ERROR: typed errors up to INLINE_RESULT_MAX bytes arrive
/// inline with domain_code in the high 32 bits of word 1 and are never stored;
/// 49-byte errors, hosts without GUSSET_FLAG_INLINE_ERROR, cancellations, and
/// panics fall back to bare tickets and `handle.take`.
#[test]
#[cfg_attr(miri, ignore)]
fn inline_error_records_carry_small_typed_errors_and_preserve_large_ones() {
    use crate::header::{GUSSET_FLAG_INLINE_COMPLETION, GUSSET_FLAG_INLINE_ERROR};
    use crate::pool::{INLINE_ERROR_FLAG, JobError};

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    assert!(
        handle.inline_ok,
        "a 1-worker pool always fits inline records"
    );

    let inline_err_hdr = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE
            | GUSSET_FLAG_INLINE_COMPLETION
            | GUSSET_FLAG_INLINE_ERROR,
        ..Default::default()
    };
    let no_inline_err_hdr = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_COMPLETION,
        ..Default::default()
    };

    let typed_error = |code: u32, msg: &str| -> Vec<u8> {
        let mut v = Vec::with_capacity(5 + msg.len());
        v.push(20); // DIAG_MODE_TYPED_ERROR
        v.extend_from_slice(&code.to_le_bytes());
        v.extend_from_slice(msg.as_bytes());
        v
    };

    for (idx, len) in [0usize, 1, 7, 8, 9, 32, INLINE_RESULT_MAX]
        .into_iter()
        .enumerate()
    {
        let code = 100 + idx as u32;
        let msg = "e".repeat(len);
        let input = typed_error(code, &msg);
        let ticket = handle.submit(inline_err_hdr, &input, 0).must("submit");
        let head = read_exact_fd(r, 16);
        assert_eq!(
            word(&head),
            ticket | INLINE_RECORD_FLAG | INLINE_ERROR_FLAG,
            "len {len}"
        );
        let meta = word(&head[8..]);
        assert_eq!((meta >> 32) as u32, code, "domain_code len {len}");
        assert_eq!((meta & 0xFFFF_FFFF) as usize, len, "msg len {len}");
        let padded = len.div_ceil(8) * 8;
        if padded > 0 {
            let body = read_exact_fd(r, padded);
            assert_eq!(&body[..len], msg.as_bytes(), "body len {len}");
            assert!(body[len..].iter().all(|&b| b == 0), "padding is zeroed");
        }
        assert!(
            handle.take(ticket).is_err(),
            "inline error must not be stored"
        );
    }

    // 49 bytes (one byte over INLINE_RESULT_MAX): bare ticket + take preserves domain_code.
    let big_msg = "x".repeat(INLINE_RESULT_MAX + 1);
    let big_input = typed_error(4242, &big_msg);
    let t_big = handle
        .submit(inline_err_hdr, &big_input, 0)
        .must("submit big");
    assert_eq!(word(&read_exact_fd(r, 8)), t_big, "49B error must be bare");
    match handle.take(t_big).must("take big") {
        JobResult::Err(err) => assert_eq!(err, JobError::new(4242, big_msg)),
        other => panic!("expected JobResult::Err, got {other:?}"),
    }

    // Host without GUSSET_FLAG_INLINE_ERROR gets a bare ticket even for a 16B error.
    let small_input = typed_error(77, "legacy host err!");
    let t_legacy = handle
        .submit(no_inline_err_hdr, &small_input, 0)
        .must("submit legacy");
    assert_eq!(
        word(&read_exact_fd(r, 8)),
        t_legacy,
        "host without GUSSET_FLAG_INLINE_ERROR must receive bare ticket"
    );
    match handle.take(t_legacy).must("take legacy") {
        JobResult::Err(err) => assert_eq!(err, JobError::new(77, "legacy host err!")),
        other => panic!("expected JobResult::Err, got {other:?}"),
    }

    // Cooperative cancellation travels as an inline cancel tag (without
    // INLINE_ERROR_FLAG) when GUSSET_FLAG_INLINE_COMPLETION is set, and stays
    // a bare ticket when only GUSSET_FLAG_INLINE_ERROR is set.
    let t_cancel = handle
        .submit(inline_err_hdr, &[5, 50], 0)
        .must("submit cancel");
    handle.cancel(t_cancel);
    let cancel_head = read_exact_fd(r, 16);
    assert_eq!(
        word(&cancel_head),
        t_cancel | INLINE_RECORD_FLAG,
        "cancellation with GUSSET_FLAG_INLINE_COMPLETION must be an inline cancel record"
    );
    assert_eq!(
        word(&cancel_head[8..]),
        crate::pool::INLINE_CANCEL_EXPLICIT,
        "cancellation tag must be INLINE_CANCEL_EXPLICIT"
    );
    assert!(
        handle.take(t_cancel).is_err(),
        "inline cancellation must not be stored"
    );

    let only_inline_err_hdr = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | GUSSET_FLAG_INLINE_ERROR,
        ..Default::default()
    };
    let t_cancel_bare = handle
        .submit(only_inline_err_hdr, &[5, 50], 0)
        .must("submit bare cancel");
    handle.cancel(t_cancel_bare);
    assert_eq!(
        word(&read_exact_fd(r, 8)),
        t_cancel_bare,
        "cancellation without GUSSET_FLAG_INLINE_COMPLETION must be a bare ticket"
    );
    assert!(matches!(
        handle.take(t_cancel_bare).must("take bare cancel"),
        JobResult::Cancelled(_)
    ));

    // Panic stays a bare ticket even with GUSSET_FLAG_INLINE_ERROR (last: poisons handle).
    let t_panic = handle.submit(inline_err_hdr, &[1], 0).must("submit panic");
    assert_eq!(
        word(&read_exact_fd(r, 8)),
        t_panic,
        "panic must be a bare ticket"
    );
    assert!(matches!(
        handle.take(t_panic).must("take panic"),
        JobResult::Panic { .. }
    ));

    handle.close().must("close");
    // SAFETY: the read end is still owned by this test.
    unsafe {
        libc::close(r);
    }
}
