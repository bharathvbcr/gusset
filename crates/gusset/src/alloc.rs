//! Allocator accounting wrapper and stats export.

pub use crate::ffi::alloc::{
    ALLOCATOR_API, AllocStats, BUFFER_ALIGN, BufferAlloc, Counting, ExternalMemoryStats,
    count_buffer_alloc, count_buffer_dealloc, get_alloc_stats, host_live_bytes,
    set_external_memory_hook,
};
