//! Lock-free bounded MPMC ring buffer (Vyukov algorithm).
//!
//! Isolated here so the crate-wide `#![deny(unsafe_code)]` stays intact
//! everywhere else; only the per-slot `UnsafeCell<MaybeUninit<T>>` write and
//! read live in this module.
//!
//! Each slot carries a sequence number `seq`:
//! - `seq == pos`: slot is empty and ready for producer `pos`
//! - `seq == pos + 1`: slot holds an initialized `T` ready for consumer `pos`
//! - After consumer `pos` reads `T`, it sets `seq = pos + cap`
//!
//! `tail` reserves bit 63 (`CLOSED_BIT`) to record queue closure atomically.
//! Once `close()` sets `CLOSED_BIT`, no subsequent `try_push` can claim a slot.
//! Producers that already won the `tail` CAS before `close()` finish writing
//! their slot and publishing `seq = pos + 1`; consumers drain every slot up to
//! `closed_tail = tail & !CLOSED_BIT` before observing `PopResult::ClosedEmpty`.

#![allow(unsafe_code)]

use std::cell::UnsafeCell;
use std::mem::MaybeUninit;
use std::sync::atomic::{AtomicU64, Ordering};

/// High bit of `tail`, set atomically when the queue is closed.
const CLOSED_BIT: u64 = 1 << 63;

#[repr(align(64))]
struct CachePadded<T>(T);

#[repr(align(64))]
struct Slot<T> {
    seq: AtomicU64,
    val: UnsafeCell<MaybeUninit<T>>,
}

/// Outcome of a non-blocking [`MpmcRing::try_pop`].
pub(crate) enum PopResult<T> {
    /// Popped the next item.
    Item(T),
    /// Queue is currently empty (and still open).
    Empty,
    /// Queue is closed and every pre-close item has been drained.
    ClosedEmpty,
}

/// Failure from a non-blocking [`MpmcRing::try_push`].
pub(crate) enum RingPushError<T> {
    /// Queue is at capacity.
    Full(T),
    /// Queue has been closed.
    Closed(T),
}

/// Lock-free bounded multi-producer, multi-consumer ring buffer.
pub(crate) struct MpmcRing<T> {
    head: CachePadded<AtomicU64>,
    tail: CachePadded<AtomicU64>,
    slots: Box<[Slot<T>]>,
    /// Logical capacity (may be 1).
    cap: u64,
    /// Backing slot count (`cap.max(2)` so `pos + 1 != pos + slots_len`).
    slots_len: u64,
    /// Non-zero bitmask when `slots_len` is a power of two; 0 otherwise.
    mask: usize,
}

// SAFETY: `MpmcRing<T>` transfers ownership of `T` values between threads.
// Per-slot `seq` Release/Acquire handshakes guarantee exclusive access to
// `Slot::val` by either the claiming producer or the claiming consumer.
unsafe impl<T: Send> Send for MpmcRing<T> {}
// SAFETY: Concurrent `try_push`, `try_pop`, `close`, and `len` synchronize
// through atomic `head`, `tail`, and per-slot `seq` operations.
unsafe impl<T: Send> Sync for MpmcRing<T> {}

impl<T> MpmcRing<T> {
    /// Creates a bounded ring holding at most `cap` items (clamped to >= 1).
    pub(crate) fn new(cap: usize) -> Self {
        let cap = cap.max(1);
        let slots_len = cap.max(2);
        let mut slots = Vec::with_capacity(slots_len);
        for i in 0..slots_len {
            slots.push(Slot {
                seq: AtomicU64::new(i as u64),
                val: UnsafeCell::new(MaybeUninit::uninit()),
            });
        }
        let mask = if slots_len.is_power_of_two() {
            slots_len - 1
        } else {
            0
        };
        Self {
            head: CachePadded(AtomicU64::new(0)),
            tail: CachePadded(AtomicU64::new(0)),
            slots: slots.into_boxed_slice(),
            cap: cap as u64,
            slots_len: slots_len as u64,
            mask,
        }
    }

    #[inline]
    fn index(&self, pos: u64) -> usize {
        if self.mask != 0 {
            (pos as usize) & self.mask
        } else {
            (pos % self.slots_len) as usize
        }
    }

    /// Attempts to push `val` without blocking.
    ///
    /// Publishes the slot sequence with `SeqCst` so it pairs with the
    /// `sleepers` check in `JobQueue::push` and `JobQueue::pop`.
    pub(crate) fn try_push(&self, val: T) -> Result<(), RingPushError<T>> {
        let mut pos = self.tail.0.load(Ordering::Relaxed);
        loop {
            if (pos & CLOSED_BIT) != 0 {
                return Err(RingPushError::Closed(val));
            }
            if self.cap < self.slots_len {
                let head = self.head.0.load(Ordering::Acquire);
                let cur_tail = self.tail.0.load(Ordering::Acquire);
                if cur_tail != pos {
                    pos = cur_tail;
                    continue;
                }
                if (pos.wrapping_sub(head) as i64) >= (self.cap as i64) {
                    return Err(RingPushError::Full(val));
                }
            }
            let slot = &self.slots[self.index(pos)];
            let seq = slot.seq.load(Ordering::Acquire);
            let diff = seq.wrapping_sub(pos) as i64;
            if diff == 0 {
                match self.tail.0.compare_exchange_weak(
                    pos,
                    pos.wrapping_add(1),
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                ) {
                    Ok(_) => {
                        // SAFETY: We exclusively claimed `pos` via CAS on `tail`
                        // when `slot.seq == pos` (slot is empty). No other thread
                        // accesses `slot.val` until we store `pos + 1`.
                        unsafe {
                            (*slot.val.get()).write(val);
                        }
                        slot.seq.store(pos.wrapping_add(1), Ordering::SeqCst);
                        return Ok(());
                    }
                    Err(actual) => pos = actual,
                }
            } else if diff < 0 {
                // Load `head` before `tail` so `head <= cur_tail` holds when
                // `cur_tail == pos`. If `tail` moved, `pos` was stale; retry.
                // Otherwise `slot.seq < pos` either means the ring is genuinely
                // full (`pos - head >= cap`) or a consumer has already advanced
                // `head` past `pos - slots_len` and is mid-read before storing
                // `slot.seq = pos`.
                let head = self.head.0.load(Ordering::Acquire);
                let cur_tail = self.tail.0.load(Ordering::Acquire);
                if cur_tail != pos {
                    pos = cur_tail;
                    continue;
                }
                if (pos.wrapping_sub(head) as i64) >= (self.cap as i64) {
                    return Err(RingPushError::Full(val));
                }
                std::hint::spin_loop();
            } else {
                pos = self.tail.0.load(Ordering::Relaxed);
            }
        }
    }

    /// Attempts to pop the next item without blocking.
    pub(crate) fn try_pop(&self) -> PopResult<T> {
        let mut pos = self.head.0.load(Ordering::Relaxed);
        loop {
            let slot = &self.slots[self.index(pos)];
            let seq = slot.seq.load(Ordering::Acquire);
            let diff = seq.wrapping_sub(pos.wrapping_add(1)) as i64;
            if diff == 0 {
                match self.head.0.compare_exchange_weak(
                    pos,
                    pos.wrapping_add(1),
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                ) {
                    Ok(_) => {
                        // SAFETY: We exclusively claimed `pos` via CAS on `head`
                        // when `slot.seq == pos + 1`. Acquire on `seq`
                        // synchronizes-with the producer's store, so `slot.val`
                        // is initialized and exclusively ours until we release
                        // the slot with `pos + slots_len`.
                        let val = unsafe { (*slot.val.get()).assume_init_read() };
                        slot.seq
                            .store(pos.wrapping_add(self.slots_len), Ordering::Release);
                        return PopResult::Item(val);
                    }
                    Err(actual) => pos = actual,
                }
            } else if diff < 0 {
                let tail_raw = self.tail.0.load(Ordering::Acquire);
                let tail_pos = tail_raw & !CLOSED_BIT;
                if pos < tail_pos {
                    // A producer has already claimed `pos` via `tail` CAS and
                    // is mid-write before publishing `slot.seq = pos + 1`.
                    std::hint::spin_loop();
                    pos = self.head.0.load(Ordering::Relaxed);
                    continue;
                }
                if (tail_raw & CLOSED_BIT) != 0 {
                    return PopResult::ClosedEmpty;
                }
                return PopResult::Empty;
            } else {
                pos = self.head.0.load(Ordering::Relaxed);
            }
        }
    }

    /// Closes the ring. Idempotent.
    pub(crate) fn close(&self) {
        self.tail.0.fetch_or(CLOSED_BIT, Ordering::SeqCst);
    }

    /// Approximate number of items currently queued (claimed and not yet popped).
    #[inline]
    pub(crate) fn len(&self) -> usize {
        let t = self.tail.0.load(Ordering::SeqCst) & !CLOSED_BIT;
        let h = self.head.0.load(Ordering::SeqCst);
        t.saturating_sub(h) as usize
    }
}

impl<T> Drop for MpmcRing<T> {
    fn drop(&mut self) {
        // Drain any remaining initialized slots so their `T` destructors run.
        while matches!(self.try_pop(), PopResult::Item(_)) {}
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicUsize;
    use std::sync::Arc;

    #[test]
    fn fifo_exact_capacity_power_of_two_and_non_power_of_two() {
        for cap in [1, 2, 3, 5, 8] {
            let ring = MpmcRing::new(cap);
            for i in 0..cap {
                assert!(ring.try_push(i).is_ok());
            }
            assert!(matches!(ring.try_push(999), Err(RingPushError::Full(999))));
            for i in 0..cap {
                assert!(matches!(ring.try_pop(), PopResult::Item(v) if v == i));
            }
            assert!(matches!(ring.try_pop(), PopResult::Empty));
            // Wrap around multiple times.
            for round in 0..3 {
                for i in 0..cap {
                    assert!(ring.try_push(round * 100 + i).is_ok());
                }
                for i in 0..cap {
                    assert!(matches!(ring.try_pop(), PopResult::Item(v) if v == round * 100 + i));
                }
            }
        }
    }

    #[test]
    fn close_drains_remaining_and_refuses_new_pushes() {
        let ring = MpmcRing::new(4);
        assert!(ring.try_push(10).is_ok());
        assert!(ring.try_push(20).is_ok());
        ring.close();
        assert!(matches!(ring.try_push(30), Err(RingPushError::Closed(30))));
        assert!(matches!(ring.try_pop(), PopResult::Item(10)));
        assert!(matches!(ring.try_pop(), PopResult::Item(20)));
        assert!(matches!(ring.try_pop(), PopResult::ClosedEmpty));
    }

    #[test]
    fn drop_runs_destructors_for_unpopped_items() {
        struct DropCount(Arc<AtomicUsize>);
        impl Drop for DropCount {
            fn drop(&mut self) {
                self.0.fetch_add(1, Ordering::Relaxed);
            }
        }
        let drops = Arc::new(AtomicUsize::new(0));
        {
            let ring = MpmcRing::new(4);
            assert!(ring.try_push(DropCount(Arc::clone(&drops))).is_ok());
            assert!(ring.try_push(DropCount(Arc::clone(&drops))).is_ok());
            assert!(ring.try_push(DropCount(Arc::clone(&drops))).is_ok());
            let _ = ring.try_pop(); // 1 dropped here
        } // 2 dropped by MpmcRing::drop
        assert_eq!(drops.load(Ordering::Relaxed), 3);
    }

    #[test]
    fn concurrent_mpmc_preserves_every_item() {
        // Small enough to run under Miri too.
        let ring = Arc::new(MpmcRing::new(8));
        let producers = 2u64;
        let per_prod = 64u64;
        let total = producers * per_prod;

        let mut p_handles = Vec::new();
        for p in 0..producers {
            let r = Arc::clone(&ring);
            p_handles.push(std::thread::spawn(move || {
                for i in 0..per_prod {
                    let mut v = p * per_prod + i;
                    loop {
                        match r.try_push(v) {
                            Ok(()) => break,
                            Err(RingPushError::Full(back)) => {
                                v = back;
                                std::thread::yield_now();
                            }
                            Err(RingPushError::Closed(_)) => panic!("closed early"),
                        }
                    }
                }
            }));
        }

        let mut c_handles = Vec::new();
        for _ in 0..2 {
            let r = Arc::clone(&ring);
            c_handles.push(std::thread::spawn(move || {
                let mut got = Vec::new();
                loop {
                    match r.try_pop() {
                        PopResult::Item(v) => got.push(v),
                        PopResult::Empty => std::thread::yield_now(),
                        PopResult::ClosedEmpty => break,
                    }
                }
                got
            }));
        }

        for h in p_handles {
            if h.join().is_err() {
                panic!("producer panicked");
            }
        }
        ring.close();

        let mut all = Vec::new();
        for h in c_handles {
            match h.join() {
                Ok(v) => all.extend(v),
                Err(_) => panic!("consumer panicked"),
            }
        }
        all.sort_unstable();
        assert_eq!(all.len() as u64, total);
        assert!(all.iter().copied().eq(0..total));
    }
}
