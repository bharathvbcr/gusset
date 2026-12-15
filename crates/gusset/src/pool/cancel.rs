//! Lock-free fixed-size cancel table (I3, R9).
//!
//! Replaces `Mutex<IdMap<u64, Arc<AtomicBool>>>` on `Handle`. Each slot is a
//! cache-line-padded `AtomicU64` holding `0` (empty), `ticket` (live), or
//! `ticket | CANCEL_BIT` (live and cancelled). Because Gusset ticket ids stay
//! strictly below `1 << 63` (`ID_CEILING`), bit 63 never collides with a
//! ticket id.
//!
//! Normal submissions claim a slot with a single CAS and zero heap
//! allocations. A cold mutex-guarded overflow map handles pathological
//! Rust-only bursts where more than `4 * pool_size` threads call `submit`
//! simultaneously against a full queue.

use super::{lock_recover, IdMap};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};

/// High bit of a slot word, set when the ticket in that slot is cancelled.
/// Tickets are always `< 1 << 63` (`ID_CEILING`).
const CANCEL_BIT: u64 = 1 << 63;

/// One cache-line-padded cancel slot so concurrent submitters and workers
/// never false-share adjacent tickets.
#[repr(align(64))]
#[derive(Debug)]
struct CancelSlot(AtomicU64);

/// Location of a registered ticket inside [`CancelTable`].
#[derive(Debug, Clone)]
pub(crate) enum CancelEntry {
    /// Stored directly in `slots[index]` with zero heap allocation.
    Slot { index: usize, ticket: u64 },
    /// Stored in the cold overflow map (only when every slot was transiently occupied).
    Overflow { ticket: u64, flag: Arc<AtomicBool> },
}

/// Fixed-size atomic cancel table with a cold overflow fallback.
#[derive(Debug)]
pub(crate) struct CancelTable {
    slots: Box<[CancelSlot]>,
    mask: usize,
    overflow_count: AtomicUsize,
    overflow: Mutex<IdMap<u64, Arc<AtomicBool>>>,
}

impl CancelTable {
    /// Creates a cancel table sized for `pool_size` workers.
    ///
    /// Sized to at least `pool_size * 4` (minimum 32, rounded up to a power of
    /// two) so that `pool_size` running jobs plus `pool_size * 2` queued jobs
    /// stay under 75% occupancy and normal Go-semaphore-bounded calls stay
    /// under 25% occupancy.
    pub(crate) fn new(pool_size: usize) -> Self {
        let cap = pool_size.saturating_mul(4).max(32).next_power_of_two();
        let mut slots = Vec::with_capacity(cap);
        for _ in 0..cap {
            slots.push(CancelSlot(AtomicU64::new(0)));
        }
        Self {
            slots: slots.into_boxed_slice(),
            mask: cap - 1,
            overflow_count: AtomicUsize::new(0),
            overflow: Mutex::new(IdMap::default()),
        }
    }

    /// Registers `ticket` as in-flight and not yet cancelled.
    ///
    /// Uses `SeqCst` on slot publication so it pairs with `SHUTTING_DOWN` in
    /// `begin_shutdown` and `cancel_all` without a shared lock.
    pub(crate) fn insert(&self, ticket: u64) -> CancelEntry {
        debug_assert!(ticket != 0 && (ticket & CANCEL_BIT) == 0);
        let start = (ticket as usize) & self.mask;
        let len = self.slots.len();
        for step in 0..len {
            let idx = (start + step) & self.mask;
            let slot = &self.slots[idx].0;
            if slot.load(Ordering::Relaxed) == 0
                && slot
                    .compare_exchange(0, ticket, Ordering::SeqCst, Ordering::Relaxed)
                    .is_ok()
            {
                return CancelEntry::Slot { index: idx, ticket };
            }
        }
        let flag = Arc::new(AtomicBool::new(false));
        let mut map = lock_recover(&self.overflow);
        map.insert(ticket, Arc::clone(&flag));
        self.overflow_count.store(map.len(), Ordering::SeqCst);
        CancelEntry::Overflow { ticket, flag }
    }

    /// Marks the slot at `entry` as cancelled.
    pub(crate) fn cancel_entry(&self, entry: &CancelEntry) {
        match entry {
            CancelEntry::Slot { index, ticket } => {
                let slot = &self.slots[*index].0;
                loop {
                    let v = slot.load(Ordering::Acquire);
                    if (v & !CANCEL_BIT) != *ticket {
                        return;
                    }
                    if (v & CANCEL_BIT) != 0 {
                        return;
                    }
                    if slot
                        .compare_exchange_weak(
                            v,
                            v | CANCEL_BIT,
                            Ordering::AcqRel,
                            Ordering::Acquire,
                        )
                        .is_ok()
                    {
                        return;
                    }
                }
            }
            CancelEntry::Overflow { flag, .. } => {
                flag.store(true, Ordering::Release);
            }
        }
    }

    /// Checks whether `ticket` at `index` has been cancelled.
    #[inline]
    pub(crate) fn is_cancelled_slot(&self, index: usize, ticket: u64) -> bool {
        self.slots[index].0.load(Ordering::Acquire) == (ticket | CANCEL_BIT)
    }

    /// Removes a previously inserted entry. Idempotent: a second call for the
    /// same entry is a no-op.
    pub(crate) fn remove(&self, entry: &CancelEntry) {
        match entry {
            CancelEntry::Slot { index, ticket } => {
                let slot = &self.slots[*index].0;
                loop {
                    let v = slot.load(Ordering::Acquire);
                    if (v & !CANCEL_BIT) != *ticket {
                        return;
                    }
                    if slot
                        .compare_exchange_weak(v, 0, Ordering::AcqRel, Ordering::Acquire)
                        .is_ok()
                    {
                        return;
                    }
                }
            }
            CancelEntry::Overflow { ticket, .. } => {
                let mut map = lock_recover(&self.overflow);
                if map.remove(ticket).is_some() {
                    self.overflow_count.store(map.len(), Ordering::Release);
                }
            }
        }
    }

    /// Cancels `ticket`, returning whether a live entry was found.
    pub(crate) fn cancel(&self, ticket: u64) -> bool {
        if ticket == 0 || (ticket & CANCEL_BIT) != 0 {
            return false;
        }
        let start = (ticket as usize) & self.mask;
        let len = self.slots.len();
        for step in 0..len {
            let idx = (start + step) & self.mask;
            let slot = &self.slots[idx].0;
            loop {
                let v = slot.load(Ordering::Acquire);
                if (v & !CANCEL_BIT) != ticket {
                    break;
                }
                if (v & CANCEL_BIT) != 0 {
                    return true;
                }
                if slot
                    .compare_exchange_weak(v, v | CANCEL_BIT, Ordering::AcqRel, Ordering::Acquire)
                    .is_ok()
                {
                    return true;
                }
            }
        }
        if self.overflow_count.load(Ordering::Acquire) > 0 {
            let map = lock_recover(&self.overflow);
            if let Some(flag) = map.get(&ticket) {
                flag.store(true, Ordering::Release);
                return true;
            }
        }
        false
    }

    /// Cancels all live tickets and returns how many were live.
    ///
    /// Uses `SeqCst` so any submission that inserted before `begin_shutdown`
    /// set `SHUTTING_DOWN` is observed and cancelled here.
    pub(crate) fn cancel_all(&self) -> usize {
        let mut count = 0;
        for slot in self.slots.iter() {
            loop {
                let v = slot.0.load(Ordering::SeqCst);
                if v == 0 {
                    break;
                }
                if (v & CANCEL_BIT) != 0 {
                    count += 1;
                    break;
                }
                if slot
                    .0
                    .compare_exchange_weak(v, v | CANCEL_BIT, Ordering::SeqCst, Ordering::SeqCst)
                    .is_ok()
                {
                    count += 1;
                    break;
                }
            }
        }
        if self.overflow_count.load(Ordering::SeqCst) > 0 {
            let map = lock_recover(&self.overflow);
            for flag in map.values() {
                flag.store(true, Ordering::Release);
            }
            count += map.len();
        }
        count
    }

    /// Number of currently in-flight tickets.
    ///
    /// Called only on cold paths (`gusset_shutdown` drain and tests), so
    /// scanning the fixed table avoids maintaining a contended shared counter
    /// on the hot submit/complete path.
    pub(crate) fn in_flight(&self) -> usize {
        let mut count = 0;
        for slot in self.slots.iter() {
            if slot.0.load(Ordering::Acquire) != 0 {
                count += 1;
            }
        }
        if self.overflow_count.load(Ordering::Acquire) > 0 {
            count += lock_recover(&self.overflow).len();
        }
        count
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn insert_check_cancel_and_remove_lifecycle() {
        let table = CancelTable::new(4);
        assert_eq!(table.in_flight(), 0);

        let e1 = table.insert(10);
        let e2 = table.insert(11);
        assert_eq!(table.in_flight(), 2);

        if let CancelEntry::Slot { index, ticket } = &e1 {
            assert!(!table.is_cancelled_slot(*index, *ticket));
        } else {
            panic!("expected slot entry");
        }

        assert!(table.cancel(10));
        assert!(!table.cancel(999));

        if let CancelEntry::Slot { index, ticket } = &e1 {
            assert!(table.is_cancelled_slot(*index, *ticket));
        }
        if let CancelEntry::Slot { index, ticket } = &e2 {
            assert!(!table.is_cancelled_slot(*index, *ticket));
        }

        // Remove is idempotent.
        table.remove(&e1);
        table.remove(&e1);
        assert_eq!(table.in_flight(), 1);
        assert!(!table.cancel(10));

        assert_eq!(table.cancel_all(), 1);
        if let CancelEntry::Slot { index, ticket } = &e2 {
            assert!(table.is_cancelled_slot(*index, *ticket));
        }
        table.remove(&e2);
        assert_eq!(table.in_flight(), 0);
    }

    #[test]
    fn handles_hash_collisions_and_overflow_fallback() {
        let table = CancelTable::new(1); // 32 slots
        let mut entries = Vec::new();
        // Insert 40 tickets so the last 8 spill into overflow.
        for t in 1..=40u64 {
            entries.push(table.insert(t));
        }
        assert_eq!(table.in_flight(), 40);
        assert!(table.cancel(1));
        assert!(table.cancel(35));
        assert_eq!(table.cancel_all(), 40);
        for e in &entries {
            table.remove(e);
        }
        assert_eq!(table.in_flight(), 0);
    }
}
