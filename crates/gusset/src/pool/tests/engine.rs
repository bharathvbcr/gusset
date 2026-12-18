use super::{make_pipe, read_ticket, Must, REGISTRY_TEST_LOCK};
use crate::header::CallHeader;
use crate::pool::{
    clear_engine_handlers, has_engine_handler, lock_recover, register_engine, Handle, JobResult,
};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread;

/// Opcode 0 never reaches the registry. Registering it must fail, and the
/// handler must not become the one opcode 0 actually runs.
#[test]
#[cfg_attr(miri, ignore)]
fn register_engine_rejects_opcode_zero() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    let marker = Arc::new(AtomicBool::new(false));
    let seen = Arc::clone(&marker);
    let err = match register_engine(0, move |_ctx, _input: &[u8]| {
        seen.store(true, Ordering::Release);
        Ok(Vec::<u8>::new())
    }) {
        Ok(()) => panic!("opcode 0 was reported as registered"),
        Err(e) => e,
    };
    assert!(
        err.contains("opcode 0"),
        "refusal must name opcode 0, got: {err}"
    );

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader::default();
    let ticket = handle.submit(header, b"nope", 0).must("submit");
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take") {
        JobResult::Err(err) => assert!(
            err.to_string().contains("no engine handler registered"),
            "opcode 0 must not run the refused handler, got: {err}"
        ),
        other => panic!("opcode 0 ran a handler: {other:?}"),
    }
    assert!(
        !marker.load(Ordering::Acquire),
        "the refused opcode-0 handler ran"
    );
    handle.close().must("close");
    unsafe {
        libc::close(r);
    }
}

/// A second `register_engine` for the same opcode must not replace the first.
#[test]
#[cfg_attr(miri, ignore)]
fn register_engine_does_not_overwrite_an_opcode() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9301;
    // A previous run of this test in the same process (no process-per-test)
    // already holds the opcode. `clear_engine_handlers` is the documented
    // replacement, and this lock keeps that from racing other tests.
    clear_engine_handlers();
    register_engine(OPCODE, |_ctx, _input: &[u8]| Ok(vec![1u8])).must("first");
    let second = register_engine(OPCODE, |_ctx, _input: &[u8]| Ok(vec![2u8]));
    match second {
        Ok(()) => panic!("the second registration replaced the first"),
        Err(e) => assert!(e.contains("already registered"), "got: {e}"),
    }

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    let ticket = handle.submit(header, b"x", 0).must("submit");
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take") {
        JobResult::Ok(bytes) => assert_eq!(bytes, vec![1], "the first handler must still run"),
        other => panic!("unexpected result: {other:?}"),
    }
    handle.close().must("close");
    unsafe {
        libc::close(r);
    }
}

/// Poison is per handle. The engine hook is process-global and stays
/// installed; a second handle still runs it. Clearing the hook (the
/// existing API) drops that state, and the next handle does not work
/// until the adopter registers again. The poisoned handle stays poisoned.
#[test]
#[cfg_attr(miri, ignore)]
fn a_panic_poisons_one_handle_and_leaves_the_global_engine() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9303;
    clear_engine_handlers();
    register_engine(OPCODE, |_ctx, input: &[u8]| {
        if input == b"poison-this-handle" {
            panic!("adopter engine fault");
        }
        Ok(input.to_vec())
    })
    .must("register");

    let (r1, w1) = make_pipe();
    let poisoned = Handle::open(1, w1).must("open poisoned");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    let ticket = poisoned
        .submit(header, b"poison-this-handle", 0)
        .must("submit");
    assert_eq!(read_ticket(r1), ticket);
    assert!(
        matches!(poisoned.take(ticket).must("take"), JobResult::Panic { .. }),
        "the engine panic must come back as a panic result"
    );
    assert!(
        poisoned.is_poisoned(),
        "the panicking handle must be poisoned"
    );
    assert!(
        has_engine_handler(),
        "the process-global engine must still be installed after a handle is poisoned"
    );

    let (r2, w2) = make_pipe();
    let live = Handle::open(1, w2).must("open live");
    let ticket = live.submit(header, b"still-here", 0).must("submit live");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take live") {
        JobResult::Ok(bytes) => assert_eq!(bytes, b"still-here"),
        other => {
            panic!("the global engine did not survive the other handle's panic: {other:?}")
        }
    }

    clear_engine_handlers();
    assert!(
        !has_engine_handler(),
        "clear_engine_handlers must drop the hook the adopter installed"
    );
    let ticket = live.submit(header, b"again", 0).must("submit after clear");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take after clear") {
        JobResult::Err(err) => assert!(
            err.to_string().contains("no engine handler registered"),
            "the adopter must reinstall explicitly, got: {err}"
        ),
        other => panic!("cleared engine still ran: {other:?}"),
    }

    register_engine(OPCODE, |_ctx, input: &[u8]| Ok(input.to_vec())).must("reinstall");
    let ticket = live.submit(header, b"back", 0).must("submit reinstalled");
    assert_eq!(read_ticket(r2), ticket);
    match live.take(ticket).must("take reinstalled") {
        JobResult::Ok(bytes) => assert_eq!(bytes, b"back"),
        other => panic!("reinstalled engine did not run: {other:?}"),
    }
    match poisoned.submit(header, b"no", 0) {
        Err(e) => assert!(e.contains("poisoned"), "got: {e}"),
        Ok(t) => panic!("poisoned handle accepted ticket {t}"),
    }

    poisoned.close().must("close poisoned");
    live.close().must("close live");
    unsafe {
        libc::close(r1);
        libc::close(r2);
    }
}

/// `close` must return while a worker is still inside an engine that
/// ignores cancellation, and must not report that the join succeeded.
#[test]
#[cfg_attr(miri, ignore)]
fn close_returns_while_a_worker_ignores_cancel() {
    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9302;
    clear_engine_handlers();
    let entered = Arc::new(AtomicBool::new(false));
    let release = Arc::new(AtomicBool::new(false));
    let entered_c = Arc::clone(&entered);
    let release_c = Arc::clone(&release);
    register_engine(OPCODE, move |_ctx, _input: &[u8]| {
        entered_c.store(true, Ordering::Release);
        while !release_c.load(Ordering::Acquire) {
            thread::sleep(std::time::Duration::from_millis(10));
        }
        Ok(Vec::<u8>::new())
    })
    .must("register");

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");
    let header = CallHeader {
        reserved: OPCODE,
        ..Default::default()
    };
    handle.submit(header, b"stuck", 0).must("submit");
    let started = std::time::Instant::now();
    while !entered.load(Ordering::Acquire) {
        assert!(
            started.elapsed() < std::time::Duration::from_secs(2),
            "the engine never started"
        );
        thread::sleep(std::time::Duration::from_millis(5));
    }

    let closing = Arc::clone(&handle);
    let (tx, rx) = std::sync::mpsc::channel();
    thread::spawn(move || {
        let _ = tx.send(closing.close_within(std::time::Duration::from_millis(200)));
    });
    let outcome = rx.recv_timeout(std::time::Duration::from_secs(2));
    // Unblock the worker even when close failed to return, so this test
    // cannot leave a thread behind for the rest of the binary.
    release.store(true, Ordering::Release);
    match outcome {
        Ok(Err(msg)) => assert!(
            msg.contains("workers still running"),
            "close must report the expired budget, got: {msg}"
        ),
        Ok(Ok(())) => panic!("close joined a worker that was still inside the engine"),
        Err(_) => panic!("close did not return within 2s; the join is unbounded"),
    }

    let settle = std::time::Instant::now();
    while handle.in_flight() != 0 && settle.elapsed() < std::time::Duration::from_secs(2) {
        thread::sleep(std::time::Duration::from_millis(10));
    }
    handle.close().must("second close");
    unsafe {
        libc::close(r);
    }
}

/// `JobError` conversions and `register_typed_engine` / `set_typed_engine_handler`
/// preserve both structured binary payloads (with NUL and invalid UTF-8 bytes)
/// and UTF-8 messages with domain codes across `Handle::take` and inline records.
#[test]
#[cfg_attr(miri, ignore)]
fn typed_engine_binary_payload_and_inline_error_round_trip() {
    use crate::header::GUSSET_FLAG_INLINE_ERROR;
    use crate::pool::{
        register_typed_engine, set_typed_engine_handler, CancelReason, JobError, INLINE_ERROR_FLAG,
        INLINE_ERROR_PAYLOAD_BIT,
    };

    // Verify JobError conversions and safe Display.
    let from_str: JobError = "plain error".to_string().into();
    assert_eq!(from_str.domain_code(), 0);
    assert!(!from_str.is_payload());
    assert_eq!(from_str.to_string(), "plain error");

    let from_cancel: JobError = CancelReason::DeadlineExceeded.into();
    assert_eq!(from_cancel.domain_code(), 0);
    assert!(!from_cancel.is_payload());
    assert_eq!(
        from_cancel.to_string(),
        CancelReason::DeadlineExceeded.to_string()
    );

    let bin = JobError::payload(42, vec![0x00, 0xff, 0xfe, 0x80, b'X']);
    assert_eq!(bin.domain_code(), 42);
    assert!(bin.is_payload());
    assert_eq!(bin.as_bytes(), &[0x00, 0xff, 0xfe, 0x80, b'X']);
    let disp = bin.to_string();
    assert!(disp.contains("42"), "Display missing domain_code: {disp}");
    assert!(disp.contains("5 bytes"), "Display missing length: {disp}");
    assert!(!disp.contains('X'), "Display leaked payload byte: {disp}");

    struct CustomErr {
        code: u32,
        bytes: Vec<u8>,
    }
    impl From<CustomErr> for JobError {
        fn from(e: CustomErr) -> Self {
            JobError::payload(e.code, e.bytes)
        }
    }

    let _registry = lock_recover(&REGISTRY_TEST_LOCK);
    const OPCODE: u32 = 9310;
    clear_engine_handlers();
    set_typed_engine_handler(|_ctx, input: &[u8]| -> Result<Vec<u8>, CustomErr> {
        Err(CustomErr {
            code: 99,
            bytes: input.to_vec(),
        })
    });
    register_typed_engine(OPCODE, |_ctx, input: &[u8]| -> Result<Vec<u8>, CustomErr> {
        Err(CustomErr {
            code: 777,
            bytes: input.to_vec(),
        })
    })
    .must("register_typed_engine");

    let (r, w) = make_pipe();
    let handle = Handle::open(1, w).must("open");

    // 1. Bare ticket (no GUSSET_FLAG_INLINE_ERROR) -> take() returns JobError::Payload.
    let payload = vec![0x00, 0xff, 0xfe, 0x80, 0xc0, 0x00];
    let ticket = handle
        .submit(
            CallHeader {
                reserved: OPCODE,
                ..Default::default()
            },
            &payload,
            0,
        )
        .must("submit bare");
    assert_eq!(read_ticket(r), ticket);
    match handle.take(ticket).must("take bare") {
        JobResult::Err(JobError::Payload {
            domain_code,
            payload: got,
        }) => {
            assert_eq!(domain_code, 777);
            assert_eq!(got, payload);
        }
        other => panic!("expected JobError::Payload, got {other:?}"),
    }

    // 2. Inline error (GUSSET_FLAG_INLINE_ERROR) for 32-byte binary payload on global handler.
    let inline_bytes: Vec<u8> = (0u8..32)
        .map(|i| if i % 4 == 0 { 0 } else { 0xff - i })
        .collect();
    let ticket2 = handle
        .submit(
            CallHeader {
                flags: GUSSET_FLAG_INLINE_ERROR,
                ..Default::default()
            },
            &inline_bytes,
            0,
        )
        .must("submit inline error");
    let word0 = read_ticket(r);
    assert_eq!(word0 & INLINE_ERROR_FLAG, INLINE_ERROR_FLAG);
    assert_eq!(word0 & !INLINE_ERROR_FLAG, ticket2);
    let word1 = read_ticket(r);
    assert_eq!((word1 >> 32) as u32, 99);
    assert_ne!(word1 & INLINE_ERROR_PAYLOAD_BIT, 0);
    assert_eq!((word1 & 0x7fff_ffff) as usize, 32);
    let mut got_inline = [0u8; 32];
    let n = unsafe { libc::read(r, got_inline.as_mut_ptr().cast(), got_inline.len()) };
    assert_eq!(n, 32);
    assert_eq!(got_inline.as_slice(), inline_bytes.as_slice());

    clear_engine_handlers();
    handle.close().must("close");
    unsafe {
        libc::close(r);
    }
}
