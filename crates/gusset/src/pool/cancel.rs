//! Lock-free slot-indexed cooperative cancellation table (I3, I4).
//!
//! Replaces `Mutex<IdMap<u64, Arc<AtomicBool>>>` and per-job `Arc<AtomicBool>`
//! allocations with a fixed power-of-two table of cache-line-padded atomic
//! slots. Each slot packs a 62-bit monotonic generation counter alongside
//! `ACTIVE` and `CANCELLED` bits, preventing ABA reuse races while allowing
//! `submit_classified`, `cancel`, `cancel_all`, `in_flight`, and worker
//! `deliver` to execute with zero mutexes and zero heap allocations per job.

use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};

/// Slot is currently assigned to an in-flight ticket.
const FLAG_ACTIVE: u64 = 1 << 0;
/// Cancellation has been requested for the slot's current generation.
const FLAG_CANCELLED: u64 = 1 << 1;
/// Low two bits hold flags; upper 62 bits hold the monotonic generation.
const GEN_SHIFT: u32 = 2;

#[repr(align(64))]
#[derive(Debug)]
struct CancelSlot {
    /// Packed `(generation << 2) | flags`.
    state: AtomicU64,
    /// Ticket ID currently occupying this slot, or 0 when free.
    ticket: AtomicU64,
}

impl CancelSlot {
    fn new() -> Self {
        Self {
            state: AtomicU64::new(0),
            ticket: AtomicU64::new(0),
        }
    }
}

/// Fixed-capacity lock-free table of per-job cancel flags.
#[derive(Debug)]
pub(crate) struct CancelTable {
    slots: Box<[CancelSlot]>,
    mask: usize,
    in_flight: AtomicUsize,
}

impl CancelTable {
    /// Allocates a table sized for `pool_size` workers plus queued work.
    ///
    /// A handle queues at most `pool_size * 2` units and runs at most
    /// `pool_size` concurrently (`pool_size * 3` total). Rounding `pool_size * 4`
    /// up to a power of two guarantees headroom for open addressing and ensures
    /// a free slot exists whenever the submission queue is not full.
    pub(crate) fn new(pool_size: usize) -> Self {
        let cap = (pool_size.saturating_mul(4)).max(8).next_power_of_two();
        let slots: Box<[CancelSlot]> = (0..cap).map(|_| CancelSlot::new()).collect();
        Self {
            slots,
            mask: cap - 1,
            in_flight: AtomicUsize::new(0),
        }
    }

    /// Claims a free slot for `ticket`, returning `(slot_index, generation)`.
    ///
    /// Uses `SeqCst` on the activating CAS so a subsequent `is_shutting_down()`
    /// check pairs with `begin_shutdown()` -> `cancel_all()` as a Dekker fence.
    pub(crate) fn alloc(&self, ticket: u64) -> Option<(usize, u64)> {
        let start = (ticket as usize) & self.mask;
        for offset in 0..self.slots.len() {
            let idx = (start + offset) & self.mask;
            let slot = &self.slots[idx];
            let cur = slot.state.load(Ordering::Acquire);
            if (cur & FLAG_ACTIVE) != 0 {
                continue;
            }
            let new_gen = (cur >> GEN_SHIFT).wrapping_add(1);
            let next = (new_gen << GEN_SHIFT) | FLAG_ACTIVE;
            if slot
                .state
                .compare_exchange(cur, next, Ordering::SeqCst, Ordering::Relaxed)
                .is_ok()
            {
                slot.ticket.store(ticket, Ordering::Release);
                self.in_flight.fetch_add(1, Ordering::SeqCst);
                return Some((idx, new_gen));
            }
        }
        None
    }

    /// Returns true if `(idx, gen)` is still the active generation and has been cancelled.
    #[inline]
    pub(crate) fn is_cancelled(&self, idx: usize, gen: u64) -> bool {
        let cur = self.slots[idx].state.load(Ordering::Acquire);
        (cur >> GEN_SHIFT) == gen && (cur & FLAG_CANCELLED) != 0
    }

    /// Marks `(idx, gen)` as cancelled if it is still active at that generation.
    #[cfg(test)]
    pub(crate) fn cancel_slot(&self, idx: usize, gen: u64) {
        let slot = &self.slots[idx];
        loop {
            let cur = slot.state.load(Ordering::Acquire);
            if (cur >> GEN_SHIFT) != gen || (cur & FLAG_ACTIVE) == 0 {
                return;
            }
            if (cur & FLAG_CANCELLED) != 0 {
                return;
            }
            if slot
                .state
                .compare_exchange_weak(
                    cur,
                    cur | FLAG_CANCELLED,
                    Ordering::AcqRel,
                    Ordering::Relaxed,
                )
                .is_ok()
            {
                return;
            }
        }
    }

    /// Cancels the active job holding `ticket`, returning whether one was found.
    pub(crate) fn cancel(&self, ticket: u64) -> bool {
        if ticket == 0 {
            return false;
        }
        let start = (ticket as usize) & self.mask;
        for offset in 0..self.slots.len() {
            let idx = (start + offset) & self.mask;
            let slot = &self.slots[idx];
            let mut cur = slot.state.load(Ordering::Acquire);
            if (cur & FLAG_ACTIVE) == 0 {
                continue;
            }
            if slot.ticket.load(Ordering::Acquire) != ticket {
                continue;
            }
            let gen = cur >> GEN_SHIFT;
            loop {
                if (cur >> GEN_SHIFT) != gen || (cur & FLAG_ACTIVE) == 0 {
                    // Slot was released or recycled concurrently.
                    break;
                }
                if (cur & FLAG_CANCELLED) != 0 {
                    // Confirm ticket still belongs to this generation.
                    if slot.state.load(Ordering::Acquire) == cur {
                        return true;
                    }
                    cur = slot.state.load(Ordering::Acquire);
                    continue;
                }
                match slot.state.compare_exchange_weak(
                    cur,
                    cur | FLAG_CANCELLED,
                    Ordering::AcqRel,
                    Ordering::Acquire,
                ) {
                    Ok(_) => return true,
                    Err(now) => cur = now,
                }
            }
        }
        false
    }

    /// Cancels every currently active slot and returns the number of active slots found.
    pub(crate) fn cancel_all(&self) -> usize {
        let mut count = 0usize;
        for slot in self.slots.iter() {
            let mut cur = slot.state.load(Ordering::SeqCst);
            loop {
                if (cur & FLAG_ACTIVE) == 0 {
                    break;
                }
                if (cur & FLAG_CANCELLED) != 0 {
                    count += 1;
                    break;
                }
                match slot.state.compare_exchange_weak(
                    cur,
                    cur | FLAG_CANCELLED,
                    Ordering::SeqCst,
                    Ordering::Acquire,
                ) {
                    Ok(_) => {
                        count += 1;
                        break;
                    }
                    Err(now) => cur = now,
                }
            }
        }
        count
    }

    /// Releases `(idx, gen)` back to the free pool. Idempotent for a given `(idx, gen)`.
    pub(crate) fn release(&self, idx: usize, gen: u64) {
        let slot = &self.slots[idx];
        loop {
            let cur = slot.state.load(Ordering::Acquire);
            if (cur >> GEN_SHIFT) != gen || (cur & FLAG_ACTIVE) == 0 {
                return;
            }
            slot.ticket.store(0, Ordering::Relaxed);
            let next = cur & !(FLAG_ACTIVE | FLAG_CANCELLED);
            if slot
                .state
                .compare_exchange_weak(cur, next, Ordering::AcqRel, Ordering::Relaxed)
                .is_ok()
            {
                self.in_flight.fetch_sub(1, Ordering::AcqRel);
                return;
            }
        }
    }

    /// Number of currently active (in-flight) slots.
    #[inline]
    pub(crate) fn in_flight(&self) -> usize {
        self.in_flight.load(Ordering::SeqCst)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    #[test]
    fn alloc_cancel_release_and_generation_isolation() {
        let t = CancelTable::new(2);
        assert_eq!(t.in_flight(), 0);
        let (idx, gen1) = match t.alloc(10) {
            Some(v) => v,
            None => panic!("alloc failed"),
        };
        assert_eq!(t.in_flight(), 1);
        assert!(!t.is_cancelled(idx, gen1));
        assert!(t.cancel(10));
        assert!(t.is_cancelled(idx, gen1));
        assert!(!t.cancel(999));

        t.release(idx, gen1);
        assert_eq!(t.in_flight(), 0);
        assert!(!t.is_cancelled(idx, gen1));
        // Double release is a no-op.
        t.release(idx, gen1);
        assert_eq!(t.in_flight(), 0);

        // Re-allocating the same slot advances the generation so stale checks stay false.
        let (idx2, gen2) = match t.alloc(10) {
            Some(v) => v,
            None => panic!("second alloc failed"),
        };
        assert_eq!(idx, idx2);
        assert_ne!(gen1, gen2);
        assert!(!t.is_cancelled(idx2, gen2));
        // Cancelling the old generation must not affect the new one.
        t.cancel_slot(idx2, gen1);
        assert!(!t.is_cancelled(idx2, gen2));
        assert_eq!(t.cancel_all(), 1);
        assert!(t.is_cancelled(idx2, gen2));
        t.release(idx2, gen2);
        assert_eq!(t.in_flight(), 0);
    }

    #[test]
    fn concurrent_alloc_cancel_release() {
        let t = Arc::new(CancelTable::new(8));
        let threads = if cfg!(miri) { 2 } else { 4 };
        let rounds = if cfg!(miri) { 20 } else { 5_000 };
        let handles: Vec<_> = (0..threads)
            .map(|tid| {
                let t = Arc::clone(&t);
                std::thread::spawn(move || {
                    for i in 0..rounds {
                        let ticket = (tid as u64) * 100_000 + (i as u64) + 1;
                        let (idx, gen) = loop {
                            if let Some(v) = t.alloc(ticket) {
                                break v;
                            }
                            std::thread::yield_now();
                        };
                        if i % 3 == 0 {
                            let _ = t.cancel(ticket);
                            assert!(t.is_cancelled(idx, gen));
                        }
                        t.release(idx, gen);
                    }
                })
            })
            .collect();
        for h in handles {
            if h.join().is_err() {
                panic!("worker panicked");
            }
        }
        assert_eq!(t.in_flight(), 0);
    }
}
