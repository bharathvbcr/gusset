//! Gusset: The Go-Rust runtime contract.
//!
//! Gusset provides the in-process runtime contract and hardening plate for running
//! native Rust engines inside Go services in production.
//!
//! It owns the zero-panic firewall (`catch_unwind` with embedded NUL safety),
//! bounded concurrency worker pool (explicit 8 MiB stacks, `sigaltstack` protection,
//! and SIGPIPE blocking), cooperative deadline and cancellation propagation,
//! poisoned handle state machine, ABI layout and named-field offset verification,
//! non-allocating allocator accounting (`Counting` and `AllocStats`), and
//! completion notification (shared-memory completion ring with non-blocking pipe wake tokens).
//!
//! Gusset is unix-only by construction (linux-gnu, linux-musl, macos darwin).

#![cfg_attr(kani, feature(allocator_api))]
#![deny(
    unsafe_code,
    unsafe_op_in_unsafe_fn,
    improper_ctypes_definitions,
    missing_docs
)]

// Supported platform set, enforced rather than described.
//
// The completion path is a POSIX pipe, I5's signal protection is `sigaltstack`,
// and the worker stack read-back is pthread. Windows has none of the three.
// FreeBSD, OpenBSD and illumos are `unix` and do not provide `pthread_getattr_np`,
// so `cfg(not(unix))` never fired and `pool::sys` failed with E0425 instead.
// The gate is an allow-list (linux covers gnu and musl). The modules are cfg'd
// out with it: rustc still typechecks a crate that only also has `compile_error!`.
#[cfg(not(any(target_os = "linux", target_os = "macos")))]
compile_error!(
    "gusset supports Linux and macOS only (linux-gnu, linux-musl, macos); other targets, \
     including Windows and the other unix systems, are refused. The completion pipe, \
     sigaltstack and pthread stack accounting have no implementation there; \
     see docs/platforms.md."
);

// R2: Enforce panic = "unwind" at compile time.
// Cargo omits profile-level panic overrides (e.g. CARGO_PROFILE_RELEASE_PANIC=abort)
// from CARGO_CFG_PANIC in build.rs, so this cfg(panic = "unwind") guard is the
// authoritative compile-time check while build.rs still catches RUSTFLAGS="-C panic=abort" early.
// Kani compiles harnesses with -C panic=abort for formal verification only.
#[cfg(not(kani))]
#[cfg(not(panic = "unwind"))]
compile_error!(
    "gusset requires panic = 'unwind'; building without stack unwinding disables the panic firewall (R2)."
);

#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub mod alloc;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod continuation;
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub mod ffi;
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub mod header;
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub mod pool;

// Convenient re-exports
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use alloc::{
    ALLOCATOR_API, AllocStats, BUFFER_ALIGN, BufferAlloc, Counting, ExternalMemoryStats,
    get_alloc_stats, host_live_bytes, set_external_memory_hook,
};
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub use continuation::{
    Continuation, ContinuationStore, TurnOutput, component_opcode, dispatch_framed,
    encode_turn_output,
};
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use ffi::guard::{guard_ffi_init, guard_ffi_void};
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use ffi::status::{
    FFI_BAD_ARG, FFI_ERR, FFI_KIND_CANCELED, FFI_KIND_DEADLINE_EXCEEDED, FFI_KIND_ENGINE,
    FFI_KIND_SHUTDOWN, FFI_KIND_SHUTDOWN_INCOMPLETE, FFI_OK, FFI_PANIC, FFI_POISONED, FfiStatus,
};
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use ffi::{AbiLayout, GUSSET_ABI_VERSION, gusset_abi_layout};
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use header::{CallHeader, CancelReason, JobContext};
#[cfg(all(
    any(target_os = "linux", target_os = "macos"),
    any(panic = "unwind", kani)
))]
pub use pool::{
    Handle, JobError, JobOutput, clear_engine_handlers, register_engine, register_typed_engine,
    set_engine_handler, set_typed_engine_handler,
};
