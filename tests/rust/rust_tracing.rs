//! Integration tests for the opt-in `tracing` feature (I2, I4, R2, R7, R9).
//!
//! Separate test binary because `tracing::subscriber::set_global_default` is
//! process-global and must be visible from worker threads.

mod common;
use common::{make_pipe, read_ticket};
use gusset::header::{CallHeader, GUSSET_FLAG_DIAGNOSTIC_ENGINE, GUSSET_FLAG_TRACE_FLAGS_SHIFT};
use gusset::pool::{Handle, JobResult};
use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Mutex, OnceLock};
use tracing::field::{Field, Visit};
use tracing::span::{Attributes, Id, Record};
use tracing::{Event, Metadata, Subscriber};

#[derive(Debug, Clone, Default)]
struct CapturedSpan {
    name: String,
    u64_fields: HashMap<String, u64>,
    str_fields: HashMap<String, String>,
    bool_fields: HashMap<String, bool>,
    entered: bool,
    exited: bool,
}

struct FieldRecorder<'a>(&'a mut CapturedSpan);

impl Visit for FieldRecorder<'_> {
    fn record_u64(&mut self, field: &Field, value: u64) {
        self.0.u64_fields.insert(field.name().to_string(), value);
    }

    fn record_bool(&mut self, field: &Field, value: bool) {
        self.0.bool_fields.insert(field.name().to_string(), value);
    }

    fn record_str(&mut self, field: &Field, value: &str) {
        self.0
            .str_fields
            .insert(field.name().to_string(), value.to_string());
    }

    fn record_debug(&mut self, field: &Field, value: &dyn std::fmt::Debug) {
        self.0
            .str_fields
            .insert(field.name().to_string(), format!("{value:?}"));
    }
}

struct TestSubscriber {
    next_id: AtomicU64,
    spans: Mutex<HashMap<u64, CapturedSpan>>,
    panic_on_enter: AtomicBool,
}

impl TestSubscriber {
    fn new() -> Self {
        Self {
            next_id: AtomicU64::new(1),
            spans: Mutex::new(HashMap::new()),
            panic_on_enter: AtomicBool::new(false),
        }
    }

    fn take_spans(&self) -> Vec<CapturedSpan> {
        let mut guard = self.spans.lock().unwrap_or_else(|e| e.into_inner());
        let mut out: Vec<CapturedSpan> = guard.values().cloned().collect();
        guard.clear();
        out.sort_by(|a, b| a.name.cmp(&b.name));
        out
    }
}

impl Subscriber for &'static TestSubscriber {
    fn enabled(&self, _metadata: &Metadata<'_>) -> bool {
        true
    }

    fn new_span(&self, span: &Attributes<'_>) -> Id {
        let id = self.next_id.fetch_add(1, Ordering::Relaxed);
        let mut captured = CapturedSpan {
            name: span.metadata().name().to_string(),
            ..Default::default()
        };
        span.record(&mut FieldRecorder(&mut captured));
        let mut guard = self.spans.lock().unwrap_or_else(|e| e.into_inner());
        guard.insert(id, captured);
        Id::from_u64(id)
    }

    fn record(&self, _span: &Id, _values: &Record<'_>) {}

    fn record_follows_from(&self, _span: &Id, _follows: &Id) {}

    fn event(&self, _event: &Event<'_>) {}

    fn enter(&self, span: &Id) {
        if self.panic_on_enter.load(Ordering::Acquire) {
            panic!("injected tracing subscriber panic");
        }
        let mut guard = self.spans.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(s) = guard.get_mut(&span.into_u64()) {
            s.entered = true;
        }
    }

    fn exit(&self, span: &Id) {
        let mut guard = self.spans.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(s) = guard.get_mut(&span.into_u64()) {
            s.exited = true;
        }
    }
}

static SUBSCRIBER: OnceLock<TestSubscriber> = OnceLock::new();

fn subscriber() -> &'static TestSubscriber {
    let sub = SUBSCRIBER.get_or_init(TestSubscriber::new);
    let _ = tracing::subscriber::set_global_default(sub);
    sub
}

#[test]
fn worker_enters_gusset_job_span_and_contains_subscriber_panics() {
    let sub = subscriber();
    sub.panic_on_enter.store(false, Ordering::Release);
    let _ = sub.take_spans();

    // 1. Verify gusset.job span records opcode, trace_id, span_id, trace_flags, and sampled.
    let (r, w) = make_pipe();
    let handle = match Handle::open(1, w) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {e}"),
    };

    let trace_id = [
        0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32,
        0x10,
    ];
    let span_id = [0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88];
    let header = CallHeader {
        trace_id,
        span_id,
        flags: GUSSET_FLAG_DIAGNOSTIC_ENGINE | (0x03u32 << GUSSET_FLAG_TRACE_FLAGS_SHIFT),
        ..Default::default()
    };

    let ticket = match handle.submit(header, &[0u8, 42], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {e}"),
    };
    let done = read_ticket(r);
    assert_eq!(done, ticket);
    let res = match handle.take(ticket) {
        Ok(r) => r,
        Err(e) => panic!("take failed: {e}"),
    };
    assert!(matches!(res, JobResult::Ok(ref b) if b.as_slice() == [0u8, 42]));

    let spans = sub.take_spans();
    let job_span = match spans.iter().find(|s| s.name == "gusset.job") {
        Some(s) => s,
        None => panic!("expected gusset.job span, got: {spans:?}"),
    };
    assert!(job_span.entered, "gusset.job span was not entered");
    assert!(job_span.exited, "gusset.job span was not exited");
    assert_eq!(job_span.u64_fields.get("opcode"), Some(&0));
    assert_eq!(
        job_span.str_fields.get("trace_id").map(String::as_str),
        Some("0123456789abcdeffedcba9876543210")
    );
    assert_eq!(
        job_span.str_fields.get("span_id").map(String::as_str),
        Some("1122334455667788")
    );
    assert_eq!(job_span.u64_fields.get("trace_flags"), Some(&3));
    assert_eq!(job_span.bool_fields.get("sampled"), Some(&true));

    assert!(handle.close().is_ok());
    // SAFETY: `r` is the test-owned pipe read end closed once here.
    unsafe { libc::close(r) };

    // 2. Verify a panicking tracing subscriber is caught inside the worker
    //    panic firewall, poisons the handle, and still delivers a completion.
    let (r2, w2) = make_pipe();
    let handle2 = match Handle::open(1, w2) {
        Ok(h) => h,
        Err(e) => panic!("open failed: {e}"),
    };
    sub.panic_on_enter.store(true, Ordering::Release);
    let ticket2 = match handle2.submit(header, &[0u8, 7], 0) {
        Ok(t) => t,
        Err(e) => panic!("submit failed: {e}"),
    };
    let done2 = read_ticket(r2);
    sub.panic_on_enter.store(false, Ordering::Release);
    assert_eq!(done2, ticket2);

    let res2 = match handle2.take(ticket2) {
        Ok(r) => r,
        Err(e) => panic!("take failed: {e}"),
    };
    match res2 {
        JobResult::Panic { msg, .. } => {
            assert!(
                msg.contains("injected tracing subscriber panic"),
                "unexpected panic message: {msg:?}"
            );
        }
        other => panic!("expected JobResult::Panic from panicking subscriber, got {other:?}"),
    }
    assert!(
        handle2.is_poisoned(),
        "a subscriber panic inside execute_unit must poison the handle"
    );

    assert!(handle2.close().is_ok());
    // SAFETY: `r2` is the test-owned pipe read end closed once here.
    unsafe { libc::close(r2) };
}
