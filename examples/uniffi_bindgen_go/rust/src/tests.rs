use super::scaffolding_gen::{
    dispatch_direct, COMPONENT_OPCODE, FN_CALCULATE, FN_EXECUTE_SLOW_JOB, FN_TRANSFORM_TEXT,
    FN_TRIGGER_PANIC, STATUS_SUCCESS,
};
use super::{init_uniffi_engine, MathErrorCode, OPERATIONS_COUNTER};
use gusset_core::{
    clear_engine_handlers, CallHeader, DomainError, EngineError, JobContext, JobOutput,
};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

const GOLDEN: &str = include_str!("../../testdata/golden.txt");

fn ctx() -> JobContext {
    JobContext::new(CallHeader::default(), Arc::new(AtomicBool::new(false)))
}

fn unhex(s: &str) -> Vec<u8> {
    assert!(s.len().is_multiple_of(2), "odd-length hex {s:?}");
    (0..s.len())
        .step_by(2)
        .map(|i| {
            u8::from_str_radix(&s[i..i + 2], 16)
                .unwrap_or_else(|e| panic!("bad hex digit in {s:?}: {e}"))
        })
        .collect()
}

fn run(req: &[u8]) -> Vec<u8> {
    match dispatch_direct(&ctx(), req) {
        Ok(JobOutput::Bytes(v)) => v,
        Ok(other) => panic!("unexpected output kind {other:?}"),
        Err(e) => panic!("engine error for request {req:?}: {e:?}"),
    }
}

fn runtime_err(res: Result<JobOutput, EngineError>) -> String {
    match res {
        Err(EngineError::Runtime(msg)) => msg,
        other => panic!("expected EngineError::Runtime, got {other:?}"),
    }
}

#[test]
fn golden_vectors_match_engine_bytes() {
    OPERATIONS_COUNTER.store(0, Ordering::SeqCst);
    let mut compared = 0;
    for line in GOLDEN
        .lines()
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
    {
        let cols: Vec<&str> = line.split_whitespace().collect();
        assert_eq!(cols.len(), 3, "malformed golden line {line:?}");
        if cols[2] == "-" {
            match cols[0] {
                "calc_divide_by_zero" => {
                    assert_eq!(
                        dispatch_direct(&ctx(), &unhex(cols[1])).unwrap_err(),
                        EngineError::Domain(DomainError::new(
                            MathErrorCode::DivisionByZero as u32,
                            "MathError",
                            "division by zero",
                        ))
                    );
                    compared += 1;
                }
                "calc_sqrt_negative" => {
                    assert_eq!(
                        dispatch_direct(&ctx(), &unhex(cols[1])).unwrap_err(),
                        EngineError::Domain(DomainError::new(
                            MathErrorCode::NegativeRoot as u32,
                            "MathError",
                            "cannot compute square root of negative number",
                        ))
                    );
                    compared += 1;
                }
                "calc_unknown_op" => {
                    assert_eq!(
                        dispatch_direct(&ctx(), &unhex(cols[1])).unwrap_err(),
                        EngineError::Domain(DomainError::new(
                            MathErrorCode::UnknownOp as u32,
                            "MathError",
                            "unsupported operation: Power",
                        ))
                    );
                    compared += 1;
                }
                _ => {}
            }
            continue;
        }
        let got = run(&unhex(cols[1]));
        assert_eq!(got, unhex(cols[2]), "vector {}", cols[0]);
        compared += 1;
    }
    assert!(compared >= 10, "only {compared} vectors compared");
}

#[test]
fn empty_payload_and_unknown_opcode_are_errors() {
    assert_eq!(
        runtime_err(dispatch_direct(&ctx(), &[])),
        "uniffi: empty payload"
    );
    assert_eq!(
        runtime_err(dispatch_direct(&ctx(), &[99])),
        "uniffi: unknown function opcode 99"
    );
}

#[test]
fn invalid_utf8_string_is_rejected() {
    let req = [FN_TRANSFORM_TEXT, 0, 0, 0, 2, 0xff, 0xfe, 0, 0];
    let err = runtime_err(dispatch_direct(&ctx(), &req));
    assert!(err.starts_with("invalid UTF-8 in string"), "{err}");
}

#[test]
fn truncated_payloads_underflow() {
    for req in [
        vec![FN_CALCULATE],
        vec![FN_CALCULATE, 0, 0, 0, 3, b'A', b'd', b'd'],
        vec![FN_TRANSFORM_TEXT, 0, 0, 0, 9, b'a'],
        vec![FN_EXECUTE_SLOW_JOB, 0, 0],
    ] {
        let err = runtime_err(dispatch_direct(&ctx(), &req));
        assert!(err.starts_with("underflow"), "{req:?}: {err}");
    }
}

#[test]
fn negative_string_length_is_underflow_not_a_huge_read() {
    let req = [FN_TRANSFORM_TEXT, 0xff, 0xff, 0xff, 0xff, 0, 0];
    let err = runtime_err(dispatch_direct(&ctx(), &req));
    assert!(err.starts_with("underflow"), "{err}");
}

#[test]
fn slow_job_completes_and_honours_cancel() {
    let out = run(&[FN_EXECUTE_SLOW_JOB, 0, 0, 0, 0]);
    assert_eq!(out[0], STATUS_SUCCESS);
    assert!(out.ends_with(&[0, 0, 0, 9, b'c', b'o', b'm', b'p', b'l', b'e', b't', b'e', b'd']));

    let flag = Arc::new(AtomicBool::new(true));
    let cancelled = JobContext::new(CallHeader::default(), flag);
    let err = runtime_err(dispatch_direct(
        &cancelled,
        &[FN_EXECUTE_SLOW_JOB, 0, 0, 0x27, 0x10],
    ));
    assert_eq!(err, "cancelled: Explicit");
}

#[test]
fn init_registers_once_per_opcode_and_refuses_opcode_zero() {
    assert_ne!(COMPONENT_OPCODE, 0);
    assert_eq!(init_uniffi_engine(0), -1, "opcode 0 must be refused");
    assert_eq!(init_uniffi_engine(0x55), 0, "first registration");
    assert_eq!(init_uniffi_engine(0x55), -1, "duplicate must be refused");
    assert_eq!(init_uniffi_engine(0x56), 0, "another opcode is free");
    clear_engine_handlers();
}

#[test]
#[should_panic(expected = "deliberate panic")]
fn panic_opcode_panics() {
    let _ = dispatch_direct(&ctx(), &[FN_TRIGGER_PANIC]);
}

#[test]
fn guard_ffi_init_catches_ordinary_and_drop_bomb_panics() {
    struct DropBomb;
    impl Drop for DropBomb {
        fn drop(&mut self) {
            panic!("uniffi init drop bomb destructor panic");
        }
    }

    assert_eq!(gusset_core::guard_ffi_init(|| 0), 0);
    assert_eq!(gusset_core::guard_ffi_init(|| -1), -1);

    let rc = gusset_core::guard_ffi_init(|| -> i32 {
        panic!("ordinary uniffi init panic");
    });
    assert_eq!(rc, gusset_core::FFI_PANIC);

    let rc = gusset_core::guard_ffi_init(|| -> i32 {
        std::panic::panic_any(DropBomb);
    });
    assert_eq!(rc, gusset_core::FFI_PANIC);
}
