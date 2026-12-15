//! Fixed-size lock-free atomic cancel table for in-flight jobs (I3, I4).
//!
//! Replaces `Mutex<IdMap<u64, Arc<AtomicBool>>>` on `Handle`. Under parallel
//! load every submit inserted into that map (allocating an `Arc<AtomicBool>`)
//! and every worker completion removed from it under the same mutex.
//!
//! Each slot is cache-line-aligned and packs the active ticket id (bits 0..63,
//! nonzero) with its cancel flag in bit 63 (`CANCELLED_BIT`). Every valid
//! ticket is strictly below `ID_CEILING = 1 << 63`, so bit 63 is always free
//! and `cancel(ticket)` can atomically test-and-set the cancel bit for an
//! exact ticket with a single CAS — eliminating both heap allocation and any
//! ABA / spurious-cancel window when a slot is reused.

use std::sync::atomic::{fence, AtomicU64, AtomicUsize, Ordering};

/// Bit 63 marks a slot's ticket as cancelled.
///
/// Valid tickets live in `1..ID_CEILING` where `ID_CEILING == 1 << 63`, so
/// this bit is never set on an uncancelled ticket id.
const CANCELLED_BIT: u64 = 1 << 63;

/// Mask extracting the ticket id from a slot word.
const TICKET_MASK: u64 = !CANCELLED_BIT;

/// One slot in [`CancelTable`], padded to its own cache line to prevent false
/// sharing between concurrent submitters and workers.
#[repr(align(64))]
#[derive(Debug)]
struct CancelSlot {
    /// `0` when free; `ticket` when active; `ticket | CANCELLED_BIT` when
    /// active and cancelled.
    ticket: AtomicU64,
}

impl CancelSlot {
    fn new() -> Self {
        Self {
            ticket: AtomicU64::new(0),
        }
    }
}

/// Fixed-size atomic table tracking active tickets and their cancel flags.
#[derive(Debug)]
pub(crate) struct CancelTable {
    slots: Box<[CancelSlot]>,
    in_flight: AtomicUsize,
}

impl CancelTable {
    /// Creates a table with `capacity.max(1)` slots.
    pub(crate) fn new(capacity: usize) -> Self {
        let cap = capacity.max(1);
        let slots: Vec<CancelSlot> = (0..cap).map(|_| CancelSlot::new()).collect();
        Self {
            slots: slots.into_boxed_slice(),
            in_flight: AtomicUsize::new(0),
        }
    }

    /// Claims a free slot for `ticket`, returning its slot index or `None` if
    /// all slots are occupied.
    ///
    /// Publishes `ticket` with `Ordering::SeqCst` so a subsequent
    /// `is_shutting_down()` (`SeqCst` load) forms a Dekker pair with
    /// `begin_shutdown()`'s `SHUTTING_DOWN.store(true, SeqCst)` + `cancel_all()`.
    pub(crate) fn claim(&self, ticket: u64) -> Option<usize> {
        debug_assert!(ticket != 0 && (ticket & CANCELLED_BIT) == 0);
        let len = self.slots.len();
        let start = (ticket as usize) % len;
        for offset in 0..len {
            let idx = (start + offset) % len;
            let slot = &self.slots[idx];
            // Read-only probe first so occupied slots stay shared in cache.
            if slot.ticket.load(Ordering::Relaxed) != 0 {
                continue;
            }
            if slot
                .ticket
                .compare_exchange(0, ticket, Ordering::SeqCst, Ordering::Relaxed)
                .is_ok()
            {
                self.in_flight.fetch_add(1, Ordering::AcqRel);
                return Some(idx);
            }
        }
        None
    }

    /// Marks the slot at `slot_idx` cancelled if it still belongs to `ticket`.
    pub(crate) fn mark_cancelled(&self, slot_idx: usize, ticket: u64) {
        let slot = &self.slots[slot_idx];
        let mut cur = slot.ticket.load(Ordering::Acquire);
        loop {
            if (cur & TICKET_MASK) != ticket || (cur & CANCELLED_BIT) != 0 {
                return;
            }
            match slot.ticket.compare_exchange_weak(
                cur,
                cur | CANCELLED_BIT,
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => return,
                Err(actual) => cur = actual,
            }
        }
    }

    /// Reports whether `slot_idx` is currently cancelled for `ticket`.
    #[inline]
    pub(crate) fn is_cancelled(&self, slot_idx: usize, ticket: u64) -> bool {
        let cur = self.slots[slot_idx].ticket.load(Ordering::Acquire);
        (cur & TICKET_MASK) == ticket && (cur & CANCELLED_BIT) != 0
    }

    /// Releases `slot_idx` if it still holds `ticket`. Idempotent: a second
    /// release for the same ticket is a no-op and does not underflow
    /// `in_flight`.
    pub(crate) fn release(&self, slot_idx: usize, ticket: u64) -> bool {
        let slot = &self.slots[slot_idx];
        let mut cur = slot.ticket.load(Ordering::Acquire);
        loop {
            if (cur & TICKET_MASK) != ticket {
                return false;
            }
            match slot
                .ticket
                .compare_exchange_weak(cur, 0, Ordering::AcqRel, Ordering::Acquire)
            {
                Ok(_) => {
                    self.in_flight.fetch_sub(1, Ordering::AcqRel);
                    return true;
                }
                Err(actual) => cur = actual,
            }
        }
    }

    /// Cancels `ticket` if it is currently active in the table.
    ///
    /// Returns `true` if a live slot for `ticket` was found and marked
    /// cancelled (or was already cancelled), `false` otherwise.
    pub(crate) fn cancel(&self, ticket: u64) -> bool {
        if ticket == 0 || (ticket & CANCELLED_BIT) != 0 {
            return false;
        }
        let len = self.slots.len();
        let start = (ticket as usize) % len;
        for offset in 0..len {
            let idx = (start + offset) % len;
            let slot = &self.slots[idx];
            let mut cur = slot.ticket.load(Ordering::Acquire);
            while (cur & TICKET_MASK) == ticket {
                if (cur & CANCELLED_BIT) != 0 {
                    return true;
                }
                match slot.ticket.compare_exchange_weak(
                    cur,
                    cur | CANCELLED_BIT,
                    Ordering::AcqRel,
                    Ordering::Acquire,
                ) {
                    Ok(_) => return true,
                    Err(actual) => cur = actual,
                }
            }
        }
        false
    }

    /// Cancels every active slot currently in the table and returns how many
    /// active slots were observed.
    pub(crate) fn cancel_all(&self) -> usize {
        // Pairs with `claim`'s SeqCst CAS and `SHUTTING_DOWN`'s SeqCst store.
        fence(Ordering::SeqCst);
        let mut count = 0usize;
        for slot in &self.slots {
            let mut cur = slot.ticket.load(Ordering::SeqCst);
            loop {
                if cur == 0 {
                    break;
                }
                if (cur & CANCELLED_BIT) != 0 {
                    count += 1;
                    break;
                }
                match slot.ticket.compare_exchange_weak(
                    cur,
                    cur | CANCELLED_BIT,
                    Ordering::AcqRel,
                    Ordering::Acquire,
                ) {
                    Ok(_) => {
                        count += 1;
                        break;
                    }
                    Err(actual) => cur = actual,
                }
            }
        }
        count
    }

    /// Number of tickets currently holding a slot.
    #[inline]
    pub(crate) fn in_flight(&self) -> usize {
        self.in_flight.load(Ordering::Acquire)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn claim_cancel_release_round_trip() {
        let table = CancelTable::new(4);
        assert_eq!(table.in_flight(), 0);

        let Some(s1) = table.claim(1) else {
            panic!("claim(1) should succeed");
        };
        assert_eq!(table.in_flight(), 1);
        assert!(!table.is_cancelled(s1, 1));

        assert!(table.cancel(1));
        assert!(table.is_cancelled(s1, 1));
        // Cancelling an already-cancelled ticket still reports true.
        assert!(table.cancel(1));

        assert!(table.release(s1, 1));
        assert_eq!(table.in_flight(), 0);
        assert!(!table.is_cancelled(s1, 1));
        assert!(!table.cancel(1));
    }

    #[test]
    fn full_table_refuses_claim_without_leaking_in_flight() {
        let table = CancelTable::new(2);
        let Some(s1) = table.claim(10) else {
            panic!("claim(10) should succeed");
        };
        let Some(s2) = table.claim(11) else {
            panic!("claim(11) should succeed");
        };
        assert_eq!(table.in_flight(), 2);
        assert_eq!(table.claim(12), None);
        assert_eq!(table.in_flight(), 2);

        assert!(table.release(s1, 10));
        assert_eq!(table.in_flight(), 1);
        let Some(s3) = table.claim(12) else {
            panic!("claim(12) should succeed after release");
        };
        assert_eq!(table.in_flight(), 2);
        assert!(table.release(s2, 11));
        assert!(table.release(s3, 12));
        assert_eq!(table.in_flight(), 0);
    }

    #[test]
    fn release_is_idempotent_and_protects_reused_slot() {
        let table = CancelTable::new(2);
        let Some(s1) = table.claim(1) else {
            panic!("claim(1) should succeed");
        };
        assert!(table.release(s1, 1));
        // Double release must not underflow or touch a later occupant.
        assert!(!table.release(s1, 1));
        assert_eq!(table.in_flight(), 0);

        // Reuse the same slot for ticket 3 (3 % 2 == 1 == 1 % 2).
        let Some(s3) = table.claim(3) else {
            panic!("claim(3) should succeed");
        };
        assert_eq!(s3, s1);
        // Releasing or cancelling the old ticket must not touch ticket 3.
        assert!(!table.release(s1, 1));
        assert!(!table.cancel(1));
        assert!(!table.is_cancelled(s3, 3));
        assert_eq!(table.in_flight(), 1);

        assert!(table.release(s3, 3));
        assert_eq!(table.in_flight(), 0);
    }

    #[test]
    fn cancel_all_marks_every_active_slot() {
        let table = CancelTable::new(4);
        let Some(s1) = table.claim(1) else {
            panic!("claim(1) failed");
        };
        let Some(s2) = table.claim(2) else {
            panic!("claim(2) failed");
        };
        assert_eq!(table.cancel_all(), 2);
        assert!(table.is_cancelled(s1, 1));
        assert!(table.is_cancelled(s2, 2));

        assert!(table.release(s1, 1));
        assert!(table.release(s2, 2));
        assert_eq!(table.cancel_all(), 0);
    }
}
