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
//! Gusset supports Linux (glibc and musl), macOS (darwin), and Windows (x86-64).

#![deny(
    unsafe_code,
    unsafe_op_in_unsafe_fn,
    improper_ctypes_definitions,
    missing_docs
)]

// Supported platform set, enforced rather than described.
//
// Linux and macOS use POSIX pipes, `sigaltstack`, and pthread stack accounting.
// Windows uses Win32 named-pipe handles, Vectored Exception Handling with
// `SetThreadStackGuarantee`, and `GetCurrentThreadStackLimits`.
// FreeBSD, OpenBSD and illumos are `unix` and do not provide `pthread_getattr_np`,
// so `cfg(not(unix))` never fired and `pool::sys` failed with E0425 instead.
// The gate is an allow-list (linux covers gnu and musl). The modules are cfg'd
// out with it: rustc still typechecks a crate that only also has `compile_error!`.
#[cfg(not(any(target_os = "linux", target_os = "macos", target_os = "windows")))]
compile_error!(
    "gusset supports Linux, macOS, and Windows only (linux-gnu, linux-musl, macos, windows); \
     other targets, including other unix systems, are refused. The completion transport, \
     signal/exception stack protection, and stack accounting have no implementation there; \
     see docs/platforms.md."
);

// R2: Enforce panic = "unwind" at compile time.
// Cargo omits profile-level panic overrides (e.g. CARGO_PROFILE_RELEASE_PANIC=abort)
// from CARGO_CFG_PANIC in build.rs, so this cfg(panic = "unwind") guard is the
// authoritative compile-time check while build.rs still catches RUSTFLAGS="-C panic=abort" early.
#[cfg(not(panic = "unwind"))]
compile_error!(
    "gusset requires panic = 'unwind'; building without stack unwinding disables the panic firewall (R2)."
);

#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub mod alloc;
#[cfg(any(target_os = "linux", target_os = "macos", target_os = "windows"))]
pub mod continuation;
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub mod ffi;
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub mod header;
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub mod pool;

// Convenient re-exports
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use alloc::{get_alloc_stats, AllocStats, BufferAlloc, Counting, ALLOCATOR_API, BUFFER_ALIGN};
#[cfg(any(target_os = "linux", target_os = "macos", target_os = "windows"))]
pub use continuation::{
    component_opcode, dispatch_framed, encode_turn_output, Continuation, ContinuationStore,
    TurnOutput,
};
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use ffi::guard::{guard_ffi_init, guard_ffi_void};
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use ffi::status::{FfiStatus, FFI_BAD_ARG, FFI_ERR, FFI_OK, FFI_PANIC, FFI_POISONED};
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use ffi::{gusset_abi_layout, AbiLayout, GUSSET_ABI_VERSION};
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use header::{CallHeader, CancelReason, JobContext};
#[cfg(all(
    any(target_os = "linux", target_os = "macos", target_os = "windows"),
    panic = "unwind"
))]
pub use pool::{clear_engine_handlers, register_engine, set_engine_handler, Handle, JobOutput};
