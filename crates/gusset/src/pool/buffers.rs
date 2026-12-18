//! The Rust-owned buffer registry (R16) with per-handle budget enforcement
//! and a bounded egress slab pool.

use super::sys::{self, RawBuffer};
use super::{
    lock_recover, reserve_id, Handle, JobResult, PoolError, INLINE_RESULT_MAX, MAX_BUFFER_BYTES,
    NEXT_BUFFER_ID,
};
use std::sync::atomic::Ordering;
use std::sync::Arc;

/// Canonical error message returned when a handle's `WithBufferBudget` ceiling
/// would be exceeded. Go's `internal/ffi` matches this text to `ErrBufferBudget`.
pub(crate) const BUFFER_BUDGET_EXHAUSTED_MSG: &str =
    "handle buffer budget exhausted; Free buffers before allocating more";

/// Slab size classes for pooled 64-byte aligned egress buffers.
const SLAB_SMALL: usize = 4096;
const SLAB_LARGE: usize = 65536;

/// Default ceiling on idle retained slab bytes per handle when `buffer_budget == 0`.
const DEFAULT_SLAB_MAX_IDLE_BYTES: usize = 256 * 1024;

/// Bounded per-handle pool of idle 64-byte aligned [`RawBuffer`] allocations.
///
/// Pooled slabs are uncounted from global `Stats().LiveBytes` while idle and
/// capped at `max_idle_bytes` so idle memory cannot exhaust container limits or
/// distort allocator statistics.
pub(super) struct BufferSlabPool {
    small: Vec<RawBuffer>,
    large: Vec<RawBuffer>,
    idle_bytes: usize,
    max_idle_bytes: usize,
    #[cfg(test)]
    hits: usize,
    #[cfg(test)]
    misses: usize,
}

impl BufferSlabPool {
    pub(super) fn new(buffer_budget: usize) -> Self {
        let max_idle_bytes = if buffer_budget > 0 {
            (buffer_budget / 10).min(DEFAULT_SLAB_MAX_IDLE_BYTES)
        } else {
            DEFAULT_SLAB_MAX_IDLE_BYTES
        };
        Self {
            small: Vec::new(),
            large: Vec::new(),
            idle_bytes: 0,
            max_idle_bytes,
            #[cfg(test)]
            hits: 0,
            #[cfg(test)]
            misses: 0,
        }
    }

    /// Returns the slab size class for `len`, or `None` if `len` should not use
    /// the slab pool (larger than `SLAB_LARGE` or pool cap too small).
    fn size_class(&self, len: usize) -> Option<usize> {
        if len == 0 {
            return None;
        }
        if len <= SLAB_SMALL && self.max_idle_bytes >= SLAB_SMALL {
            Some(SLAB_SMALL)
        } else if len <= SLAB_LARGE && self.max_idle_bytes >= SLAB_LARGE {
            Some(SLAB_LARGE)
        } else {
            None
        }
    }

    /// Pops an idle slab of `class` bytes if available.
    fn take(&mut self, class: usize) -> Option<RawBuffer> {
        let buf = match class {
            SLAB_SMALL => self.small.pop(),
            SLAB_LARGE => self.large.pop(),
            _ => None,
        };
        if let Some(ref b) = buf {
            self.idle_bytes = self.idle_bytes.saturating_sub(b.capacity());
            #[cfg(test)]
            {
                self.hits += 1;
            }
        } else {
            #[cfg(test)]
            {
                self.misses += 1;
            }
        }
        buf
    }

    /// Returns `raw` to the pool if its capacity matches a slab class and fits
    /// within `max_idle_bytes`. Otherwise drops it (releasing memory to the OS).
    fn put(&mut self, mut raw: RawBuffer) {
        let cap = raw.capacity();
        if cap != SLAB_SMALL && cap != SLAB_LARGE {
            return;
        }
        if self.idle_bytes.saturating_add(cap) > self.max_idle_bytes {
            return;
        }
        raw.park_in_pool();
        self.idle_bytes += cap;
        if cap == SLAB_SMALL {
            self.small.push(raw);
        } else {
            self.large.push(raw);
        }
    }

    /// Drops all idle slabs, returning their memory to the OS.
    pub(super) fn clear(&mut self) {
        self.small.clear();
        self.large.clear();
        self.idle_bytes = 0;
    }

    #[cfg(test)]
    pub(super) fn stats(&self) -> (usize, usize, usize, usize) {
        (self.hits, self.misses, self.idle_bytes, self.max_idle_bytes)
    }
}

/// RAII guard for a reserved byte charge against `Handle::live_buffer_bytes`.
/// Rolls back the reservation on drop unless [`Self::commit`] is called.
struct BudgetReservation<'a> {
    handle: &'a Handle,
    charged: usize,
}

impl<'a> BudgetReservation<'a> {
    fn commit(mut self) -> usize {
        let n = self.charged;
        self.charged = 0;
        n
    }
}

impl Drop for BudgetReservation<'_> {
    fn drop(&mut self) {
        if self.charged > 0 {
            self.handle.release_budget(self.charged);
            self.charged = 0;
        }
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
    /// Byte charge reserved in `Handle::live_buffer_bytes` for this buffer,
    /// released once in `buf_free` or on handle drop.
    charged: usize,
}

impl BufferSlot {
    fn new(buf: RawBuffer, output_claimed: bool, caller_held: bool, charged: usize) -> Self {
        Self {
            buf: Arc::new(buf),
            output_claimed,
            caller_held,
            charged,
        }
    }
}

impl Handle {
    /// Reserves `bytes` against `self.buffer_budget` (if non-zero) and tracks
    /// live registered bytes in `self.live_buffer_bytes`.
    fn reserve_budget(&self, bytes: usize) -> Result<BudgetReservation<'_>, PoolError> {
        if bytes == 0 {
            return Ok(BudgetReservation {
                handle: self,
                charged: 0,
            });
        }
        if self.buffer_budget == 0 {
            self.live_buffer_bytes.fetch_add(bytes, Ordering::AcqRel);
            return Ok(BudgetReservation {
                handle: self,
                charged: bytes,
            });
        }
        let mut cur = self.live_buffer_bytes.load(Ordering::Acquire);
        loop {
            let next = match cur.checked_add(bytes) {
                Some(n) if n <= self.buffer_budget => n,
                _ => {
                    return Err(PoolError::BufferBudget(
                        BUFFER_BUDGET_EXHAUSTED_MSG.to_string(),
                    ));
                }
            };
            match self.live_buffer_bytes.compare_exchange_weak(
                cur,
                next,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => {
                    return Ok(BudgetReservation {
                        handle: self,
                        charged: bytes,
                    });
                }
                Err(actual) => cur = actual,
            }
        }
    }

    /// Releases `bytes` previously reserved in `self.live_buffer_bytes`.
    pub(super) fn release_budget(&self, bytes: usize) {
        if bytes == 0 {
            return;
        }
        let mut cur = self.live_buffer_bytes.load(Ordering::Acquire);
        while let Err(actual) = self.live_buffer_bytes.compare_exchange_weak(
            cur,
            cur.saturating_sub(bytes),
            Ordering::AcqRel,
            Ordering::Acquire,
        ) {
            cur = actual;
        }
    }

    /// Allocates 64-byte aligned Rust-owned buffer memory (R16).
    ///
    /// The pointer is not published to Go. An engine may return this id as its
    /// output once. Buffers Go can already see are [`Handle::buf_alloc_published`].
    pub fn buf_alloc(&self, len: usize) -> Result<(u64, *mut u8), String> {
        self.allocate_buffer(len, false)
            .map_err(PoolError::into_message)
    }

    /// Allocates a buffer and records that Go holds the pointer (`NewBuffer`).
    ///
    /// `gusset_buf_alloc` is this path. An engine that returns the id as
    /// `JobOutput::Buffer` is handing back memory the caller still views; the
    /// result path would free it when the waiter finishes.
    pub fn buf_alloc_published(&self, len: usize) -> Result<(u64, *mut u8), String> {
        self.allocate_buffer(len, true)
            .map_err(PoolError::into_message)
    }

    /// [`Handle::buf_alloc_published`] with the refusal classified: a zero or
    /// oversized length is [`PoolError::BadArg`], and exceeding the handle
    /// budget is [`PoolError::BufferBudget`]. The length is checked before the
    /// handle's state, so a bad length on a closed handle reports the length.
    pub(crate) fn buf_alloc_published_classified(
        &self,
        len: usize,
    ) -> Result<(u64, *mut u8), PoolError> {
        sys::check_buffer_len(len).map_err(PoolError::BadArg)?;
        self.allocate_buffer(len, true)
    }

    fn allocate_buffer(&self, len: usize, caller_held: bool) -> Result<(u64, *mut u8), PoolError> {
        if self.poisoned.load(Ordering::Acquire) {
            return Err(PoolError::Failed("handle is poisoned".to_string()));
        }
        self.register(len, || RawBuffer::allocate(len), false, caller_held)
    }

    /// Adds the buffer `build` makes to the registry, returning its id and pointer.
    ///
    /// Refused once the handle has closed or when `live_buffer_bytes + charge`
    /// would exceed `buffer_budget`. The closed check, budget reservation, and
    /// id reservation all run before `build`, so a refusal allocates nothing.
    fn register(
        &self,
        charge: usize,
        build: impl FnOnce() -> Result<RawBuffer, String>,
        output_claimed: bool,
        caller_held: bool,
    ) -> Result<(u64, *mut u8), PoolError> {
        if self.closed.load(Ordering::Acquire) {
            return Err(PoolError::Failed("handle is closed".to_string()));
        }
        let reservation = self.reserve_budget(charge)?;
        let id = reserve_id(&NEXT_BUFFER_ID).map_err(PoolError::Failed)?;
        let raw = build().map_err(PoolError::Failed)?;
        let ptr = raw.as_mut_ptr();
        let charged = reservation.commit();
        let slot = BufferSlot::new(raw, output_claimed, caller_held, charged);
        lock_recover(&self.buffers).insert(id, slot);
        Ok((id, ptr))
    }

    /// Copies `data` into a pooled (or newly allocated) buffer and returns its
    /// id and pointer.
    ///
    /// The memcpy runs on the calling thread. Workers use this to promote a
    /// `JobResult::Ok` > `INLINE_RESULT_MAX` off the cgo take path, and
    /// `gusset_take` uses it for any small results that arrive as `JobResult::Ok`.
    ///
    /// Deliberately not poison-checked, unlike [`Handle::buf_alloc`]. Poison
    /// refuses new work (I2); this carries out a result that already exists. A
    /// check here lost a sibling's finished result the moment another job
    /// panicked, and only for results small enough not to have been promoted.
    pub(crate) fn buf_from_bytes(&self, data: &[u8]) -> Result<(u64, *mut u8), PoolError> {
        self.register(
            data.len(),
            || self.alloc_from_bytes_pooled(data),
            true,
            false,
        )
    }

    /// Allocates or reuses a 64-byte aligned buffer from the handle's slab pool
    /// and copies `data` into it.
    fn alloc_from_bytes_pooled(&self, data: &[u8]) -> Result<RawBuffer, String> {
        let maybe_class_and_buf = {
            let mut pool = lock_recover(&self.buffer_slab);
            pool.size_class(data.len())
                .map(|class| (class, pool.take(class)))
        };
        match maybe_class_and_buf {
            Some((_, Some(mut pooled))) => {
                pooled.reuse_from_bytes(data)?;
                Ok(pooled)
            }
            Some((class, None)) => RawBuffer::from_bytes_with_capacity(data, class),
            None => RawBuffer::from_bytes(data),
        }
    }

    /// Registers an engine's `BufferAlloc` output as a result buffer, zero-copy.
    ///
    /// Runs on the worker after the engine's own `catch_unwind`, under the
    /// worker's outer firewall. An empty output is an empty result; one over
    /// the 1 GiB ceiling or over the handle's `buffer_budget` is refused (and
    /// freed); memory that cannot be adopted as-is is copied.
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
        let can_adopt = out.capacity() <= MAX_BUFFER_BYTES
            && (out.as_ptr() as usize).is_multiple_of(crate::alloc::BUFFER_ALIGN);
        let charge = if can_adopt { out.capacity() } else { out.len() };
        let adopted = self.register(
            charge,
            || RawBuffer::adopt(out).or_else(|foreign| self.alloc_from_bytes_pooled(&foreign)),
            true,
            false,
        );
        match adopted {
            Ok((id, _)) => JobResult::Buffer(id),
            Err(e) => JobResult::Err(e.into_message()),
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

    /// Frees a Rust-owned buffer by id (R4, R16), releasing its budget charge
    /// and returning eligible slab-sized buffers to the handle's slab pool.
    ///
    /// Missing ids are success: `Free` and the `AddCleanup` backstop can race, and
    /// treating a second free as an error turns a safety net into a user-visible
    /// failure on the path that already released the memory.
    pub fn buf_free(&self, id: u64) -> Result<(), String> {
        let removed = {
            let mut map = lock_recover(&self.buffers);
            map.remove(&id)
        };
        if let Some(slot) = removed {
            self.release_budget(slot.charged);
            if let Ok(raw) = Arc::try_unwrap(slot.buf) {
                if !self.closed.load(Ordering::Acquire) {
                    lock_recover(&self.buffer_slab).put(raw);
                }
            }
        }
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn slab_stats(&self) -> (usize, usize, usize, usize) {
        lock_recover(&self.buffer_slab).stats()
    }
}

/// Moves a `JobResult::Ok` larger than [`INLINE_RESULT_MAX`] (48 bytes) onto a
/// pooled `Buffer` on the worker thread so `gusset_take` never memcpys on the
/// cgo thread and `WaitBuffer` can wrap it zero-copy.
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
        JobResult::Ok(data) if data.len() > INLINE_RESULT_MAX => {
            match handle.buf_from_bytes(&data) {
                Ok((id, _)) => JobResult::Buffer(id),
                Err(e) => JobResult::Err(e.into_message()),
            }
        }
        other => other,
    }
}
