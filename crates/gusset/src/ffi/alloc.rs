//! Allocator accounting wrapper and stats export (R4).
#![allow(unsafe_code)]

use std::alloc::{GlobalAlloc, Layout};
use std::sync::atomic::{fence, AtomicBool, AtomicUsize, Ordering};

use std::alloc::{AllocError, Allocator, Global, System};
use std::ptr::NonNull;

/// Whether this build of Gusset implements the stable `std::alloc::Allocator`
/// trait, making [`BufferAlloc`] usable with `Vec::new_in` and
/// `JobOutput::Allocated` available.
///
/// Always `true`: the stable trait needs Rust 1.100, which is the crate's
/// `rust-version`. Kept so code that reports or asserts the capability keeps
/// compiling.
pub const ALLOCATOR_API: bool = true;

/// Alignment of every Rust-owned buffer Go can see (R16).
///
/// `NewBuffer`, promoted results and [`BufferAlloc`] output all share it, so a Go
/// caller may rely on 64-byte alignment whichever path produced the buffer.
pub const BUFFER_ALIGN: usize = 64;

/// Global allocator statistics for cross-language memory management.
///
/// Each field saturates: once it reaches `i64::MAX` (`usize::MAX / 2`) it reads
/// `usize::MAX` and never wraps to a small value. No real heap or allocation count
/// gets near that, and the Go side clamps `live_bytes` to `math.MaxInt64` anyway.
#[repr(C)]
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct AllocStats {
    /// Currently allocated bytes across the Rust runtime.
    pub live_bytes: usize,
    /// Peak allocated bytes since process start.
    pub peak_bytes: usize,
    /// Total number of allocations made.
    pub alloc_count: usize,
}

/// A value that owns its cache lines, so nothing else shares one with it.
///
/// 128 bytes, as `pool/ring.rs` pads its `Slot`: Apple cores have 128-byte lines
/// and x86 prefetches lines in pairs. A static of this type is aligned to it.
#[repr(align(128))]
struct Padded<T>(T);

impl<T> Padded<T> {
    const fn new(value: T) -> Self {
        Self(value)
    }
}

impl<T> std::ops::Deref for Padded<T> {
    type Target = T;

    #[inline]
    fn deref(&self) -> &T {
        &self.0
    }
}

/// Number of cache-line-padded counter stripes. Power of two so thread stripe
/// assignment masks with `STRIPE_COUNT - 1`.
const STRIPE_COUNT: usize = 64;

/// Maps the calling OS thread to a stable stripe index in `0..STRIPE_COUNT`.
///
/// Uses `libc::pthread_self()` rather than `thread_local!` so R7's crate-wide
/// `disallowed-macros` lint stays enforced without exceptions, and because
/// `pthread_self` has no `Drop` destructor and never allocates (required when
/// `Counting` is installed as `#[global_allocator]`). The index is strictly a
/// contention-avoidance shard hint: an allocation on one OS thread may be freed
/// on another, and [`Counters::snapshot`] sums every stripe before subtracting.
#[inline]
fn stripe_index() -> usize {
    // SAFETY: `pthread_self` is always safe to call on Linux and macOS, never
    // allocates, and has no thread-teardown destructor.
    #[allow(clippy::unnecessary_cast)]
    let mut x = (unsafe { libc::pthread_self() } as usize) as u64;
    // SplitMix64 finalizer mixes high and low bits so page-aligned or
    // stack-stride-aligned `pthread_t` values spread evenly across stripes.
    x = (x ^ (x >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
    x = (x ^ (x >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
    x ^= x >> 31;
    (x as usize) & (STRIPE_COUNT - 1)
}

/// The counters every allocation and free passes through, process-wide.
///
/// # Layout
///
/// Allocation bytes, freed bytes, and allocation count are sharded across
/// [`STRIPE_COUNT`] independently padded [`Stripe`]s so threads updating their
/// own stripe do not bounce cache lines across cores. Each stripe is 128-byte
/// aligned, and `peak` sits on its own 128-byte line so the common-case read
/// check in `raise_peak` stays shared in L1 until a new high-water mark is
/// reached.
///
/// # Saturation
///
/// None of the counters wraps, and none reads small after reaching the top. A
/// wrapped live total would make `AdviseMemoryLimit` see a saturated Rust heap as
/// nearly empty and raise the Go limit. See [`add_saturating`] for how adds
/// avoid a compare-and-swap loop without giving that up.
///
/// # Reading
///
/// [`Counters::snapshot`] sums `alloc_bytes`, `free_bytes`, and `alloc_count`
/// across all stripes in `u128` using relaxed loads. It is not an atomic
/// snapshot across threads, and never was: cross-thread frees can leave one
/// stripe's `free_bytes` above its `alloc_bytes`, so subtraction happens only
/// after summing every stripe, flooring at zero. Once allocating threads are
/// quiescent, `snapshot` reports exact totals (until saturation) and `peak` is
/// at least every live total observed.
struct Counters {
    stripes: [Padded<Stripe>; STRIPE_COUNT],
    peak: Padded<AtomicUsize>,
    cache: Padded<SnapshotCache>,
}

/// Lock-free single-cache-line snapshot cache for [`Counters::snapshot`].
///
/// Writers only read `dirty` in the common case (once any write has occurred
/// since the last snapshot, `dirty` stays `true` in shared L1 with zero cache
/// invalidations). Readers (`Stats()`) hit this single line when quiescent,
/// avoiding a 64-stripe (8 KiB) scan on every call.
struct SnapshotCache {
    dirty: AtomicBool,
    /// Seqlock generation: even when quiescent, odd while one reader is
    /// recomputing and publishing `live_bytes`/`peak_bytes`/`alloc_count`.
    seq: AtomicUsize,
    live_bytes: AtomicUsize,
    peak_bytes: AtomicUsize,
    alloc_count: AtomicUsize,
}

impl SnapshotCache {
    const fn new() -> Self {
        Self {
            dirty: AtomicBool::new(true),
            seq: AtomicUsize::new(0),
            live_bytes: AtomicUsize::new(0),
            peak_bytes: AtomicUsize::new(0),
            alloc_count: AtomicUsize::new(0),
        }
    }
}

struct Stripe {
    alloc_bytes: AtomicUsize,
    free_bytes: AtomicUsize,
    alloc_count: AtomicUsize,
}

impl Stripe {
    const fn new() -> Self {
        Self {
            alloc_bytes: AtomicUsize::new(0),
            free_bytes: AtomicUsize::new(0),
            alloc_count: AtomicUsize::new(0),
        }
    }
}

static COUNTERS: Counters = Counters::new();

/// Counters stop counting here: a stored value at or above this reads as
/// `usize::MAX` (see [`reported`]), and a saturating add never writes a value
/// above it. `usize::MAX / 2` is `i64::MAX` on 64-bit, the same bound
/// `AdviseMemoryLimit` clamps to, so no consumer can tell a saturated counter
/// from one that reached the real `usize::MAX`.
const SATURATED: usize = usize::MAX >> 1;

/// The largest add that may take the `fetch_add` path (see [`add_saturating`]).
/// 256 GiB less one on 64-bit, far above any one allocation a process makes;
/// larger adds take the compare-and-swap path.
const FAST_ADD_MAX: usize = usize::MAX >> 26;

// The headroom `add_saturating` relies on: 2^25 adders each landing one
// `FAST_ADD_MAX` add past `SATURATED` still leave the stored value below
// `usize::MAX`. Changing either constant so that this fails is a compile error.
const _: () = assert!(match (1usize << 25).checked_mul(FAST_ADD_MAX) {
    Some(headroom) => SATURATED.checked_add(headroom).is_some(),
    None => false,
});

/// What a reader sees for a stored value: `usize::MAX` once it has saturated.
#[inline]
fn reported(stored: usize) -> usize {
    if stored >= SATURATED {
        usize::MAX
    } else {
        stored
    }
}

/// Adds `n` to `cell` without ever wrapping, and returns the value stored after
/// the add. A reader of `cell` never observes a wrapped value, between operations
/// or otherwise.
///
/// The add is a single `fetch_add` unless the cell has already reached
/// [`SATURATED`] or `n` is above [`FAST_ADD_MAX`]. Those take the saturating
/// compare-and-swap loop, which never writes a value above [`SATURATED`]. A
/// `fetch_add` that checks first and adds after is not enough on its own: another
/// thread can add between the check and the add, and two adders that each saw room
/// could together overflow. What makes it enough here is headroom.
///
/// # Why the `fetch_add` cannot wrap
///
/// Every `fetch_add` was preceded, on its own thread, by a load that saw a value
/// below `SATURATED`, and adds at most `FAST_ADD_MAX`. Take any instant at which
/// the stored value is above `SATURATED`, and the last earlier instant at which it
/// was not. Between the two it never stopped being above `SATURATED`, so no add
/// started after that earlier instant can pass the check. What can still land is an
/// add whose check came before it: one per thread, because a thread finishes one add
/// before starting the next. The stored value is therefore at most
/// `SATURATED + threads * FAST_ADD_MAX`. The compare-and-swap path cannot push it
/// higher (it never writes above `SATURATED`), and a decrement only lowers it. With
/// `FAST_ADD_MAX = usize::MAX >> 26` that stays below `usize::MAX` for up to 2^25
/// threads adding at once, eight times the 2^22 thread ids Linux hands out. A
/// signal handler that allocates while its thread is between a check and an add
/// counts as another adder.
///
/// A narrower `usize` (every supported target is 64-bit) changes the numbers, not
/// the argument: it saturates sooner and sends more adds down the slow path.
#[inline]
fn add_saturating(cell: &AtomicUsize, n: usize) -> usize {
    let seen = cell.load(Ordering::Relaxed);
    if seen < SATURATED && n <= FAST_ADD_MAX {
        return cell.fetch_add(n, Ordering::SeqCst).saturating_add(n);
    }
    let mut current = seen;
    loop {
        if current >= SATURATED {
            return current;
        }
        let next = current.saturating_add(n).min(SATURATED);
        match cell.compare_exchange_weak(current, next, Ordering::SeqCst, Ordering::Relaxed) {
            Ok(_) => return next,
            Err(actual) => current = actual,
        }
    }
}

impl Counters {
    const fn new() -> Self {
        Self {
            stripes: [const { Padded::new(Stripe::new()) }; STRIPE_COUNT],
            peak: Padded::new(AtomicUsize::new(0)),
            cache: Padded::new(SnapshotCache::new()),
        }
    }

    #[inline]
    fn stripe(&self) -> &Stripe {
        &self.stripes[stripe_index()]
    }

    /// Marks the snapshot cache dirty if it is currently clean.
    ///
    /// Paired with `SeqCst` updates in [`add_saturating`] and `SeqCst`
    /// clear+loads in [`Counters::snapshot_slow`]: if this `SeqCst` load sees
    /// `true` from before a reader cleared `dirty`, the writer's stripe update
    /// precedes the reader's stripe loads in the `SeqCst` total order, so the
    /// reader observes it; otherwise this thread sees `false` and sets `dirty`
    /// back to `true` after the clear.
    #[inline]
    fn mark_dirty(&self) {
        if !self.cache.dirty.load(Ordering::SeqCst) {
            self.cache.dirty.store(true, Ordering::Release);
        }
    }

    /// Adds `size` to the current thread's stripe, raises `peak` if the
    /// stripe's local net bytes exceed it, and advances the stripe's allocation
    /// count in a single stripe lookup.
    #[inline]
    fn record_alloc(&self, size: usize) {
        let stripe = self.stripe();
        if size != 0 {
            let alloc = add_saturating(&stripe.alloc_bytes, size);
            let local_live = if alloc >= SATURATED {
                alloc
            } else {
                alloc.saturating_sub(stripe.free_bytes.load(Ordering::Relaxed))
            };
            self.raise_peak(local_live);
        }
        add_saturating(&stripe.alloc_count, 1);
        self.mark_dirty();
    }

    /// Adds `size` to the current thread's stripe and raises `peak` if the
    /// stripe's local net bytes exceed it. Returns the stripe's local net bytes
    /// (or the saturated `alloc_bytes` value once saturated).
    #[inline]
    fn add_live(&self, size: usize) -> usize {
        let stripe = self.stripe();
        if size == 0 {
            let alloc = stripe.alloc_bytes.load(Ordering::Relaxed);
            if alloc >= SATURATED {
                return alloc;
            }
            return alloc.saturating_sub(stripe.free_bytes.load(Ordering::Relaxed));
        }
        let alloc = add_saturating(&stripe.alloc_bytes, size);
        let local_live = if alloc >= SATURATED {
            alloc
        } else {
            alloc.saturating_sub(stripe.free_bytes.load(Ordering::Relaxed))
        };
        self.raise_peak(local_live);
        self.mark_dirty();
        local_live
    }

    /// Advances the allocation count on the current thread's stripe, saturating.
    #[inline]
    fn add_count(&self) {
        add_saturating(&self.stripe().alloc_count, 1);
        self.mark_dirty();
    }

    /// Records `size` released bytes on the current thread's stripe, saturating.
    ///
    /// Frees add to `free_bytes` via [`add_saturating`] instead of subtracting
    /// from a shared live counter with a compare-and-swap loop: the net live
    /// total is computed in [`Counters::snapshot`] by summing all stripes and
    /// flooring at zero, so frees never contend across cores and never wrap.
    #[inline]
    fn dec_live(&self, size: usize) {
        if size == 0 {
            return;
        }
        add_saturating(&self.stripe().free_bytes, size);
        self.mark_dirty();
    }

    /// Raises the peak to `live` if it is higher. Read-only in the common case,
    /// where live oscillates below the peak, so it does not bounce the peak's line.
    #[inline]
    fn raise_peak(&self, live: usize) {
        if live > self.peak.load(Ordering::Relaxed) {
            self.peak.fetch_max(live, Ordering::SeqCst);
        }
    }

    /// Aggregates all stripes in `u128` (see the type's docs on what that does
    /// and does not promise), saturating at `usize::MAX` once `SATURATED` is
    /// reached and flooring net live bytes at zero.
    ///
    /// Uses [`SnapshotCache`] when no counter write has occurred since the
    /// previous snapshot so repeated `Stats()` calls stay O(1) on one cache line.
    #[inline]
    fn snapshot(&self) -> AllocStats {
        let seq1 = self.cache.seq.load(Ordering::Acquire);
        if (seq1 & 1) == 0 && !self.cache.dirty.load(Ordering::Acquire) {
            let live_bytes = self.cache.live_bytes.load(Ordering::Relaxed);
            let peak_bytes = self.cache.peak_bytes.load(Ordering::Relaxed);
            let alloc_count = self.cache.alloc_count.load(Ordering::Relaxed);
            fence(Ordering::Acquire);
            if self.cache.seq.load(Ordering::Relaxed) == seq1 {
                return AllocStats {
                    live_bytes,
                    peak_bytes,
                    alloc_count,
                };
            }
        }
        self.snapshot_slow(seq1)
    }

    #[cold]
    #[inline(never)]
    fn snapshot_slow(&self, seq1: usize) -> AllocStats {
        // Claim the single-publisher slot (even -> odd). If another reader is
        // already publishing, aggregate directly without blocking or clobbering
        // the newer cache entry.
        let claimed = if (seq1 & 1) == 0 {
            self.cache
                .seq
                .compare_exchange(
                    seq1,
                    seq1.wrapping_add(1),
                    Ordering::Acquire,
                    Ordering::Relaxed,
                )
                .is_ok()
        } else {
            false
        };
        if claimed {
            self.cache.dirty.store(false, Ordering::SeqCst);
        }
        let stats = self.aggregate_stripes();
        if claimed {
            fence(Ordering::Release);
            self.cache
                .live_bytes
                .store(stats.live_bytes, Ordering::Relaxed);
            self.cache
                .peak_bytes
                .store(stats.peak_bytes, Ordering::Relaxed);
            self.cache
                .alloc_count
                .store(stats.alloc_count, Ordering::Relaxed);
            self.cache
                .seq
                .store(seq1.wrapping_add(2), Ordering::Release);
        }
        stats
    }

    fn aggregate_stripes(&self) -> AllocStats {
        let mut total_alloc: u128 = 0;
        let mut total_free: u128 = 0;
        let mut total_count: u128 = 0;
        for stripe in &self.stripes {
            total_alloc += stripe.alloc_bytes.load(Ordering::SeqCst) as u128;
            total_free += stripe.free_bytes.load(Ordering::SeqCst) as u128;
            total_count += stripe.alloc_count.load(Ordering::SeqCst) as u128;
        }
        let live_stored = if total_alloc >= SATURATED as u128 {
            SATURATED
        } else {
            total_alloc.saturating_sub(total_free) as usize
        };
        self.raise_peak(live_stored);
        let peak_stored = self.peak.load(Ordering::SeqCst).max(live_stored);
        let count_stored = if total_count >= SATURATED as u128 {
            SATURATED
        } else {
            total_count as usize
        };
        AllocStats {
            live_bytes: reported(live_stored),
            peak_bytes: reported(peak_stored),
            alloc_count: reported(count_stored),
        }
    }
}

/// Set the first time a `Counting` wrapper services an allocation through
/// `GlobalAlloc` (see [`counting_is_active`]).
///
/// `Counting`'s allocator-API path reads it to skip bytes that a counted global
/// allocator below it has already seen, so they are not reported twice. Gusset's
/// buffers do not read it: they allocate from `System` and are always counted
/// (see [`count_buffer_alloc`]).
///
/// Padded: it is read on the allocator-API paths and written once, so it must not
/// sit on a line the counters write on every allocation.
static COUNTING_ACTIVE: Padded<AtomicBool> = Padded::new(AtomicBool::new(false));

#[inline]
fn mark_counting_active() {
    if !COUNTING_ACTIVE.load(Ordering::Relaxed) {
        COUNTING_ACTIVE.store(true, Ordering::Relaxed);
    }
}

/// Reports whether a `Counting` wrapper is installed as the global allocator.
///
/// Inferred: the flag is set by the first allocation any `Counting` serves
/// through `GlobalAlloc`, so a non-global `Counting` called through
/// `GlobalAlloc` sets it too. Only `Counting`'s allocator-API path consults it,
/// to skip bytes a counted global allocator below it already saw; Gusset's own
/// buffers never do (see [`count_buffer_alloc`]).
#[inline]
pub fn counting_is_active() -> bool {
    COUNTING_ACTIVE.load(Ordering::Relaxed)
}

/// Adds `size` to the live counter without wrapping (see [`Counters`] and
/// [`add_saturating`]).
#[inline]
fn add_live_bytes(size: usize) -> usize {
    COUNTERS.add_live(size)
}

/// Advances the allocation count, saturating.
#[inline]
fn add_alloc_count() {
    COUNTERS.add_count();
}

/// Records `size` allocated bytes and one allocation on the current thread's stripe.
#[inline]
fn record_alloc(size: usize) {
    COUNTERS.record_alloc(size);
}

/// Takes `size` off the live counter, flooring at zero.
#[inline]
fn dec_live_bytes(size: usize) {
    COUNTERS.dec_live(size);
}

/// Records `size` freshly allocated bytes that bypassed the global allocator.
///
/// Never skipped, whatever [`counting_is_active`] says: the caller knows these
/// bytes did not pass through an installed `Counting`, so nothing else will
/// count them.
#[inline]
fn count_alloc_always(size: usize) {
    if size != 0 {
        record_alloc(size);
    }
}

/// Moves the live total from `old` to `new` bytes after a resize.
#[inline]
fn count_resize(old: usize, new: usize) {
    if new > old {
        add_live_bytes(new - old);
    } else if old > new {
        dec_live_bytes(old - new);
    }
    add_alloc_count();
}

/// GlobalAlloc wrapper that tracks live bytes, peak bytes, and total allocations.
pub struct Counting<A> {
    inner: A,
}

impl<A> Counting<A> {
    /// Wraps an existing allocator with memory tracking.
    pub const fn new(inner: A) -> Self {
        Self { inner }
    }
}

// SAFETY: `Counting<A>` delegates every `GlobalAlloc` method directly to the
// underlying `A: GlobalAlloc` with identical pointer/layout contracts and only
// updates lock-free atomic accounting counters around those calls.
unsafe impl<A: GlobalAlloc> GlobalAlloc for Counting<A> {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::alloc` preconditions for `layout`;
        // forwarded unchanged to `self.inner`.
        let ptr = unsafe { self.inner.alloc(layout) };
        if !ptr.is_null() {
            record_alloc(size);
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::dealloc` preconditions (`ptr` was
        // allocated by `self.inner` with `layout`); forwarded unchanged.
        unsafe { self.inner.dealloc(ptr, layout) };
        dec_live_bytes(size);
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::alloc_zeroed` preconditions for
        // `layout`; forwarded unchanged to `self.inner`.
        let ptr = unsafe { self.inner.alloc_zeroed(layout) };
        if !ptr.is_null() {
            record_alloc(size);
        }
        ptr
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        mark_counting_active();
        let old_size = layout.size();
        // SAFETY: Caller upholds `GlobalAlloc::realloc` preconditions for `ptr`,
        // `layout`, and `new_size`; forwarded unchanged to `self.inner`.
        let new_ptr = unsafe { self.inner.realloc(ptr, layout, new_size) };
        if !new_ptr.is_null() {
            count_resize(old_size, new_size);
        }
        new_ptr
    }
}

/// Whether `A` is `std::alloc::Global`, whose allocations already pass through
/// an installed `Counting` global allocator.
#[inline]
fn is_global<A: 'static>() -> bool {
    std::any::TypeId::of::<A>() == std::any::TypeId::of::<Global>()
}

/// Whether `A` is [`BufferAlloc`], which counts every byte itself (by hand, or
/// through an installed `Counting` global allocator). Wrapping it in `Counting`
/// used to add the same bytes a second time.
#[inline]
fn counts_itself<A: 'static>() -> bool {
    std::any::TypeId::of::<A>() == std::any::TypeId::of::<BufferAlloc>()
}

/// `Counting` as a per-collection allocator (`Vec::new_in(Counting::new(System))`).
///
/// Counts into the same process-wide totals `gusset_alloc_stats` exports, so
/// memory an engine keeps in a local arena or a `System`-backed collection is
/// visible to `AdviseMemoryLimit` even though it never touches the global
/// allocator.
///
/// Wrapping `Global` while `Counting` is also the `#[global_allocator]` would count
/// every byte twice, as would wrapping [`BufferAlloc`] (which counts itself); both
/// cases are detected and forwarded uncounted. Any other
/// allocator that itself routes to the global allocator has the same problem and
/// cannot be detected — wrap `System`, an arena, or a pool, not a proxy for
/// `Global`.
///
/// Sizes are counted as the layouts the caller passes. A caller that deallocates
/// with a larger size than it requested (the Allocator contract allows up to the
/// returned block length) leaves the live total low, never wrapped: the
/// subtraction saturates.
// SAFETY: `Counting<A>` forwards every `Allocator` operation unchanged to the
// underlying `A: Allocator` (preserving all memory-block validity, alignment,
// and cloning guarantees) and only updates atomic accounting counters.
unsafe impl<A: Allocator + 'static> Allocator for Counting<A> {
    fn allocate(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let block = self.inner.allocate(layout)?;
        self.count_new(layout.size());
        Ok(block)
    }

    fn allocate_zeroed(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let block = self.inner.allocate_zeroed(layout)?;
        self.count_new(layout.size());
        Ok(block)
    }

    unsafe fn deallocate(&self, ptr: NonNull<u8>, layout: Layout) {
        // SAFETY: Caller upholds `Allocator::deallocate` preconditions for
        // `ptr` and `layout`; forwarded unchanged to `self.inner`.
        unsafe { self.inner.deallocate(ptr, layout) };
        if !self.forwards_to_counted_global() {
            dec_live_bytes(layout.size());
        }
    }

    unsafe fn grow(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::grow` preconditions for `ptr`,
        // `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.grow(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }

    unsafe fn grow_zeroed(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::grow_zeroed` preconditions for
        // `ptr`, `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.grow_zeroed(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }

    unsafe fn shrink(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        // SAFETY: Caller upholds `Allocator::shrink` preconditions for `ptr`,
        // `old`, and `new`; forwarded unchanged to `self.inner`.
        let block = unsafe { self.inner.shrink(ptr, old, new) }?;
        self.count_moved(old.size(), new.size());
        Ok(block)
    }
}

impl<A: 'static> Counting<A> {
    #[inline]
    fn forwards_to_counted_global(&self) -> bool {
        counts_itself::<A>() || (is_global::<A>() && counting_is_active())
    }

    #[inline]
    fn count_new(&self, size: usize) {
        if !self.forwards_to_counted_global() {
            count_alloc_always(size);
        }
    }

    #[inline]
    fn count_moved(&self, old: usize, new: usize) {
        if !self.forwards_to_counted_global() {
            count_resize(old, new);
        }
    }
}

/// The allocator behind every Rust-owned buffer Go can see (R16).
///
/// With the stable `Allocator` trait (Rust 1.100+, see [`ALLOCATOR_API`]) an engine
/// builds its output directly in this memory and returns it without a copy:
///
/// ```ignore
/// let mut out: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
/// out.try_reserve(n).map_err(|e| e.to_string())?;
/// out.extend_from_slice(&header);
/// Ok(JobOutput::from(out))
/// ```
///
/// Gusset adopts that allocation as the result buffer: no `memcpy` on the worker,
/// none on the cgo thread, and the pointer Go reads is the one the engine wrote.
/// A plain `Vec<u8>` result above 4 KiB is copied into a buffer instead, because
/// its memory is not 64-byte aligned and was not allocated with the layout the
/// buffer registry frees with.
///
/// Every block is 64-byte aligned ([`BUFFER_ALIGN`]) whatever the requested
/// alignment, comes from `System` (not the global allocator), and is counted in
/// [`get_alloc_stats`] exactly once, by Gusset, whether or not a `Counting`
/// global allocator is installed.
///
/// Growth that fails reports `AllocError`. Use `try_reserve` for sizes derived
/// from input: an infallible `Vec::push` that cannot allocate aborts the whole
/// process, Go included, and no panic firewall can intercept that. The 1 GiB
/// buffer ceiling is enforced when the output is adopted, not here, for the same
/// reason — refusing inside the allocator would turn an oversized result into an
/// abort instead of an error.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash)]
pub struct BufferAlloc;

impl BufferAlloc {
    /// The layout this allocator really uses for `layout`: same size, alignment
    /// raised to [`BUFFER_ALIGN`]. `None` when rounding would overflow `isize`.
    #[inline]
    pub fn buffer_layout(layout: Layout) -> Option<Layout> {
        layout.align_to(BUFFER_ALIGN).ok()
    }
}

// SAFETY: `BufferAlloc` is a stateless ZST (`Copy`) that delegates all
// allocations to `System` with alignment raised to at least `BUFFER_ALIGN`
// (which satisfies every requested alignment) and applies the exact same
// `buffer_layout` transformation on `deallocate`, `grow`, `grow_zeroed`, and
// `shrink`.
unsafe impl Allocator for BufferAlloc {
    fn allocate(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let real = Self::buffer_layout(layout).ok_or(AllocError)?;
        let block = System.allocate(real)?;
        count_buffer_alloc(real.size());
        Ok(block)
    }

    fn allocate_zeroed(&self, layout: Layout) -> Result<NonNull<[u8]>, AllocError> {
        let real = Self::buffer_layout(layout).ok_or(AllocError)?;
        let block = System.allocate_zeroed(real)?;
        count_buffer_alloc(real.size());
        Ok(block)
    }

    unsafe fn deallocate(&self, ptr: NonNull<u8>, layout: Layout) {
        // Cannot fail: the same size rounded successfully when it was allocated.
        // Leaking is the safe answer if it ever did, never a mismatched free.
        if let Some(real) = Self::buffer_layout(layout) {
            // SAFETY: Caller guarantees `ptr` was allocated by `BufferAlloc`
            // with a layout fitting `layout`; `real` applies the same alignment
            // floor used during allocation, so `real` fits the `System` block.
            unsafe { System.deallocate(ptr, real) };
            count_buffer_dealloc(real.size());
        }
    }

    unsafe fn grow(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::grow` preconditions (`n.size() >= o.size()`
        // since `buffer_layout` preserves size), and `o` matches the alignment
        // floor used when `ptr` was allocated from `System`.
        let block = unsafe { System.grow(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }

    unsafe fn grow_zeroed(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::grow_zeroed` preconditions
        // (`n.size() >= o.size()`), and `o` matches the alignment floor used
        // when `ptr` was allocated from `System`.
        let block = unsafe { System.grow_zeroed(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }

    unsafe fn shrink(
        &self,
        ptr: NonNull<u8>,
        old: Layout,
        new: Layout,
    ) -> Result<NonNull<[u8]>, AllocError> {
        let (o, n) = Self::pair(old, new)?;
        // SAFETY: Caller upholds `Allocator::shrink` preconditions
        // (`n.size() <= o.size()`), and `o` matches the alignment floor used
        // when `ptr` was allocated from `System`.
        let block = unsafe { System.shrink(ptr, o, n) }?;
        count_resize(o.size(), n.size());
        Ok(block)
    }
}

impl BufferAlloc {
    #[inline]
    fn pair(old: Layout, new: Layout) -> Result<(Layout, Layout), AllocError> {
        let o = Self::buffer_layout(old).ok_or(AllocError)?;
        let n = Self::buffer_layout(new).ok_or(AllocError)?;
        Ok((o, n))
    }
}

/// Returns current allocator statistics without performing any allocations.
///
/// The three fields are read one after another, not as one atomic snapshot, so
/// under concurrent allocation they can describe slightly different moments (and
/// `peak_bytes` can briefly trail `live_bytes`). Each field is exact until it
/// saturates and then reads `usize::MAX`.
#[inline]
pub fn get_alloc_stats() -> AllocStats {
    COUNTERS.snapshot()
}

/// Counts `size` bytes of Gusset buffer memory. Always counted here.
///
/// Buffer memory ([`BufferAlloc`] and every `RawBuffer`) comes from `System`,
/// never from the global allocator, so no installed `Counting` sees it and
/// nothing else counts it. That makes the count independent of
/// `COUNTING_ACTIVE`, which is inferred and can flip late (a non-global
/// `Counting` called through `GlobalAlloc`); consulting it at free time left
/// buffers counted forever once it flipped.
#[inline]
pub fn count_buffer_alloc(size: usize) {
    if size != 0 {
        record_alloc(size);
    }
}

/// Uncounts `size` bytes of Gusset buffer memory (see [`count_buffer_alloc`]).
#[inline]
pub fn count_buffer_dealloc(size: usize) {
    if size != 0 {
        dec_live_bytes(size);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// One test, not four: the counters are process globals, so parallel tests in
    /// this binary would read each other's deltas. Everything here is expressed as a
    /// delta for the same reason.
    #[test]
    fn accounting_is_balanced_saturating_and_peak_monotonic() {
        // Gusset installs no global allocator (DECISIONS 2026-09-20); the
        // adopter does. A library that installed one would count every heap
        // allocation in this binary under the deltas below.
        assert!(
            !counting_is_active(),
            "the library under test must not install a global allocator"
        );

        let before = get_alloc_stats();

        count_buffer_alloc(4096);
        let after_alloc = get_alloc_stats();
        assert_eq!(
            after_alloc.live_bytes,
            before.live_bytes + 4096,
            "an allocation must raise live bytes by exactly its size"
        );
        assert_eq!(
            after_alloc.alloc_count,
            before.alloc_count + 1,
            "allocation count must advance once per allocation"
        );
        assert!(
            after_alloc.peak_bytes >= after_alloc.live_bytes,
            "peak must never read below live"
        );

        count_buffer_dealloc(4096);
        let after_free = get_alloc_stats();
        assert_eq!(
            after_free.live_bytes, before.live_bytes,
            "alloc then free must return live bytes to where they started"
        );
        assert!(
            after_free.peak_bytes >= after_alloc.peak_bytes,
            "peak is a high-water mark and must not fall when memory is released"
        );

        // A free larger than the live total must saturate at zero rather than wrap.
        // `live_bytes` is a usize read by AdviseMemoryLimit as a signed budget; an
        // underflow there would subtract roughly 16 EiB from the Go heap limit.
        // Restore this stripe's `free_bytes` afterwards: a synthetic over-release
        // leaves `total_free > total_alloc` on the process-wide counters, which
        // would hide later deltas in this binary.
        let stripe = COUNTERS.stripe();
        let saved_free = stripe.free_bytes.load(Ordering::Relaxed);
        let live_now = get_alloc_stats().live_bytes;
        count_buffer_dealloc(live_now.saturating_add(1 << 20));
        let over_released = get_alloc_stats().live_bytes;
        stripe.free_bytes.store(saved_free, Ordering::Relaxed);
        COUNTERS.cache.dirty.store(true, Ordering::Release);
        assert_eq!(
            over_released, 0,
            "over-release must saturate at zero, never wrap around"
        );

        // `fetch_add` + `wrapping_add` turns a counter near usize::MAX into a
        // small live total. AdviseMemoryLimit then treats a saturated Rust heap
        // as nearly empty and raises the Go limit. Saturation must stick at
        // the top, and this probe must restore the globals before it returns:
        // they are process-wide and a later test reads the delta.
        let saved_alloc = stripe.alloc_bytes.swap(usize::MAX - 8, Ordering::Relaxed);
        let saved_peak = COUNTERS.peak.swap(0, Ordering::Relaxed);
        let saved_count = stripe.alloc_count.load(Ordering::Relaxed);
        count_buffer_alloc(64);
        let saturated = get_alloc_stats().live_bytes;
        stripe.alloc_bytes.store(saved_alloc, Ordering::Relaxed);
        COUNTERS.peak.store(saved_peak, Ordering::Relaxed);
        stripe.alloc_count.store(saved_count, Ordering::Relaxed);
        COUNTERS.cache.dirty.store(true, Ordering::Release);
        assert_eq!(
            saturated,
            usize::MAX,
            "live bytes must saturate at usize::MAX; wrapping reports a tiny heap"
        );
    }

    // The tests below run on private `Counters`, never the process-wide one: the
    // other lib tests allocate buffers, and a test that parks the shared total near
    // usize::MAX or zero would corrupt theirs (and theirs, its).

    /// Threads and iterations for the concurrent tests. Miri runs them too
    /// (nightly.yml), a few orders of magnitude slower.
    const THREADS: usize = 4;
    const ITERS: usize = if cfg!(miri) { 40 } else { 20_000 };

    /// Runs `body` on `THREADS` threads while a reader samples `sample` until they
    /// finish, and returns every sample. The reader is how a value that is wrong
    /// only between two operations gets seen.
    fn race<S: Send>(body: impl Fn(usize) + Sync, sample: impl Fn() -> S + Sync) -> Vec<S> {
        let done = std::sync::atomic::AtomicBool::new(false);
        std::thread::scope(|scope| {
            let reader = scope.spawn(|| {
                let mut seen = Vec::new();
                while !done.load(Ordering::Relaxed) {
                    seen.push(sample());
                    std::thread::yield_now();
                }
                seen.push(sample());
                seen
            });
            let workers: Vec<_> = (0..THREADS)
                .map(|t| {
                    let body = &body;
                    scope.spawn(move || body(t))
                })
                .collect();
            // Every worker is joined and `done` set before anything can panic, so a
            // failing worker cannot leave the reader spinning and hang the scope.
            let joined: Vec<bool> = workers
                .into_iter()
                .map(|worker| worker.join().is_ok())
                .collect();
            done.store(true, Ordering::Relaxed);
            assert!(joined.iter().all(|&ok| ok), "a worker thread panicked");
            let Ok(seen) = reader.join() else {
                panic!("the reader thread panicked");
            };
            seen
        })
    }

    #[test]
    fn counters_do_not_share_a_cache_line() {
        assert_eq!(align_of::<Counters>(), 128);
        assert_eq!(align_of::<Padded<Stripe>>(), 128);
        assert_eq!(size_of::<Padded<Stripe>>(), 128);
        assert_eq!(align_of::<Padded<AtomicBool>>(), 128);
        assert!(size_of::<Stripe>() <= 128);
        assert!(
            std::mem::offset_of!(Counters, peak) - std::mem::offset_of!(Counters, stripes)
                >= STRIPE_COUNT * 128,
            "peak is read on every allocation and must not share a line with any stripe"
        );
        assert!(
            std::mem::offset_of!(Counters, cache) - std::mem::offset_of!(Counters, peak) >= 128,
            "snapshot cache must sit on its own cache line, separate from peak and stripes"
        );
        assert!(size_of::<SnapshotCache>() <= 64);
        // The C ABI struct is untouched by any of this.
        assert_eq!(size_of::<AllocStats>(), 3 * size_of::<usize>());
    }

    #[test]
    fn live_never_wraps_when_adds_start_above_the_saturation_bound() {
        // A saturated heap: every add takes the compare-and-swap path and must leave
        // the stripe total where it is. A plain `fetch_add` wraps it to a small number,
        // which AdviseMemoryLimit reads as an empty heap.
        let start = usize::MAX - 10_000;
        let c = Counters::new();
        for stripe in &c.stripes {
            stripe.alloc_bytes.store(start, Ordering::Relaxed);
        }
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || {
                c.stripes
                    .iter()
                    .map(|s| s.alloc_bytes.load(Ordering::Relaxed))
                    .min()
                    .unwrap_or(0)
            },
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw a stripe alloc_bytes below where it started: it wrapped"
        );
        assert_eq!(c.snapshot().live_bytes, usize::MAX);
        assert_eq!(c.snapshot().peak_bytes, usize::MAX);
    }

    #[test]
    fn live_saturates_across_the_bound_while_adds_race() {
        // Adds that start below the bound and cross it together: the `fetch_add`
        // path, with room for the adds already in flight when it is crossed.
        let start = SATURATED - 1_000;
        let c = Counters::new();
        for stripe in &c.stripes {
            stripe.alloc_bytes.store(start, Ordering::Relaxed);
        }
        // Each thread has at most one 64-byte add in flight past the bound
        // (add_saturating's argument, with this test's add size for FAST_ADD_MAX).
        let ceiling = SATURATED + THREADS * 64;
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || {
                let mut lo = usize::MAX;
                let mut hi = 0usize;
                for s in &c.stripes {
                    let v = s.alloc_bytes.load(Ordering::Relaxed);
                    lo = lo.min(v);
                    hi = hi.max(v);
                }
                (lo, hi)
            },
        );
        assert!(
            seen.iter().all(|&(lo, _)| lo >= start),
            "a reader saw a stripe fall below its start: it wrapped"
        );
        assert!(
            seen.iter().all(|&(_, hi)| hi <= ceiling),
            "a stripe passed the headroom add_saturating's argument allows"
        );
        assert!(
            c.stripes
                .iter()
                .any(|s| s.alloc_bytes.load(Ordering::Relaxed) >= SATURATED),
            "adds past the bound must reach it"
        );
        assert_eq!(c.snapshot().live_bytes, usize::MAX);
    }

    #[test]
    fn a_large_add_stops_at_the_saturation_bound() {
        // Headroom for the adds in flight only exists if the compare-and-swap path
        // never writes above the bound, whatever the size it is given.
        for size in [usize::MAX, usize::MAX / 2, FAST_ADD_MAX + 1] {
            let c = Counters::new();
            c.stripe().alloc_bytes.store(100, Ordering::Relaxed);
            let after = c.add_live(size);
            let stored = c.stripe().alloc_bytes.load(Ordering::Relaxed);
            assert!(stored <= SATURATED, "size {size}: stored {stored}");
            assert_eq!(after, stored);
            if size >= SATURATED {
                assert_eq!(c.snapshot().live_bytes, usize::MAX, "size {size}");
            }
        }
    }

    #[test]
    fn a_fast_add_is_exact_below_the_bound() {
        let c = Counters::new();
        assert_eq!(c.add_live(64), 64);
        assert_eq!(c.add_live(FAST_ADD_MAX), 64 + FAST_ADD_MAX);
        assert_eq!(c.add_live(0), 64 + FAST_ADD_MAX);
        assert_eq!(c.snapshot().live_bytes, 64 + FAST_ADD_MAX);
    }

    #[test]
    fn dec_floors_at_zero_while_frees_race() {
        // More bytes freed than were ever counted, from several threads. A
        // `fetch_sub` wraps the total to nearly usize::MAX, which AdviseMemoryLimit
        // reads as a saturated heap and answers by pinning the Go limit to its
        // floor.
        let start = 1_000;
        let c = Counters::new();
        c.stripes[0].alloc_bytes.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.dec_live(64);
                }
            },
            || c.snapshot().live_bytes,
        );
        assert!(
            seen.iter().all(|&v| v <= start),
            "a reader saw the live total above where it started: a free wrapped it"
        );
        assert_eq!(c.snapshot().live_bytes, 0);
    }

    #[test]
    fn alloc_and_free_balance_exactly_under_contention() {
        let c = Counters::new();
        race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                    c.add_count();
                    c.dec_live(64);
                }
            },
            || (),
        );
        let stats = c.snapshot();
        assert_eq!(stats.live_bytes, 0);
        assert_eq!(stats.alloc_count, THREADS * ITERS);
    }

    #[test]
    fn cross_stripe_alloc_and_free_balance_exactly() {
        // One thread allocates into its stripe and a different thread frees into
        // another stripe whose `free_bytes` exceeds its own `alloc_bytes` (0).
        // `snapshot` must aggregate across all stripes before subtracting.
        let c = Counters::new();
        const ALLOCS: usize = if cfg!(miri) { 40 } else { 4_000 };
        std::thread::scope(|scope| {
            let producer = scope.spawn(|| {
                for _ in 0..ALLOCS {
                    c.add_live(128);
                    c.add_count();
                }
            });
            assert!(producer.join().is_ok(), "producer thread panicked");
        });
        assert_eq!(c.snapshot().live_bytes, ALLOCS * 128);

        std::thread::scope(|scope| {
            let consumer = scope.spawn(|| {
                for _ in 0..ALLOCS {
                    c.dec_live(128);
                }
            });
            assert!(consumer.join().is_ok(), "consumer thread panicked");
        });
        let stats = c.snapshot();
        assert_eq!(stats.live_bytes, 0);
        assert_eq!(stats.alloc_count, ALLOCS);
        assert!(stats.peak_bytes >= ALLOCS * 128);
    }

    #[test]
    fn multi_stripe_sum_saturates_and_updates_peak() {
        // Neither stripe individually reaches `SATURATED`, but their sum does.
        let c = Counters::new();
        let half = (SATURATED / 2) + 100;
        c.stripes[0].alloc_bytes.store(half, Ordering::Relaxed);
        c.stripes[1].alloc_bytes.store(half, Ordering::Relaxed);
        c.stripes[0].alloc_count.store(half, Ordering::Relaxed);
        c.stripes[1].alloc_count.store(half, Ordering::Relaxed);
        let stats = c.snapshot();
        assert_eq!(stats.live_bytes, usize::MAX);
        assert_eq!(stats.peak_bytes, usize::MAX);
        assert_eq!(stats.alloc_count, usize::MAX);

        // Multi-stripe aggregate below saturation raises `peak` on `snapshot`
        // and retains that peak after cross-stripe release.
        let c2 = Counters::new();
        c2.stripes[0].alloc_bytes.store(1_000, Ordering::Relaxed);
        c2.stripes[1].alloc_bytes.store(2_000, Ordering::Relaxed);
        let mid = c2.snapshot();
        assert_eq!(mid.live_bytes, 3_000);
        assert_eq!(mid.peak_bytes, 3_000);
        c2.stripes[2].free_bytes.store(3_000, Ordering::Relaxed);
        c2.cache.dirty.store(true, Ordering::Release);
        let end = c2.snapshot();
        assert_eq!(end.live_bytes, 0);
        assert_eq!(end.peak_bytes, 3_000);
    }

    #[test]
    fn snapshot_cache_serves_clean_reads_and_invalidates_on_writes() {
        let c = Counters::new();
        assert!(c.cache.dirty.load(Ordering::Relaxed));

        let s0 = c.snapshot();
        assert_eq!(s0, AllocStats::default());
        assert!(!c.cache.dirty.load(Ordering::Relaxed));
        let seq_after_first = c.cache.seq.load(Ordering::Relaxed);
        assert_eq!(seq_after_first & 1, 0);

        // Repeated clean snapshots must hit the cache without advancing `seq`.
        assert_eq!(c.snapshot(), s0);
        assert_eq!(c.cache.seq.load(Ordering::Relaxed), seq_after_first);

        // Any write must mark the cache dirty and be visible on the next snapshot.
        c.record_alloc(256);
        assert!(c.cache.dirty.load(Ordering::Relaxed));
        let s1 = c.snapshot();
        assert_eq!(s1.live_bytes, 256);
        assert_eq!(s1.peak_bytes, 256);
        assert_eq!(s1.alloc_count, 1);
        assert!(!c.cache.dirty.load(Ordering::Relaxed));

        c.dec_live(256);
        assert!(c.cache.dirty.load(Ordering::Relaxed));
        let s2 = c.snapshot();
        assert_eq!(s2.live_bytes, 0);
        assert_eq!(s2.peak_bytes, 256);
        assert_eq!(s2.alloc_count, 1);
        assert!(!c.cache.dirty.load(Ordering::Relaxed));

        // Concurrent writers + concurrent readers must never leave a stale cache
        // once all writers finish.
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.record_alloc(64);
                    c.dec_live(64);
                }
            },
            || c.snapshot(),
        );
        assert!(!seen.is_empty());
        let final_stats = c.snapshot();
        assert_eq!(final_stats.live_bytes, 0);
        assert_eq!(final_stats.alloc_count, 1 + THREADS * ITERS);
        assert_eq!(c.snapshot(), final_stats);
    }

    #[test]
    fn peak_is_at_least_every_live_total_a_thread_published() {
        // `add_live` returns the local net total its own add produced. Once the
        // threads are done, the peak must cover the highest of those: it is raised
        // after the add, so only a quiescent read can promise it.
        let c = Counters::new();
        let highest: Vec<AtomicUsize> = (0..THREADS).map(|_| AtomicUsize::new(0)).collect();
        race(
            |t| {
                for _ in 0..ITERS {
                    let live = c.add_live(64);
                    highest[t].fetch_max(live, Ordering::Relaxed);
                    c.dec_live(64);
                }
            },
            || (),
        );
        let peak = c.peak.load(Ordering::Relaxed);
        for (t, h) in highest.iter().enumerate() {
            let h = h.load(Ordering::Relaxed);
            assert!(peak >= h, "thread {t} saw {h} live bytes, peak is {peak}");
        }
        assert!(peak >= 64, "peak must have moved off zero");
    }

    #[test]
    fn count_never_wraps_when_it_starts_above_the_saturation_bound() {
        let start = usize::MAX - 3;
        let c = Counters::new();
        for stripe in &c.stripes {
            stripe.alloc_count.store(start, Ordering::Relaxed);
        }
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || {
                c.stripes
                    .iter()
                    .map(|s| s.alloc_count.load(Ordering::Relaxed))
                    .min()
                    .unwrap_or(0)
            },
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw a stripe allocation count below where it started: it wrapped"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }

    #[test]
    fn count_saturates_across_the_bound_while_increments_race() {
        let start = SATURATED - 5;
        let c = Counters::new();
        for stripe in &c.stripes {
            stripe.alloc_count.store(start, Ordering::Relaxed);
        }
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || {
                let mut lo = usize::MAX;
                let mut hi = 0usize;
                for s in &c.stripes {
                    let v = s.alloc_count.load(Ordering::Relaxed);
                    lo = lo.min(v);
                    hi = hi.max(v);
                }
                (lo, hi)
            },
        );
        assert!(seen.iter().all(|&(lo, _)| lo >= start));
        assert!(
            seen.iter().all(|&(_, hi)| hi <= SATURATED + THREADS),
            "stripe count exceeded the headroom for in-flight adds"
        );
        assert!(
            c.stripes
                .iter()
                .any(|s| s.alloc_count.load(Ordering::Relaxed) >= SATURATED),
            "counts past the bound must reach it"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }
}
