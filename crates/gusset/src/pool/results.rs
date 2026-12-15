//! Fixed-size slot-indexed result table for non-inline completions.
//!
//! Replaces `Mutex<IdMap<u64, JobResult>>` on `Handle`. Workers insert large
//! or non-inline results into a cache-line-padded slot indexed directly by
//! `ticket & mask`, avoiding map hashing and shared mutex contention on `take`.
//! A cold overflow map backs any Rust-only burst that leaves more than
//! `4 * pool_size` un-taken results simultaneously.

use super::{lock_recover, IdMap, JobResult};
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::Mutex;

#[repr(align(64))]
struct ResultSlot {
    /// Ticket stored in this slot, or 0 when empty.
    ticket: AtomicU64,
    entry: Mutex<Option<(u64, JobResult)>>,
}

/// Fixed-size slot-indexed table of completed [`JobResult`]s awaiting `take`.
pub(crate) struct ResultTable {
    slots: Box<[ResultSlot]>,
    mask: usize,
    overflow_count: AtomicUsize,
    overflow: Mutex<IdMap<u64, JobResult>>,
}

impl ResultTable {
    /// Creates a result table sized for `pool_size` workers.
    pub(crate) fn new(pool_size: usize) -> Self {
        let cap = pool_size.saturating_mul(4).max(32).next_power_of_two();
        let mut slots = Vec::with_capacity(cap);
        for _ in 0..cap {
            slots.push(ResultSlot {
                ticket: AtomicU64::new(0),
                entry: Mutex::new(None),
            });
        }
        Self {
            slots: slots.into_boxed_slice(),
            mask: cap - 1,
            overflow_count: AtomicUsize::new(0),
            overflow: Mutex::new(IdMap::default()),
        }
    }

    /// Stores `result` for `ticket`.
    pub(crate) fn insert(&self, ticket: u64, result: JobResult) {
        debug_assert!(ticket != 0);
        let start = (ticket as usize) & self.mask;
        let len = self.slots.len();
        for step in 0..len {
            let idx = (start + step) & self.mask;
            let slot = &self.slots[idx];
            if slot.ticket.load(Ordering::Relaxed) != 0 {
                continue;
            }
            let mut guard = lock_recover(&slot.entry);
            if guard.is_none() {
                *guard = Some((ticket, result));
                slot.ticket.store(ticket, Ordering::Release);
                return;
            }
        }
        let mut map = lock_recover(&self.overflow);
        map.insert(ticket, result);
        self.overflow_count.store(map.len(), Ordering::Release);
    }

    /// Moves out the result for `ticket` (exactly once).
    pub(crate) fn take(&self, ticket: u64) -> Option<JobResult> {
        if ticket == 0 {
            return None;
        }
        let start = (ticket as usize) & self.mask;
        let len = self.slots.len();
        for step in 0..len {
            let idx = (start + step) & self.mask;
            let slot = &self.slots[idx];
            if slot.ticket.load(Ordering::Acquire) != ticket {
                continue;
            }
            let mut guard = lock_recover(&slot.entry);
            if let Some((t, _)) = guard.as_ref() {
                if *t == ticket {
                    let res = guard.take().map(|(_, r)| r);
                    slot.ticket.store(0, Ordering::Release);
                    return res;
                }
            }
        }
        if self.overflow_count.load(Ordering::Acquire) > 0 {
            let mut map = lock_recover(&self.overflow);
            let res = map.remove(&ticket);
            if res.is_some() {
                self.overflow_count.store(map.len(), Ordering::Release);
            }
            return res;
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn insert_and_take_once_with_collisions_and_overflow() {
        let table = ResultTable::new(1); // 32 slots
        for t in 1..=40u64 {
            table.insert(t, JobResult::Ok(vec![t as u8]));
        }
        for t in 1..=40u64 {
            let got = table.take(t);
            assert!(matches!(got, Some(JobResult::Ok(v)) if v == vec![t as u8]));
            assert!(table.take(t).is_none(), "second take must return None");
        }
        assert!(table.take(0).is_none());
    }
}
