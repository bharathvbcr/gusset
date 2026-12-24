//! Integration tests for native async dispatch (`AsyncSpawner`, `register_async_engine`),
//! `JobContext::{deadline, remaining, cancelled}`, panic containment in async `poll`,
//! and pull-based stream lifecycle (`stream_open`, `stream_next`, `stream_close`,
//! `Handle::cancel_all`, `Handle::close`, and `gusset_shutdown`).

use gusset::header::{CallHeader, CancelReason, GUSSET_FLAG_DIAGNOSTIC_ENGINE};
use gusset::pool::{
    clear_engine_handlers, register_async_engine, register_async_stream_engine,
    register_stream_engine, AsyncJobStream, AsyncSpawner, Handle, JobOutput, JobResult, JobStream,
};
use gusset::JobContext;
use std::future::Future;
use std::os::fd::RawFd;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll, Wake, Waker};
use std::time::{Duration, Instant};

static TEST_LOCK: Mutex<()> = Mutex::new(());

fn pipe_fds() -> (RawFd, RawFd) {
    let mut fds = [0i32; 2];
    // SAFETY: `fds` is a valid two-element array of `i32` for `pipe(2)` to populate.
    #[allow(unsafe_code)]
    let rc = unsafe { libc::pipe(fds.as_mut_ptr()) };
    assert_eq!(rc, 0, "pipe(2) failed");
    (fds[0], fds[1])
}

fn close_fd(fd: RawFd) {
    // SAFETY: `fd` is a live file descriptor created by `pipe_fds` and closed once.
    #[allow(unsafe_code)]
    unsafe {
        libc::close(fd);
    }
}

fn read_ticket(read_fd: RawFd) -> u64 {
    let mut buf = [0u8; 8];
    let mut got = 0;
    while got < 8 {
        // SAFETY: `buf[got..]` is valid for writing `8 - got` bytes from `read_fd`.
        #[allow(unsafe_code)]
        let n = unsafe {
            libc::read(
                read_fd,
                buf[got..].as_mut_ptr() as *mut libc::c_void,
                8 - got,
            )
        };
        assert!(n > 0, "pipe read failed or EOF before ticket");
        got += n as usize;
    }
    u64::from_ne_bytes(buf)
}

/// Minimal pure-std thread-per-task spawner for unit testing `AsyncSpawner`
/// without any Tokio dependency.
struct MiniSpawner;

struct ThreadWaker(std::thread::Thread);

impl Wake for ThreadWaker {
    fn wake(self: Arc<Self>) {
        self.0.unpark();
    }
    fn wake_by_ref(self: &Arc<Self>) {
        self.0.unpark();
    }
}

impl AsyncSpawner for MiniSpawner {
    fn spawn(&self, mut fut: Pin<Box<dyn Future<Output = ()> + Send + 'static>>) {
        let _ = std::thread::Builder::new()
            .name("gusset-async-test".to_string())
            .spawn(move || {
                let waker = Waker::from(Arc::new(ThreadWaker(std::thread::current())));
                let mut cx = Context::from_waker(&waker);
                loop {
                    match fut.as_mut().poll(&mut cx) {
                        Poll::Ready(()) => break,
                        Poll::Pending => std::thread::park_timeout(Duration::from_millis(20)),
                    }
                }
            });
    }
}

#[test]
fn async_engine_supports_cancelled_and_deadline_without_blocking_workers() {
    let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    clear_engine_handlers();

    let spawner: Arc<dyn AsyncSpawner> = Arc::new(MiniSpawner);
    let op_wait_cancel: u32 = 4101;
    let res = register_async_engine(
        op_wait_cancel,
        Arc::clone(&spawner),
        |ctx, input| async move {
            assert!(
                ctx.deadline().is_some(),
                "expected deadline from timeout_ns"
            );
            assert!(ctx.remaining().is_some(), "expected remaining duration");
            if input == b"echo" {
                return Ok(JobOutput::Bytes(b"async-ok".to_vec()));
            }
            let reason = ctx.cancelled().await;
            Err(format!("cancelled via future: {:?}", reason))
        },
    );
    assert!(res.is_ok(), "register_async_engine failed: {:?}", res);

    let (rfd, wfd) = pipe_fds();
    let handle = match Handle::open(2, wfd) {
        Ok(h) => h,
        Err(e) => panic!("Handle::open failed: {}", e),
    };

    // 1. Echo succeeds.
    let hdr = CallHeader {
        reserved: op_wait_cancel,
        timeout_ns: Duration::from_secs(5).as_nanos() as u64,
        ..CallHeader::default()
    };
    let ticket = match handle.submit(hdr, b"echo", 0) {
        Ok(t) => t,
        Err(e) => panic!("submit echo failed: {}", e),
    };
    let done = read_ticket(rfd);
    assert_eq!(done, ticket);
    match handle.take(ticket) {
        Ok(JobResult::Ok(bytes)) => assert_eq!(bytes, b"async-ok"),
        other => panic!("expected Ok(async-ok), got {:?}", other),
    }

    // 2. Submit 16 concurrent waiting futures on a 2-worker pool, then cancel all.
    let mut tickets = Vec::with_capacity(16);
    for _ in 0..16 {
        let h2 = CallHeader {
            reserved: op_wait_cancel,
            timeout_ns: Duration::from_secs(30).as_nanos() as u64,
            ..CallHeader::default()
        };
        let t = match handle.submit(h2, b"wait", 0) {
            Ok(t) => t,
            Err(e) => panic!("submit wait failed: {}", e),
        };
        tickets.push(t);
    }

    // Give workers a brief moment to spawn all 16 onto MiniSpawner.
    std::thread::sleep(Duration::from_millis(20));

    let cancel_start = Instant::now();
    for &t in &tickets {
        let _ = handle.cancel(t);
    }

    let mut collected = 0;
    while collected < tickets.len() {
        let done_t = read_ticket(rfd);
        match handle.take(done_t) {
            Ok(JobResult::Cancelled(CancelReason::Explicit)) => {}
            other => panic!("expected Cancelled(Explicit), got {:?}", other),
        }
        collected += 1;
    }
    assert!(
        cancel_start.elapsed() < Duration::from_secs(2),
        "cancellation of 16 async futures took too long: {:?}",
        cancel_start.elapsed()
    );

    assert!(handle.close().is_ok());
    close_fd(rfd);
    clear_engine_handlers();
}

struct PendingOnceThenPanic {
    polled: bool,
}

impl Future for PendingOnceThenPanic {
    type Output = Result<JobOutput, String>;

    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Self::Output> {
        if !self.polled {
            self.polled = true;
            cx.waker().wake_by_ref();
            return Poll::Pending;
        }
        panic!("async poll boom");
    }
}

struct DropTrackedStream {
    dropped: Arc<AtomicBool>,
    emitted: usize,
}

impl Drop for DropTrackedStream {
    fn drop(&mut self) {
        self.dropped.store(true, Ordering::Release);
    }
}

impl JobStream for DropTrackedStream {
    fn next(&mut self, _ctx: &JobContext) -> Result<Option<JobOutput>, String> {
        if self.emitted >= 3 {
            return Ok(None);
        }
        self.emitted += 1;
        Ok(Some(JobOutput::Bytes(vec![self.emitted as u8; 8])))
    }
}

#[test]
fn async_poll_panic_poisons_handle_and_drops_active_streams() {
    let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    clear_engine_handlers();

    let spawner: Arc<dyn AsyncSpawner> = Arc::new(MiniSpawner);
    let op_panic: u32 = 4102;
    let op_stream: u32 = 4103;

    let dropped = Arc::new(AtomicBool::new(false));
    let dropped_clone = Arc::clone(&dropped);

    assert!(
        register_async_engine(op_panic, spawner, |_ctx, _in| PendingOnceThenPanic {
            polled: false,
        })
        .is_ok()
    );
    assert!(register_stream_engine(op_stream, move |_ctx, _in| {
        Ok(DropTrackedStream {
            dropped: Arc::clone(&dropped_clone),
            emitted: 0,
        })
    })
    .is_ok());

    let (rfd, wfd) = pipe_fds();
    let handle = match Handle::open(2, wfd) {
        Ok(h) => h,
        Err(e) => panic!("Handle::open failed: {}", e),
    };

    // Open a live stream before triggering the async poll panic.
    let shdr = CallHeader {
        reserved: op_stream,
        ..CallHeader::default()
    };
    let stream_id = match handle.stream_open(shdr, &[], 0) {
        Ok(id) => id,
        Err(e) => panic!("stream_open failed: {}", e),
    };
    assert_eq!(handle.active_streams(), 1);
    assert!(!dropped.load(Ordering::Acquire));

    // Trigger async poll panic.
    let phdr = CallHeader {
        reserved: op_panic,
        ..CallHeader::default()
    };
    let ticket = match handle.submit(phdr, &[], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit panic job failed: {}", e),
    };
    let done = read_ticket(rfd);
    assert_eq!(done, ticket);
    match handle.take(ticket) {
        Ok(JobResult::Panic { msg, .. }) => {
            assert!(
                msg.contains("async poll boom"),
                "unexpected panic msg: {}",
                msg
            );
        }
        other => panic!("expected Panic, got {:?}", other),
    }

    assert!(
        handle.is_poisoned(),
        "handle must be poisoned after async poll panic"
    );
    assert_eq!(
        handle.active_streams(),
        0,
        "active streams must be cleared on poison"
    );
    assert!(
        dropped.load(Ordering::Acquire),
        "live stream must be dropped on async poll panic"
    );
    assert!(handle.stream_next(stream_id, shdr).is_err());

    assert!(handle.close().is_ok());
    close_fd(rfd);
    clear_engine_handlers();
}

struct AsyncChunkStream {
    remaining: usize,
    dropped: Arc<AtomicUsize>,
}

impl Drop for AsyncChunkStream {
    fn drop(&mut self) {
        self.dropped.fetch_add(1, Ordering::AcqRel);
    }
}

impl AsyncJobStream for AsyncChunkStream {
    fn poll_next(
        mut self: Pin<&mut Self>,
        _cx: &mut Context<'_>,
        ctx: &JobContext,
    ) -> Poll<Result<Option<JobOutput>, String>> {
        if let Err(r) = ctx.check() {
            return Poll::Ready(Err(String::from(r)));
        }
        if self.remaining == 0 {
            return Poll::Ready(Ok(None));
        }
        self.remaining -= 1;
        Poll::Ready(Ok(Some(JobOutput::Bytes(b"chunk".to_vec()))))
    }
}

#[test]
fn async_stream_lifecycle_and_close_waits_for_detached_async() {
    let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    clear_engine_handlers();

    let spawner: Arc<dyn AsyncSpawner> = Arc::new(MiniSpawner);
    let op_astream: u32 = 4104;
    let drop_count = Arc::new(AtomicUsize::new(0));
    let drop_clone = Arc::clone(&drop_count);

    assert!(
        register_async_stream_engine(op_astream, Arc::clone(&spawner), move |_ctx, _in| {
            Ok(AsyncChunkStream {
                remaining: 2,
                dropped: Arc::clone(&drop_clone),
            })
        })
        .is_ok()
    );

    let (rfd, wfd) = pipe_fds();
    let handle = match Handle::open(2, wfd) {
        Ok(h) => h,
        Err(e) => panic!("Handle::open failed: {}", e),
    };

    let hdr = CallHeader {
        reserved: op_astream,
        ..CallHeader::default()
    };
    let sid = match handle.stream_open(hdr, &[], 0) {
        Ok(id) => id,
        Err(e) => panic!("stream_open failed: {}", e),
    };

    for expected in [true, true, false] {
        let t = match handle.stream_next(sid, hdr) {
            Ok(t) => t,
            Err(e) => panic!("stream_next failed: {}", e),
        };
        assert_eq!(read_ticket(rfd), t);
        match handle.take(t) {
            Ok(JobResult::Ok(b)) if expected => assert_eq!(b, b"chunk"),
            Ok(JobResult::StreamEof) if !expected => {}
            other => panic!(
                "unexpected stream result (expected={}): {:?}",
                expected, other
            ),
        }
    }
    assert_eq!(handle.active_streams(), 0);
    assert_eq!(drop_count.load(Ordering::Acquire), 1);

    // Open a second stream and close the handle without closing the stream first.
    let _sid2 = match handle.stream_open(hdr, &[], 0) {
        Ok(id) => id,
        Err(e) => panic!("second stream_open failed: {}", e),
    };
    assert_eq!(handle.active_streams(), 1);

    // Also submit a diagnostic async sleep job (mode 19, 10s) to verify Handle::close
    // cancels and waits for detached async completions cleanly.
    let diag_hdr = CallHeader {
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE,
        ..CallHeader::default()
    };
    let mut payload = [0u8; 5];
    payload[0] = 19;
    payload[1..5].copy_from_slice(&10_000u32.to_le_bytes());
    let _t = match handle.submit(diag_hdr, &payload, 0) {
        Ok(t) => t,
        Err(e) => panic!("submit diag async sleep failed: {}", e),
    };
    std::thread::sleep(Duration::from_millis(15));

    let close_start = Instant::now();
    assert!(handle.close().is_ok());
    assert!(
        close_start.elapsed() < Duration::from_secs(2),
        "Handle::close took too long waiting for cancelled async job"
    );
    assert_eq!(handle.active_streams(), 0);
    assert_eq!(drop_count.load(Ordering::Acquire), 2);

    close_fd(rfd);
    clear_engine_handlers();
}
