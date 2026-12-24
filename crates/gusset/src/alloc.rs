//! Allocator accounting wrapper and stats export.

pub use crate::ffi::alloc::{
    ALLOCATOR_API, AllocStats, BUFFER_ALIGN, BufferAlloc, Counting, count_buffer_alloc,
    count_buffer_dealloc, get_alloc_stats,
};
