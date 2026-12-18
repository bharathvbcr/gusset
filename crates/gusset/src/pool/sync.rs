//! Atomic compatibility shim for `loom` weak-memory model checking.
//!
//! Normal builds (including `libgusset.a` and all host builds) alias directly
//! to `std::sync::atomic` with zero runtime or layout overhead. Builds with
//! `RUSTFLAGS="--cfg loom"` alias to `loom::sync::atomic` so `loom` can
//! exhaustively explore weak-memory interleavings directly over `ring.rs`.

#[cfg(not(loom))]
pub(super) use std::sync::atomic::{fence, AtomicU32, AtomicU64, Ordering};

#[cfg(loom)]
pub(super) use loom::sync::atomic::{fence, AtomicU32, AtomicU64, Ordering};
