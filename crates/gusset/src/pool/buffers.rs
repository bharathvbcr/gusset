//! The Rust-owned buffer registry (R16).

use super::sys::{self, RawBuffer};
use super::{
    lock_recover, reserve_id, Handle, JobResult, PoolError, MAX_BUFFER_BYTES, MAX_INLINE_INPUT,
    NEXT_BUFFER_ID,
};
use std::sync::atomic::Ordering;
use std::sync::Arc;

/// Smallest pooled buffer bucket (4 KiB = 1 << 12).
const POOL_MIN_SHIFT: u32 = 12;
/// Largest pooled buffer bucket (1 MiB = 1 << 20).
const POOL_MAX_SHIFT: u32 = 20;
/// Smallest pooled buffer size in bytes (4 KiB).
const POOL_MIN_BYTES: usize = 1 << POOL_MIN_SHIFT;
/// Largest pooled buffer size in bytes (1 MiB).
const POOL_MAX_BYTES: usize = 1 << POOL_MAX_SHIFT;
/// Number of power-of-two buckets from 4 KiB to 1 MiB inclusive.
const POOL_BUCKETS: usize = (POOL_MAX_SHIFT - POOL_MIN_SHIFT + 1) as usize;
/// Total pooled byte cap per handle (4 MiB).
pub(super) const POOL_CAP_BYTES: usize = 4 * 1024 * 1024;

/// Returns `(bucket_index, bucket_capacity)` when `len` falls in the pooled
/// range `[4 KiB ..= 1 MiB]`.
fn pool_bucket(len: usize) -> Option<(usize, usize)> {
    if !(POOL_MIN_BYTES..=POOL_MAX_BYTES).contains(&len) {
        return None;
    }
    let cap = len.next_power_of_two();
    let idx = (cap.trailing_zeros() - POOL_MIN_SHIFT) as usize;
    Some((idx, cap))
}

/// Bounded per-handle free list of 64-byte-aligned `RawBuffer` blocks.
pub(super) struct BufferPool {
    buckets: [Vec<RawBuffer>; POOL_BUCKETS],
    total_bytes: usize,
}

impl Default for BufferPool {
    fn default() -> Self {
        Self {
            buckets: [const { Vec::new() }; POOL_BUCKETS],
            total_bytes: 0,
        }
    }
}

impl BufferPool {
    fn pop(&mut self, idx: usize) -> Option<RawBuffer> {
        let buf = self.buckets[idx].pop()?;
        self.total_bytes = self.total_bytes.saturating_sub(buf.capacity());
        Some(buf)
    }

    /// Parks `buf` if its capacity is a power of two in `[4 KiB ..= 1 MiB]` and
    /// fits within [`POOL_CAP_BYTES`]. Returns `Some(buf)` when not pooled so
    /// the caller can drop it outside the mutex.
    fn push(&mut self, mut buf: RawBuffer) -> Option<RawBuffer> {
        let cap = buf.capacity();
        if !cap.is_power_of_two() || !(POOL_MIN_BYTES..=POOL_MAX_BYTES).contains(&cap) {
            return Some(buf);
        }
        if self.total_bytes.saturating_add(cap) > POOL_CAP_BYTES {
            return Some(buf);
        }
        let idx = (cap.trailing_zeros() - POOL_MIN_SHIFT) as usize;
        buf.park_in_pool();
        self.total_bytes += cap;
        self.buckets[idx].push(buf);
        None
    }

    /// Removes every pooled buffer so the caller can drop them outside the lock.
    fn drain(&mut self) -> Vec<RawBuffer> {
        let mut out = Vec::new();
        for bucket in &mut self.buckets {
            out.append(bucket);
        }
        self.total_bytes = 0;
        out
    }

    #[cfg(test)]
    pub(super) fn total_bytes(&self) -> usize {
        self.total_bytes
    }
}

/// Registry entry for one Rust-owned buffer.
pub(super) struct BufferSlot {
    pub(super) buf: Arc<RawBuffer>,
    /// Set once the buffer has become a job's output.
    ///
    /// Go frees an output buffer when its waiter is done with it. Two results
    /// naming one buffer therefore free it under each other: the drain loop
    /// takes both completions back to back and both resolve the same pointer.
    /// An engine returning a captured, pre-allocated id does exactly that on
    /// its second call, so a buffer may become an output once per lifetime.
    output_claimed: bool,
    /// Set when the pointer was handed to Go (`NewBuffer` / `gusset_buf_alloc`).
    ///
    /// Go still holds a view. The result path frees an output buffer when the
    /// waiter is done, which would release this memory under that view.
    caller_held: bool,
}

impl BufferSlot {
    fn new(buf: RawBuffer, output_claimed: bool, caller_held: bool) -> Self {
        Self {
            buf: Arc::new(buf),
            output_claimed,
            caller_held,
        }
    }

    /// A buffer born as a job's output: nothing else may return it as one.
    fn output(buf: RawBuffer) -> Self {
        Self::new(buf, true, false)
    }
}

impl Handle {
    /// Allocates 64-byte aligned Rust-owned buffer memory (R16).
    ///
    /// The pointer is not published to Go. An engine may return this id as its
    /// output once. Buffers Go can already see are [`Handle::buf_alloc_published`].
    pub fn buf_alloc(&self, len: usize) -> Result<(u64, *mut u8), String> {
        self.allocate_buffer(len, false)
    }

    /// Allocates a buffer and records that Go holds the pointer (`NewBuffer`).
    ///
    /// `gusset_buf_alloc` is this path. An engine that returns the id as
    /// `JobOutput::Buffer` is handing back memory the caller still views; the
    /// result path would free it when the waiter finishes.
    pub fn buf_alloc_published(&self, len: usize) -> Result<(u64, *mut u8), String> {
        self.allocate_buffer(len, true)
    }

    /// [`Handle::buf_alloc_published`] with the refusal classified: a zero or
    /// oversized length is [`PoolError::BadArg`]. The length is checked before
    /// the handle's state, so a bad length on a closed handle reports the length.
    pub(crate) fn buf_alloc_published_classified(
        &self,
        len: usize,
    ) -> Result<(u64, *mut u8), PoolError> {
        sys::check_buffer_len(len).map_err(PoolError::BadArg)?;
        self.buf_alloc_published(len).map_err(PoolError::Failed)
    }

    fn allocate_buffer(&self, len: usize, caller_held: bool) -> Result<(u64, *mut u8), String> {
        if self.poisoned.load(Ordering::Acquire) {
            return Err("handle is poisoned".to_string());
        }
        self.register(|| {
            let raw = if let Some((idx, cap)) = pool_bucket(len) {
                let recycled = lock_recover(&self.buffer_pool).pop(idx);
                match recycled {
                    Some(mut buf) => {
                        buf.reuse_zeroed(len);
                        buf
                    }
                    None => RawBuffer::allocate_with_cap(len, cap, true)?,
                }
            } else {
                RawBuffer::allocate(len)?
            };
            Ok(BufferSlot::new(raw, false, caller_held))
        })
    }

    /// Adds the buffer `build` makes to the registry, returning its id and pointer.
    ///
    /// Refused once the handle has closed. The check and the id come before
    /// `build` runs, so a refusal allocates nothing.
    fn register(
        &self,
        build: impl FnOnce() -> Result<BufferSlot, String>,
    ) -> Result<(u64, *mut u8), String> {
        if self.closed.load(Ordering::Acquire) {
            return Err("handle is closed".to_string());
        }
        let id = reserve_id(&NEXT_BUFFER_ID)?;
        let slot = build()?;
        let ptr = slot.buf.as_mut_ptr();
        lock_recover(&self.buffers).insert(id, slot);
        Ok((id, ptr))
    }

    /// Copies `data` into a new buffer and returns its id and pointer.
    ///
    /// The memcpy runs on the calling thread. Workers use this to promote a
    /// large `JobResult::Ok` off the cgo take path, and `gusset_take` uses it for
    /// the small results it still copies (R16 egress).
    ///
    /// Deliberately not poison-checked, unlike [`Handle::buf_alloc`]. Poison
    /// refuses new work (I2); this carries out a result that already exists. A
    /// check here lost a sibling's finished result the moment another job
    /// panicked, and only for results small enough not to have been promoted.
    pub(crate) fn buf_from_bytes(&self, data: &[u8]) -> Result<(u64, *mut u8), String> {
        self.register(|| {
            let raw = if let Some((idx, cap)) = pool_bucket(data.len()) {
                let recycled = lock_recover(&self.buffer_pool).pop(idx);
                match recycled {
                    Some(mut buf) => {
                        buf.reuse_from_bytes(data);
                        buf
                    }
                    None => RawBuffer::from_bytes_with_cap(data, cap)?,
                }
            } else {
                RawBuffer::from_bytes(data)?
            };
            Ok(BufferSlot::output(raw))
        })
    }

    /// Registers an engine's `BufferAlloc` output as a result buffer, zero-copy.
    ///
    /// Runs on the worker after the engine's own `catch_unwind`, under the
    /// worker's outer firewall. An empty output is an empty
    /// result; one over the 1 GiB ceiling is refused (and freed) exactly as a
    /// `Vec<u8>` of that size is; memory that cannot be adopted as-is is copied.
    pub(super) fn adopt_output(&self, out: Vec<u8, crate::alloc::BufferAlloc>) -> JobResult {
        if out.is_empty() {
            return JobResult::Ok(Vec::new());
        }
        if out.len() > MAX_BUFFER_BYTES {
            return JobResult::Err(format!(
                "output {} bytes exceeds maximum {} bytes",
                out.len(),
                MAX_BUFFER_BYTES
            ));
        }
        let adopted = self.register(|| {
            RawBuffer::adopt(out)
                .or_else(|foreign| RawBuffer::from_bytes(&foreign))
                .map(BufferSlot::output)
        });
        match adopted {
            Ok((id, _)) => JobResult::Buffer(id),
            Err(e) => JobResult::Err(e),
        }
    }

    /// Transfers a live buffer to a job's result, refusing any second owner.
    ///
    /// Refused when the buffer is already some result's output, when Go still
    /// holds the pointer (`caller_held`), or when another work unit still holds
    /// it as its input. In each case the waiter freeing this result would
    /// release memory someone else is reading. Checked under the registry lock,
    /// which is also where `submit` clones an input's `Arc`, so the strong
    /// count cannot grow between the check and the claim.
    pub(super) fn claim_output(&self, id: u64) -> Result<(), String> {
        let mut map = lock_recover(&self.buffers);
        let slot = map.get_mut(&id).ok_or_else(|| {
            format!(
                "engine returned buffer id {} as its output: no such live buffer",
                id
            )
        })?;
        if slot.output_claimed {
            return Err(format!(
                "engine returned buffer id {} as its output: it is already another call's \
                 output; allocate a new buffer for each result",
                id
            ));
        }
        // A published buffer still has a Go view. Moving it to a result would
        // let the waiter free it under that view — the same use-after-free as
        // returning the input, for every buffer `NewBuffer` handed out rather
        // than only the one this unit was given. Vale refuses the move while
        // another owner is live; this is that check, stored at alloc time
        // because Rust cannot see the Go pointer.
        if slot.caller_held {
            return Err(format!(
                "engine returned buffer id {} as its output: the caller still holds it; \
                 allocate a new buffer for the result",
                id
            ));
        }
        if Arc::strong_count(&slot.buf) > 1 {
            return Err(format!(
                "engine returned buffer id {} as its output: another work unit is still \
                 reading it as its input",
                id
            ));
        }
        slot.output_claimed = true;
        Ok(())
    }

    /// Looks up a live buffer by id, returning its mutable pointer and byte length.
    pub fn buf_get(&self, id: u64) -> Result<(*mut u8, usize), String> {
        let map = lock_recover(&self.buffers);
        if let Some(slot) = map.get(&id) {
            Ok((slot.buf.as_mut_ptr(), slot.buf.len()))
        } else {
            Err(format!("buffer id {} not found", id))
        }
    }

    /// Frees a Rust-owned buffer by id (R4, R16).
    ///
    /// Missing ids are success: `Free` and the `AddCleanup` backstop can race, and
    /// treating a second free as an error turns a safety net into a user-visible
    /// failure on the path that already released the memory.
    pub fn buf_free(&self, id: u64) -> Result<(), String> {
        let removed = lock_recover(&self.buffers).remove(&id);
        if let Some(slot) = removed {
            if let Ok(raw) = Arc::try_unwrap(slot.buf) {
                if !self.closed.load(Ordering::Acquire) {
                    let leftover = {
                        let mut pool = lock_recover(&self.buffer_pool);
                        if !self.closed.load(Ordering::Acquire) {
                            pool.push(raw)
                        } else {
                            Some(raw)
                        }
                    };
                    drop(leftover);
                }
            }
        }
        Ok(())
    }

    /// Releases every cached block in the per-handle buffer pool.
    pub(super) fn drain_buffer_pool(&self) {
        let drained = lock_recover(&self.buffer_pool).drain();
        drop(drained);
    }
}

/// Moves a large `JobResult::Ok` onto a Buffer so `gusset_take` does not
/// memcpy on the cgo thread.
///
/// The worker holds an upgraded `Arc`, not `&self`, so this is a function on
/// `&Handle` rather than a method.
pub(super) fn materialize_result(handle: &Handle, result: JobResult) -> JobResult {
    match result {
        JobResult::Ok(data) if data.len() > MAX_BUFFER_BYTES => JobResult::Err(format!(
            "output {} bytes exceeds maximum {} bytes",
            data.len(),
            MAX_BUFFER_BYTES
        )),
        JobResult::Ok(data) if data.len() > MAX_INLINE_INPUT => {
            match handle.buf_from_bytes(&data) {
                Ok((id, _)) => JobResult::Buffer(id),
                Err(e) => JobResult::Err(e),
            }
        }
        other => other,
    }
}
