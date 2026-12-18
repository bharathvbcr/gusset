//! log_event / gusset_drain_logs against the documented model (append_line,
//! drain_cut): exact bytes, bounded, progress, no split characters.
#![no_main]
#![allow(unsafe_code)]

#[path = "../../crates/gusset/tests/props/mod.rs"]
mod props;

#[allow(clippy::disallowed_methods)] // libfuzzer_sys::fuzz_target! expands with Result::expect
mod fuzz_entry {
    use super::props;

    libfuzzer_sys::fuzz_target!(|ops: &[u8]| {
        props::check_log_ring(ops);
    });
}
