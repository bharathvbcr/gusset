//! Allocator accounting wrapper and stats export (R4).
#![allow(unsafe_code)]

use std::alloc::{GlobalAlloc, Layout};
use std::cell::Cell;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::OnceLock;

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

/// Number of exclusive per-thread accounting slots before falling back to
/// [`OverflowStripe`].
const NUM_SLOTS: usize = 64;

/// Sentinel `THREAD_SLOT` value: this OS thread has not yet attempted to claim
/// a slot in [`COUNTERS`].
const SLOT_UNINITIALIZED: u8 = u8::MAX;

/// Sentinel `THREAD_SLOT` value: route updates to [`COUNTERS`]'s
/// [`OverflowStripe`] (either all slots were occupied, we are inside slot-key
/// initialization, or this thread has already flushed its slot on exit).
const SLOT_OVERFLOW: u8 = u8::MAX - 1;

const _: () = assert!(NUM_SLOTS < SLOT_OVERFLOW as usize);

/// Exclusive single-writer counters owned by at most one live OS thread.
///
/// The owning thread updates `alloc_bytes`, `free_bytes`, and `alloc_count`
/// with plain relaxed loads and stores (no atomic RMWs). Concurrent readers in
/// [`Counters::snapshot`] perform relaxed loads; when the owning thread exits,
/// [`slot_thread_exit`] flushes the net delta into [`OverflowStripe`], zeroes
/// the fields, and releases `in_use` with `Ordering::Release`.
struct ThreadSlot {
    in_use: AtomicBool,
    alloc_bytes: AtomicUsize,
    free_bytes: AtomicUsize,
    alloc_count: AtomicUsize,
}

impl ThreadSlot {
    const fn new() -> Self {
        Self {
            in_use: AtomicBool::new(false),
            alloc_bytes: AtomicUsize::new(0),
            free_bytes: AtomicUsize::new(0),
            alloc_count: AtomicUsize::new(0),
        }
    }
}

/// Shared fallback stripe used when all [`NUM_SLOTS`] thread slots are claimed,
/// during thread teardown after a slot flushes, or to hold deltas flushed from
/// exited threads.
struct OverflowStripe {
    alloc_bytes: AtomicUsize,
    free_bytes: AtomicUsize,
    alloc_count: AtomicUsize,
}

impl OverflowStripe {
    const fn new() -> Self {
        Self {
            alloc_bytes: AtomicUsize::new(0),
            free_bytes: AtomicUsize::new(0),
            alloc_count: AtomicUsize::new(0),
        }
    }
}

/// The counters every allocation and free passes through, process-wide.
///
/// # Layout
///
/// Each active OS thread claims one [`Padded<ThreadSlot>`] on first use and
/// updates it with plain relaxed loads and stores, avoiding both cross-core
/// cache-line bouncing and hot-path atomic RMWs. If all [`NUM_SLOTS`] slots are
/// claimed, or after a thread flushes its slot during exit, updates fall back
/// to [`OverflowStripe`] via [`add_saturating`]. `peak` sits on its own padded
/// line and is updated only when [`Counters::snapshot`] observes a higher live
/// total.
///
/// # Saturation
///
/// None of the counters wraps, and none reads small after reaching the top. A
/// wrapped live total would make `AdviseMemoryLimit` see a saturated Rust heap
/// as nearly empty and raise the Go limit. Each slot saturates with
/// `saturating_add`, [`OverflowStripe`] uses [`add_saturating`], and
/// [`Counters::snapshot`] sums all 65 stripes in `u128`, floors underflow at
/// zero, and reports any total at or above [`SATURATED`] as `usize::MAX`.
///
/// # Reading
///
/// [`Counters::snapshot`] sums all slots and the overflow stripe with relaxed
/// loads. It is not an atomic snapshot across threads, and never was, but once
/// allocating threads are quiescent it returns exact `live_bytes` and
/// `alloc_count`, and `peak_bytes` is monotonically non-decreasing and always
/// at least the reported `live_bytes`.
struct Counters {
    slots: [Padded<ThreadSlot>; NUM_SLOTS],
    overflow: Padded<OverflowStripe>,
    peak: Padded<AtomicUsize>,
}

static COUNTERS: Counters = Counters::new();

thread_local! {
    /// Cached slot index into [`COUNTERS`] for the current OS thread:
    /// - `0..NUM_SLOTS`: exclusive `ThreadSlot` owned by this thread.
    /// - [`SLOT_UNINITIALIZED`]: thread has not yet attempted to claim a slot.
    /// - [`SLOT_OVERFLOW`]: route directly to `COUNTERS.overflow`.
    ///
    /// R7 forbids `thread_local!` for cross-call FFI state because Go
    /// goroutines migrate between OS threads. This is not FFI state: it is
    /// purely a per-OS-thread accounting shard whose deltas are summed
    /// process-wide in [`Counters::snapshot`], so goroutine migration is
    /// transparent.
    ///
    /// `const { Cell::new(...) }` has no Rust TLS destructor (`Drop`), so
    /// reading it inside `Counting as GlobalAlloc` never allocates or
    /// deadlocks. Thread-exit reclamation uses POSIX `pthread_key_create`
    /// instead.
    static THREAD_SLOT: Cell<u8> = const { Cell::new(SLOT_UNINITIALIZED) };
}

static SLOT_EXIT_KEY: OnceLock<Option<libc::pthread_key_t>> = OnceLock::new();

/// POSIX thread-exit destructor registered with `pthread_key_create`.
///
/// Flushes the exiting thread's slot into `COUNTERS.overflow`, releases the
/// slot for future threads, and pins `THREAD_SLOT` to [`SLOT_OVERFLOW`] so any
/// allocations occurring later in thread teardown route safely to overflow.
unsafe extern "C" fn slot_thread_exit(arg: *mut libc::c_void) {
    let raw = arg.addr();
    if raw == 0 {
        return;
    }
    let idx = raw - 1;
    if idx < NUM_SLOTS {
        THREAD_SLOT.with(|cell| cell.set(SLOT_OVERFLOW));
        COUNTERS.flush_slot(idx);
    }
}

fn slot_exit_key() -> Option<libc::pthread_key_t> {
    *SLOT_EXIT_KEY.get_or_init(|| {
        let mut key: libc::pthread_key_t = 0;
        // SAFETY: `key` is a valid out-pointer and `slot_thread_exit` has the
        // `unsafe extern "C" fn(*mut c_void)` signature required by POSIX.
        let rc = unsafe { libc::pthread_key_create(&mut key, Some(slot_thread_exit)) };
        if rc == 0 {
            Some(key)
        } else {
            None
        }
    })
}

/// Claims a free slot in [`COUNTERS`] for the current OS thread and registers
/// its POSIX thread-exit destructor.
#[cold]
#[inline(never)]
fn claim_global_slot() -> Option<usize> {
    // Re-entrancy guard: if `Counting` is the `#[global_allocator]` and
    // `pthread_setspecific` allocates (e.g. glibc's 2nd-level TSD block when
    // >32 keys exist), the re-entrant allocation sees `SLOT_OVERFLOW` and
    // routes to `COUNTERS.overflow` instead of recursing.
    THREAD_SLOT.with(|cell| cell.set(SLOT_OVERFLOW));

    let key = slot_exit_key()?;
    let idx = COUNTERS.claim_slot()?;

    // Pass `idx + 1` as a non-null provenance-free sentinel so POSIX invokes
    // `slot_thread_exit` on thread exit without ever dereferencing the pointer.
    let tag = std::ptr::without_provenance::<libc::c_void>(idx + 1);
    // SAFETY: `key` was created by `pthread_key_create` in `slot_exit_key`,
    // and `slot_thread_exit` only recovers `tag.addr()`.
    let rc = unsafe { libc::pthread_setspecific(key, tag) };
    if rc != 0 {
        COUNTERS.slots[idx].in_use.store(false, Ordering::Release);
        return None;
    }

    THREAD_SLOT.with(|cell| cell.set(idx as u8));
    Some(idx)
}

/// Returns the current OS thread's claimed slot index in [`COUNTERS`], or
/// `None` if updates should go to `COUNTERS.overflow`.
#[inline]
fn current_global_slot() -> Option<usize> {
    let state = THREAD_SLOT.with(Cell::get);
    if (state as usize) < NUM_SLOTS {
        return Some(state as usize);
    }
    if state == SLOT_OVERFLOW {
        return None;
    }
    claim_global_slot()
}

/// Counters stop counting here: a stored value at or above this reads as
/// `usize::MAX` (see [`reported_u128`]), and a saturating add never writes a value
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

/// What a reader sees for an aggregated `u128` total: `usize::MAX` once it has
/// reached [`SATURATED`], otherwise the exact `usize` value.
#[inline]
fn reported_u128(total: u128) -> usize {
    if total >= SATURATED as u128 {
        usize::MAX
    } else {
        total as usize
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
        return cell.fetch_add(n, Ordering::Relaxed).saturating_add(n);
    }
    let mut current = seen;
    loop {
        if current >= SATURATED {
            return current;
        }
        let next = current.saturating_add(n).min(SATURATED);
        match cell.compare_exchange_weak(current, next, Ordering::Relaxed, Ordering::Relaxed) {
            Ok(_) => return next,
            Err(actual) => current = actual,
        }
    }
}

impl Counters {
    const fn new() -> Self {
        Self {
            slots: [const { Padded::new(ThreadSlot::new()) }; NUM_SLOTS],
            overflow: Padded::new(OverflowStripe::new()),
            peak: Padded::new(AtomicUsize::new(0)),
        }
    }

    /// Claims one free [`ThreadSlot`] via `compare_exchange` with `Acquire`
    /// ordering to synchronize with the previous owner's `Release` in
    /// [`Self::flush_slot`].
    fn claim_slot(&self) -> Option<usize> {
        for (idx, slot) in self.slots.iter().enumerate() {
            if !slot.in_use.load(Ordering::Relaxed)
                && slot
                    .in_use
                    .compare_exchange(false, true, Ordering::Acquire, Ordering::Relaxed)
                    .is_ok()
            {
                return Some(idx);
            }
        }
        None
    }

    /// Flushes `self.slots[idx]` into `self.overflow`, zeroes the slot, and
    /// releases `in_use` with `Ordering::Release`.
    ///
    /// Flushes the net `alloc_bytes` / `free_bytes` difference so balanced
    /// short-lived threads do not drift `overflow` toward [`SATURATED`].
    fn flush_slot(&self, idx: usize) {
        let slot = &self.slots[idx];
        let alloc_bytes = slot.alloc_bytes.load(Ordering::Relaxed);
        let free_bytes = slot.free_bytes.load(Ordering::Relaxed);
        let alloc_count = slot.alloc_count.load(Ordering::Relaxed);

        if alloc_bytes >= free_bytes {
            let net = alloc_bytes - free_bytes;
            if net != 0 {
                add_saturating(&self.overflow.alloc_bytes, net);
            }
        } else {
            let net = free_bytes - alloc_bytes;
            add_saturating(&self.overflow.free_bytes, net);
        }
        if alloc_count != 0 {
            add_saturating(&self.overflow.alloc_count, alloc_count);
        }

        // Zero `free_bytes` before `alloc_bytes` so a concurrent `snapshot`
        // never transiently under-reports live bytes while the slot clears.
        slot.free_bytes.store(0, Ordering::Relaxed);
        slot.alloc_bytes.store(0, Ordering::Relaxed);
        slot.alloc_count.store(0, Ordering::Relaxed);
        slot.in_use.store(false, Ordering::Release);
    }

    /// Resolves the slot index for `self`: the thread-local slot when `self`
    /// is the process-wide [`COUNTERS`], or `None` for isolated test instances.
    #[inline]
    fn thread_slot(&self) -> Option<usize> {
        if std::ptr::eq(self, &COUNTERS) {
            current_global_slot()
        } else {
            None
        }
    }

    #[cold]
    #[inline(never)]
    fn add_live_overflow(&self, size: usize) {
        add_saturating(&self.overflow.alloc_bytes, size);
    }

    #[cold]
    #[inline(never)]
    fn add_count_overflow(&self) {
        add_saturating(&self.overflow.alloc_count, 1);
    }

    #[cold]
    #[inline(never)]
    fn dec_live_overflow(&self, size: usize) {
        add_saturating(&self.overflow.free_bytes, size);
    }

    /// Adds `size` to `alloc_bytes` in `slot`, or `self.overflow` when `None`.
    #[inline]
    fn add_live_in_slot(&self, slot: Option<usize>, size: usize) {
        if size == 0 {
            return;
        }
        match slot {
            Some(idx) => {
                let s = &self.slots[idx];
                let cur = s.alloc_bytes.load(Ordering::Relaxed);
                s.alloc_bytes
                    .store(cur.saturating_add(size), Ordering::Relaxed);
            }
            None => self.add_live_overflow(size),
        }
    }

    /// Advances `alloc_count` in `slot`, or `self.overflow` when `None`.
    #[inline]
    fn add_count_in_slot(&self, slot: Option<usize>) {
        match slot {
            Some(idx) => {
                let s = &self.slots[idx];
                let cur = s.alloc_count.load(Ordering::Relaxed);
                s.alloc_count
                    .store(cur.saturating_add(1), Ordering::Relaxed);
            }
            None => self.add_count_overflow(),
        }
    }

    /// Adds `size` to `free_bytes` in `slot`, or `self.overflow` when `None`.
    #[inline]
    fn dec_live_in_slot(&self, slot: Option<usize>, size: usize) {
        if size == 0 {
            return;
        }
        match slot {
            Some(idx) => {
                let s = &self.slots[idx];
                let cur = s.free_bytes.load(Ordering::Relaxed);
                s.free_bytes
                    .store(cur.saturating_add(size), Ordering::Relaxed);
            }
            None => self.dec_live_overflow(size),
        }
    }

    /// Records an allocation of `size` bytes, advancing `alloc_bytes` (when
    /// non-zero) and `alloc_count` in a single slot lookup.
    #[inline]
    fn add_alloc(&self, size: usize) {
        match self.thread_slot() {
            Some(idx) => {
                let s = &self.slots[idx];
                if size != 0 {
                    let cur = s.alloc_bytes.load(Ordering::Relaxed);
                    s.alloc_bytes
                        .store(cur.saturating_add(size), Ordering::Relaxed);
                }
                let count = s.alloc_count.load(Ordering::Relaxed);
                s.alloc_count
                    .store(count.saturating_add(1), Ordering::Relaxed);
            }
            None => {
                if size != 0 {
                    self.add_live_overflow(size);
                }
                self.add_count_overflow();
            }
        }
    }

    /// Adds `size` to the live total.
    #[inline]
    fn add_live(&self, size: usize) {
        self.add_live_in_slot(self.thread_slot(), size);
    }

    /// Advances the allocation count, saturating.
    #[inline]
    fn add_count(&self) {
        self.add_count_in_slot(self.thread_slot());
    }

    /// Records `size` freed bytes. Underflow is floored at zero in
    /// [`Self::snapshot`].
    #[inline]
    fn dec_live(&self, size: usize) {
        self.dec_live_in_slot(self.thread_slot(), size);
    }

    /// Raises `self.peak` to `live` if it is higher and returns the resulting
    /// peak (at least `live`).
    #[inline]
    fn raise_peak(&self, live: usize) -> usize {
        let cur = self.peak.load(Ordering::Relaxed);
        if live > cur {
            self.peak.fetch_max(live, Ordering::Relaxed).max(live)
        } else {
            cur
        }
    }

    /// Sums `alloc_bytes`, `free_bytes`, and `alloc_count` across all 64 slots
    /// and [`OverflowStripe`] in `u128`, raises `peak` if `live_bytes` exceeds
    /// it, saturates totals at or above [`SATURATED`] to `usize::MAX`, and
    /// floors underflow at zero.
    fn snapshot(&self) -> AllocStats {
        let mut total_alloc: u128 = self.overflow.alloc_bytes.load(Ordering::Relaxed) as u128;
        let mut total_free: u128 = self.overflow.free_bytes.load(Ordering::Relaxed) as u128;
        let mut total_count: u128 = self.overflow.alloc_count.load(Ordering::Relaxed) as u128;

        for slot in &self.slots {
            total_alloc += slot.alloc_bytes.load(Ordering::Relaxed) as u128;
            total_free += slot.free_bytes.load(Ordering::Relaxed) as u128;
            total_count += slot.alloc_count.load(Ordering::Relaxed) as u128;
        }

        let live_u128 = total_alloc.saturating_sub(total_free);
        let live_bytes = reported_u128(live_u128);
        let peak_bytes = self.raise_peak(live_bytes);
        let alloc_count = reported_u128(total_count);
        AllocStats {
            live_bytes,
            peak_bytes,
            alloc_count,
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
fn add_live_bytes(size: usize) {
    COUNTERS.add_live(size);
}

/// Advances the allocation count, saturating.
#[inline]
fn add_alloc_count() {
    COUNTERS.add_count();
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
        COUNTERS.add_alloc(size);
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

unsafe impl<A: GlobalAlloc> GlobalAlloc for Counting<A> {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        let ptr = unsafe { self.inner.alloc(layout) };
        if !ptr.is_null() {
            COUNTERS.add_alloc(size);
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        mark_counting_active();
        let size = layout.size();
        unsafe { self.inner.dealloc(ptr, layout) };
        dec_live_bytes(size);
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        mark_counting_active();
        let size = layout.size();
        let ptr = unsafe { self.inner.alloc_zeroed(layout) };
        if !ptr.is_null() {
            COUNTERS.add_alloc(size);
        }
        ptr
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        mark_counting_active();
        let old_size = layout.size();
        let new_ptr = unsafe { self.inner.realloc(ptr, layout, new_size) };
        if !new_ptr.is_null() {
            if new_size > old_size {
                add_live_bytes(new_size - old_size);
            } else if old_size > new_size {
                let diff = old_size - new_size;
                dec_live_bytes(diff);
            }
            add_alloc_count();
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
        COUNTERS.add_alloc(size);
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
        // Restore the excess free_bytes afterward so later tests in this binary
        // continue seeing exact deltas.
        let live_now = get_alloc_stats().live_bytes;
        let over = live_now.saturating_add(1 << 20);
        let my_slot = current_global_slot();
        let saved_free = match my_slot {
            Some(idx) => COUNTERS.slots[idx].free_bytes.load(Ordering::Relaxed),
            None => COUNTERS.overflow.free_bytes.load(Ordering::Relaxed),
        };
        count_buffer_dealloc(over);
        let floored = get_alloc_stats().live_bytes;
        match my_slot {
            Some(idx) => COUNTERS.slots[idx]
                .free_bytes
                .store(saved_free, Ordering::Relaxed),
            None => COUNTERS
                .overflow
                .free_bytes
                .store(saved_free, Ordering::Relaxed),
        }
        assert_eq!(
            floored, 0,
            "over-release must saturate at zero, never wrap around"
        );

        // `fetch_add` + `wrapping_add` turns a counter near usize::MAX into a
        // small live total. AdviseMemoryLimit then treats a saturated Rust heap
        // as nearly empty and raises the Go limit. Saturation must stick at
        // the top, and this probe must restore the globals before it returns:
        // they are process-wide and a later test reads the delta.
        let saved_alloc = COUNTERS
            .overflow
            .alloc_bytes
            .swap(usize::MAX - 8, Ordering::Relaxed);
        let saved_peak = COUNTERS.peak.swap(0, Ordering::Relaxed);
        let saved_count = match my_slot {
            Some(idx) => COUNTERS.slots[idx].alloc_count.load(Ordering::Relaxed),
            None => COUNTERS.overflow.alloc_count.load(Ordering::Relaxed),
        };
        let saved_slot_alloc = match my_slot {
            Some(idx) => COUNTERS.slots[idx].alloc_bytes.load(Ordering::Relaxed),
            None => 0,
        };
        count_buffer_alloc(64);
        let saturated = get_alloc_stats().live_bytes;
        COUNTERS
            .overflow
            .alloc_bytes
            .store(saved_alloc, Ordering::Relaxed);
        COUNTERS
            .peak
            .store(saved_peak.max(live_now), Ordering::Relaxed);
        match my_slot {
            Some(idx) => {
                COUNTERS.slots[idx]
                    .alloc_bytes
                    .store(saved_slot_alloc, Ordering::Relaxed);
                COUNTERS.slots[idx]
                    .alloc_count
                    .store(saved_count, Ordering::Relaxed);
            }
            None => {
                COUNTERS
                    .overflow
                    .alloc_count
                    .store(saved_count, Ordering::Relaxed);
            }
        }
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
        assert_eq!(align_of::<Padded<AtomicBool>>(), 128);
        assert_eq!(align_of::<Padded<ThreadSlot>>(), 128);
        assert_eq!(align_of::<Padded<OverflowStripe>>(), 128);
        assert!(size_of::<ThreadSlot>() <= 128);
        assert!(size_of::<OverflowStripe>() <= 128);
        assert_eq!(size_of::<Padded<ThreadSlot>>(), 128);
        assert!(
            std::mem::offset_of!(Counters, overflow) - std::mem::offset_of!(Counters, slots)
                >= NUM_SLOTS * 128,
            "overflow stripe must not share a cache line with any thread slot"
        );
        assert!(
            std::mem::offset_of!(Counters, peak) - std::mem::offset_of!(Counters, overflow) >= 128,
            "peak must not share a cache line with the overflow stripe"
        );
        // The C ABI struct is untouched by any of this.
        assert_eq!(size_of::<AllocStats>(), 3 * size_of::<usize>());
    }

    #[test]
    fn live_never_wraps_when_adds_start_above_the_saturation_bound() {
        // A saturated heap: every add takes the compare-and-swap path and must leave
        // the total where it is. A plain `fetch_add` wraps it to a small number,
        // which AdviseMemoryLimit reads as an empty heap.
        let start = usize::MAX - 10_000;
        let c = Counters::new();
        c.overflow.alloc_bytes.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || c.overflow.alloc_bytes.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the live total below where it started: it wrapped"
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
        c.overflow.alloc_bytes.store(start, Ordering::Relaxed);
        // Each thread has at most one 64-byte add in flight past the bound
        // (add_saturating's argument, with this test's add size for FAST_ADD_MAX).
        let ceiling = SATURATED + THREADS * 64;
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_live(64);
                }
            },
            || c.overflow.alloc_bytes.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the live total fall below its start: it wrapped"
        );
        assert!(
            seen.iter().all(|&v| v <= ceiling),
            "the live total passed the headroom add_saturating's argument allows"
        );
        let stored = c.overflow.alloc_bytes.load(Ordering::Relaxed);
        assert!(stored >= SATURATED, "adds past the bound must reach it");
        assert_eq!(c.snapshot().live_bytes, usize::MAX);
    }

    #[test]
    fn a_large_add_stops_at_the_saturation_bound() {
        // Headroom for the adds in flight only exists if the compare-and-swap path
        // never writes above the bound, whatever the size it is given.
        for size in [usize::MAX, usize::MAX / 2, FAST_ADD_MAX + 1] {
            let c = Counters::new();
            c.overflow.alloc_bytes.store(100, Ordering::Relaxed);
            c.add_live(size);
            let stored = c.overflow.alloc_bytes.load(Ordering::Relaxed);
            assert!(stored <= SATURATED, "size {size}: stored {stored}");
            if size >= SATURATED {
                assert_eq!(c.snapshot().live_bytes, usize::MAX, "size {size}");
            }
        }
    }

    #[test]
    fn a_fast_add_is_exact_below_the_bound() {
        let c = Counters::new();
        c.add_live(64);
        assert_eq!(c.snapshot().live_bytes, 64);
        c.add_live(FAST_ADD_MAX);
        assert_eq!(c.snapshot().live_bytes, 64 + FAST_ADD_MAX);
        c.add_live(0);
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
        c.overflow.alloc_bytes.store(start, Ordering::Relaxed);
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
                let slot = c.claim_slot();
                for _ in 0..ITERS {
                    c.add_live_in_slot(slot, 64);
                    c.add_count_in_slot(slot);
                    c.dec_live_in_slot(slot, 64);
                }
                if let Some(idx) = slot {
                    c.flush_slot(idx);
                }
            },
            || (),
        );
        let stats = c.snapshot();
        assert_eq!(stats.live_bytes, 0);
        assert_eq!(stats.alloc_count, THREADS * ITERS);
    }

    #[test]
    fn peak_is_monotonic_and_covers_observed_live_bytes() {
        let c = Counters::new();
        let highest = AtomicUsize::new(0);
        let samples = race(
            |_| {
                let slot = c.claim_slot();
                for _ in 0..ITERS {
                    c.add_live_in_slot(slot, 64);
                    c.dec_live_in_slot(slot, 64);
                }
                if let Some(idx) = slot {
                    c.flush_slot(idx);
                }
            },
            || {
                let s = c.snapshot();
                highest.fetch_max(s.live_bytes, Ordering::Relaxed);
                s
            },
        );
        let mut prev_peak = 0;
        for s in &samples {
            assert!(
                s.peak_bytes >= s.live_bytes,
                "snapshot peak {} trailed live {}",
                s.peak_bytes,
                s.live_bytes
            );
            assert!(
                s.peak_bytes >= prev_peak,
                "peak fell from {prev_peak} to {}",
                s.peak_bytes
            );
            prev_peak = s.peak_bytes;
        }
        let final_peak = c.snapshot().peak_bytes;
        assert!(final_peak >= highest.load(Ordering::Relaxed));
    }

    #[test]
    fn count_never_wraps_when_it_starts_above_the_saturation_bound() {
        let start = usize::MAX - 3;
        let c = Counters::new();
        c.overflow.alloc_count.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || c.overflow.alloc_count.load(Ordering::Relaxed),
        );
        assert!(
            seen.iter().all(|&v| v >= start),
            "a reader saw the allocation count below where it started: it wrapped"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }

    #[test]
    fn count_saturates_across_the_bound_while_increments_race() {
        let start = SATURATED - 5;
        let c = Counters::new();
        c.overflow.alloc_count.store(start, Ordering::Relaxed);
        let seen = race(
            |_| {
                for _ in 0..ITERS {
                    c.add_count();
                }
            },
            || c.overflow.alloc_count.load(Ordering::Relaxed),
        );
        assert!(seen.iter().all(|&v| v >= start));
        let stored = c.overflow.alloc_count.load(Ordering::Relaxed);
        assert!(
            (SATURATED..=SATURATED + THREADS).contains(&stored),
            "stored {stored}: must stop within the adds already in flight of the bound"
        );
        assert_eq!(c.snapshot().alloc_count, usize::MAX);
    }

    #[test]
    fn slot_claim_overflow_fallback_and_flush_reuse() {
        let c = Counters::new();
        let mut claimed = Vec::with_capacity(NUM_SLOTS);
        for _ in 0..NUM_SLOTS {
            let Some(idx) = c.claim_slot() else {
                panic!("expected a free slot while fewer than {NUM_SLOTS} are claimed");
            };
            claimed.push(idx);
        }
        // All 64 slots are claimed: the 65th claim must fall back to overflow.
        assert_eq!(c.claim_slot(), None);

        // Updates on the overflow fallback (`None`) are visible immediately in snapshot.
        c.add_live_in_slot(None, 512);
        c.add_count_in_slot(None);
        assert_eq!(c.snapshot().live_bytes, 512);
        assert_eq!(c.snapshot().alloc_count, 1);

        // Updates on an owned slot are visible immediately in snapshot too.
        let s0 = claimed[0];
        c.add_live_in_slot(Some(s0), 1024);
        c.add_count_in_slot(Some(s0));
        c.dec_live_in_slot(Some(s0), 256);
        assert_eq!(c.snapshot().live_bytes, 512 + 768);
        assert_eq!(c.snapshot().alloc_count, 2);

        // Flushing slot 0 transfers its net delta to overflow, zeroes it, and frees it for reuse.
        c.flush_slot(s0);
        assert!(!c.slots[s0].in_use.load(Ordering::Relaxed));
        assert_eq!(c.slots[s0].alloc_bytes.load(Ordering::Relaxed), 0);
        assert_eq!(c.slots[s0].free_bytes.load(Ordering::Relaxed), 0);
        assert_eq!(c.slots[s0].alloc_count.load(Ordering::Relaxed), 0);
        assert_eq!(c.snapshot().live_bytes, 512 + 768);
        assert_eq!(c.snapshot().alloc_count, 2);

        // The released slot can now be claimed again.
        assert_eq!(c.claim_slot(), Some(s0));
    }

    #[test]
    fn slot_saturation_and_zero_flooring_in_snapshot() {
        let c = Counters::new();
        let Some(s0) = c.claim_slot() else {
            panic!("expected slot 0");
        };
        let Some(s1) = c.claim_slot() else {
            panic!("expected slot 1");
        };

        // Combined total across two slots crossing SATURATED saturates to usize::MAX.
        c.add_live_in_slot(Some(s0), SATURATED - 10);
        c.add_live_in_slot(Some(s1), 20);
        let snap = c.snapshot();
        assert_eq!(snap.live_bytes, usize::MAX);
        assert_eq!(snap.peak_bytes, usize::MAX);

        // Single-slot add saturating at usize::MAX never wraps.
        c.add_live_in_slot(Some(s0), usize::MAX);
        assert_eq!(c.slots[s0].alloc_bytes.load(Ordering::Relaxed), usize::MAX);
        assert_eq!(c.snapshot().live_bytes, usize::MAX);

        // Underflow across slots floors at zero rather than wrapping.
        let c2 = Counters::new();
        let Some(a) = c2.claim_slot() else {
            panic!("expected slot a");
        };
        let Some(b) = c2.claim_slot() else {
            panic!("expected slot b");
        };
        c2.add_live_in_slot(Some(a), 100);
        c2.dec_live_in_slot(Some(b), 500);
        assert_eq!(c2.snapshot().live_bytes, 0);
    }

    #[test]
    fn thread_exit_flushes_slot_via_pthread_key() {
        // Spawn a fresh thread, verify it claims a global slot, records a net
        // allocation, and releases the slot on exit while preserving the net
        // bytes and count in `COUNTERS`.
        let before = get_alloc_stats();
        let handle = std::thread::spawn(|| {
            count_buffer_alloc(8192);
            count_buffer_dealloc(2048);
            current_global_slot()
        });
        let Ok(claimed) = handle.join() else {
            panic!("worker thread panicked");
        };

        let after_exit = get_alloc_stats();
        assert!(
            after_exit.live_bytes >= before.live_bytes + 6144,
            "exited thread's net live bytes must survive thread exit: before={} after={}",
            before.live_bytes,
            after_exit.live_bytes
        );
        assert!(
            after_exit.alloc_count > before.alloc_count,
            "exited thread's alloc_count must survive thread exit"
        );

        // Release the 6144 net bytes we added so global counters stay balanced.
        count_buffer_dealloc(6144);

        if let Some(idx) = claimed {
            // The slot was flushed and released on exit (unless another
            // concurrent test thread immediately reclaimed it, in which case
            // its old 8192/2048 values are still gone). Verify that if it is
            // currently free, all its fields are zero.
            if !COUNTERS.slots[idx].in_use.load(Ordering::Acquire) {
                assert_eq!(COUNTERS.slots[idx].alloc_bytes.load(Ordering::Relaxed), 0);
                assert_eq!(COUNTERS.slots[idx].free_bytes.load(Ordering::Relaxed), 0);
                assert_eq!(COUNTERS.slots[idx].alloc_count.load(Ordering::Relaxed), 0);
            }
        }
    }
}
