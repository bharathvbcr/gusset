//! Shared-memory completion ring (`gusset_handle_ring`).
//!
//! Without it, every completion is a `write` by the worker and a `read` by the
//! Go drain reader, and every empty poll while the reader spins is another
//! `read` that returns `EAGAIN`: two to four kernel crossings per call. With
//! it, a worker publishes the completion record into a slot of this ring and
//! the reader polls the ring with plain atomic loads. The pipe becomes a
//! doorbell: a worker writes an 8-byte wake token (ticket 0, which is never a
//! real ticket) only when the reader has announced that it is about to park.
//! In steady state a round trip then makes no system call at all.
//!
//! The ring is a bounded multi-producer, single-consumer queue in the style
//! of Vyukov's: slot `i` carries a sequence number, `i` when free for the
//! producer at position `i`, `i + 1` once that producer has published, and
//! `i + capacity` once the consumer has taken it. Capacity is the pool size
//! rounded up to a power of two. The Go side holds at most `pool_size`
//! unread completions (I4: each needs a permit, returned only after the
//! completion is read), so it never fills. If some host lets it fill anyway,
//! the record goes through the pipe as before and [`RingShared::overflow`]
//! tells the reader to look there.
//!
//! Everything shared is an atomic, so this module needs no `unsafe`: the
//! record words are written with relaxed stores and published by the
//! release store of the sequence number, which the reader loads with acquire
//! semantics before it reads them.
//!
//! The layout is part of the C ABI and is spelled out in `gusset.h`
//! (`GUSSET_RING_*`); `tests/rust/constants_match.rs` checks the offsets.

use super::sync::{AtomicU32, AtomicU64, Ordering, fence};
#[cfg(not(loom))]
use static_assertions::{assert_eq_size, const_assert_eq};

use super::{JobResult, RING_RECORD_MAX};
use crate::header::CancelReason;

/// Bytes per slot: the sequence word, the telemetry words and up to
/// [`RING_RECORD_MAX`] bytes of record, padded to two cache lines so neighbouring slots written by
/// different workers never share a line.
pub const RING_SLOT_BYTES: usize = 128;

/// Record words per slot (the record format of the pipe protocol).
pub(crate) const RECORD_WORDS: usize = RING_RECORD_MAX / 8;

/// Outcome bit flags written into `Slot::outcome_flags` when
/// `GUSSET_FLAG_TELEMETRY` is set on `CallHeader::flags`.
pub const TELEMETRY_OUTCOME_OK: u32 = 1 << 0;
/// Result was returned via a Rust buffer (`JobResult::Buffer`).
pub const TELEMETRY_OUTCOME_BUFFER: u32 = 1 << 1;
/// Engine or runtime returned an error (`JobResult::Err`).
pub const TELEMETRY_OUTCOME_ERR: u32 = 1 << 2;
/// Panic was caught by the worker firewall (`JobResult::Panic`).
pub const TELEMETRY_OUTCOME_PANIC: u32 = 1 << 3;
/// Job was cancelled (`JobResult::Cancelled`).
pub const TELEMETRY_OUTCOME_CANCELLED: u32 = 1 << 4;
/// Job cancellation was caused by deadline expiry (`CancelReason::DeadlineExceeded`).
pub const TELEMETRY_OUTCOME_DEADLINE: u32 = 1 << 5;
/// Small result was carried inline in the completion record.
pub const TELEMETRY_OUTCOME_INLINE: u32 = 1 << 6;

/// The `TELEMETRY_OUTCOME_*` bits for the result a completion announces.
pub(super) fn outcome_flags(result: &JobResult) -> u32 {
    match result {
        JobResult::Ok(_) => TELEMETRY_OUTCOME_OK,
        JobResult::Buffer(_) => TELEMETRY_OUTCOME_BUFFER,
        JobResult::Err(_) => TELEMETRY_OUTCOME_ERR,
        JobResult::Panic { .. } => TELEMETRY_OUTCOME_PANIC,
        JobResult::Cancelled(CancelReason::Explicit) => TELEMETRY_OUTCOME_CANCELLED,
        JobResult::Cancelled(CancelReason::DeadlineExceeded) => {
            TELEMETRY_OUTCOME_CANCELLED | TELEMETRY_OUTCOME_DEADLINE
        }
    }
}

/// Per-call Rust worker telemetry written into a ring slot when
/// `GUSSET_FLAG_TELEMETRY` is set.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SlotTelemetry {
    /// Nanoseconds spent waiting in the worker queue before dequeue; 0 when the
    /// worker faulted before it could be measured.
    pub queue_delay_ns: u64,
    /// Nanoseconds from dequeue to the engine's return; 0 when the worker
    /// faulted before it could be measured.
    pub exec_ns: u64,
    /// Id of the worker that ran the unit. A respawned worker gets a new one.
    pub worker_id: u32,
    /// `TELEMETRY_OUTCOME_*` bits, set by `Handle::complete_tracked`.
    pub outcome_flags: u32,
}

/// One slot. `words` holds a completion record exactly as the pipe protocol
/// would carry it: `[ticket | INLINE_RECORD_FLAG][len][data padded to 8]`, or a
/// bare ticket in word 0.
#[repr(C, align(128))]
pub struct Slot {
    /// Sequence number synchronizing producer and consumer.
    pub seq: AtomicU64,
    /// See [`SlotTelemetry::queue_delay_ns`]. This and the next three are
    /// written only for a job that set `GUSSET_FLAG_TELEMETRY`.
    pub queue_delay_ns: AtomicU64,
    /// See [`SlotTelemetry::exec_ns`].
    pub exec_ns: AtomicU64,
    /// See [`SlotTelemetry::worker_id`].
    pub worker_id: AtomicU32,
    /// See [`SlotTelemetry::outcome_flags`].
    pub outcome_flags: AtomicU32,
    /// Completion record words in the pipe protocol format.
    pub words: [AtomicU64; RECORD_WORDS],
}

/// The ring's shared header. Each field another thread writes sits on its
/// own cache line.
#[repr(C, align(64))]
pub struct RingShared {
    /// Number of slots (a power of two). Written once, before the ring is
    /// handed out.
    pub capacity: u64,
    /// `RING_SLOT_BYTES`, so a C reader can check the stride it compiled.
    pub slot_bytes: u64,
    _pad0: [u64; 6],
    /// Set to 1 by the reader just before it parks on the pipe. The worker
    /// that next publishes swaps it back to 0 and writes one wake token.
    pub waiting: AtomicU32,
    _pad1: [u32; 15],
    /// Records that went through the pipe because the ring was full,
    /// incremented after each such write.
    pub overflow: AtomicU64,
    _pad2: [u64; 7],
    /// Next position a producer claims.
    tail: AtomicU64,
    _pad3: [u64; 7],
}

/// A completion ring: its shared header and slots.
pub struct Ring {
    shared: Box<RingShared>,
    slots: Box<[Slot]>,
    mask: u64,
}

impl Ring {
    /// A ring with room for at least `min_slots` unread completions.
    pub fn new(min_slots: usize) -> Ring {
        let capacity = min_slots.max(2).next_power_of_two();
        let slots: Box<[Slot]> = (0..capacity)
            .map(|i| Slot {
                seq: AtomicU64::new(i as u64),
                queue_delay_ns: AtomicU64::new(0),
                exec_ns: AtomicU64::new(0),
                worker_id: AtomicU32::new(0),
                outcome_flags: AtomicU32::new(0),
                #[cfg(loom)]
                words: std::array::from_fn(|_| AtomicU64::new(0)),
                #[cfg(not(loom))]
                words: [const { AtomicU64::new(0) }; RECORD_WORDS],
            })
            .collect();
        Ring {
            shared: Box::new(RingShared {
                capacity: capacity as u64,
                slot_bytes: RING_SLOT_BYTES as u64,
                _pad0: [0; 6],
                waiting: AtomicU32::new(0),
                _pad1: [0; 15],
                overflow: AtomicU64::new(0),
                _pad2: [0; 7],
                tail: AtomicU64::new(0),
                _pad3: [0; 7],
            }),
            slots,
            mask: capacity as u64 - 1,
        }
    }

    /// The shared header, for the reader.
    pub fn shared(&self) -> &RingShared {
        &self.shared
    }

    /// The first slot, for the reader.
    pub fn slots_ptr(&self) -> *const Slot {
        self.slots.as_ptr()
    }

    /// Publishes `record` (at most `RING_RECORD_MAX` bytes, a multiple of
    /// 8), or returns false when the ring is full.
    ///
    /// `telemetry` is stored before the release store of `seq`. When it is
    /// `None` nothing is written to the slot's telemetry fields.
    pub fn try_publish(&self, record: &[u8], telemetry: Option<SlotTelemetry>) -> bool {
        debug_assert!(record.len() <= RING_RECORD_MAX && record.len().is_multiple_of(8));
        let mut pos = self.shared.tail.load(Ordering::Relaxed);
        loop {
            let slot = &self.slots[(pos & self.mask) as usize];
            let seq = slot.seq.load(Ordering::Acquire);
            match seq.wrapping_sub(pos) as i64 {
                0 => match self.shared.tail.compare_exchange_weak(
                    pos,
                    pos.wrapping_add(1),
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                ) {
                    Ok(_) => {
                        let (words, _) = record.as_chunks::<8>();
                        for (w, chunk) in slot.words.iter().zip(words) {
                            w.store(u64::from_ne_bytes(*chunk), Ordering::Relaxed);
                        }
                        if let Some(t) = telemetry {
                            slot.queue_delay_ns
                                .store(t.queue_delay_ns, Ordering::Relaxed);
                            slot.exec_ns.store(t.exec_ns, Ordering::Relaxed);
                            slot.worker_id.store(t.worker_id, Ordering::Relaxed);
                            slot.outcome_flags.store(t.outcome_flags, Ordering::Relaxed);
                        }
                        slot.seq.store(pos.wrapping_add(1), Ordering::Release);
                        return true;
                    }
                    Err(now) => pos = now,
                },
                // The consumer has not freed this slot yet: full.
                d if d < 0 => return false,
                // Another producer claimed this position; catch up.
                _ => pos = self.shared.tail.load(Ordering::Relaxed),
            }
        }
    }

    /// After a publish: true if the reader announced it is parking, in which
    /// case the caller must write exactly one wake token to the pipe.
    ///
    /// Bit 0 of `waiting` is the parked flag; bits 1..31 carry the count of
    /// failed wake-token writes recorded by [`Ring::note_failed_wake`].
    ///
    /// The reader sets bit 0 (`waiting |= 1`) and then re-checks the ring; this
    /// side stores a slot's sequence and then loads `waiting`. The full fence
    /// makes that a Dekker pair: at least one side sees the other's store, so a
    /// completion is never left in the ring behind a parked reader.
    pub fn take_waiter(&self) -> bool {
        fence(Ordering::SeqCst);
        (self.shared.waiting.load(Ordering::Relaxed) & 1) != 0
            && (self.shared.waiting.fetch_and(!1, Ordering::AcqRel) & 1) != 0
    }

    /// Records that a wake-token pipe write failed after [`Ring::take_waiter`]
    /// cleared bit 0, so the reader reconciles `tokensOwed` without drifting.
    pub fn note_failed_wake(&self) {
        self.shared.waiting.fetch_add(2, Ordering::Release);
    }

    /// Records that one completion went through the pipe instead.
    pub fn note_overflow(&self) {
        self.shared.overflow.fetch_add(1, Ordering::SeqCst);
    }

    /// Test helper: announces a park as the reader must, before it re-checks
    /// the ring. A `SeqCst` store alone is not enough: Apple arm64 compiles it
    /// and the acquire load of the slot to `stlr; ldapr`, which may reorder, so
    /// the reader could park on a slot whose publisher saw `waiting == 0`.
    #[cfg(test)]
    pub fn announce_park_for_test(&self) {
        self.shared.waiting.fetch_or(1, Ordering::SeqCst);
        fence(Ordering::SeqCst);
    }

    /// Test helper: takes the next completion as the reader would, returning
    /// its record words and raw telemetry fields.
    #[cfg(test)]
    pub fn pop_with_telemetry_for_test(
        &self,
        head: &mut u64,
    ) -> Option<([u64; RECORD_WORDS], SlotTelemetry)> {
        let slot = &self.slots[(*head & self.mask) as usize];
        if slot.seq.load(Ordering::Acquire) != head.wrapping_add(1) {
            return None;
        }
        let words = std::array::from_fn(|i| slot.words[i].load(Ordering::Relaxed));
        let telemetry = SlotTelemetry {
            queue_delay_ns: slot.queue_delay_ns.load(Ordering::Relaxed),
            exec_ns: slot.exec_ns.load(Ordering::Relaxed),
            worker_id: slot.worker_id.load(Ordering::Relaxed),
            outcome_flags: slot.outcome_flags.load(Ordering::Relaxed),
        };
        slot.seq
            .store(head.wrapping_add(self.mask + 1), Ordering::Release);
        *head = head.wrapping_add(1);
        Some((words, telemetry))
    }

    /// Test helper: takes the next completion as the reader would, returning
    /// its record words.
    #[cfg(test)]
    pub fn pop_for_test(&self, head: &mut u64) -> Option<[u64; RECORD_WORDS]> {
        self.pop_with_telemetry_for_test(head).map(|(w, _)| w)
    }

    /// Test helper: pre-fills the telemetry fields of slot `idx` with a sentinel
    /// to verify that unobserved publishes write none of them.
    #[cfg(test)]
    pub fn set_slot_telemetry_sentinel_for_test(&self, idx: usize, sentinel: SlotTelemetry) {
        let slot = &self.slots[idx & self.mask as usize];
        slot.queue_delay_ns
            .store(sentinel.queue_delay_ns, Ordering::Relaxed);
        slot.exec_ns.store(sentinel.exec_ns, Ordering::Relaxed);
        slot.worker_id.store(sentinel.worker_id, Ordering::Relaxed);
        slot.outcome_flags
            .store(sentinel.outcome_flags, Ordering::Relaxed);
    }
}

/// Byte offsets of the shared fields, checked against `gusset.h`.
pub const RING_OFF_CAPACITY: usize = std::mem::offset_of!(RingShared, capacity);
/// See [`RING_OFF_CAPACITY`].
pub const RING_OFF_SLOT_BYTES: usize = std::mem::offset_of!(RingShared, slot_bytes);
/// See [`RING_OFF_CAPACITY`].
pub const RING_OFF_WAITING: usize = std::mem::offset_of!(RingShared, waiting);
/// See [`RING_OFF_CAPACITY`].
pub const RING_OFF_OVERFLOW: usize = std::mem::offset_of!(RingShared, overflow);
/// Offset of the record inside a slot, after the sequence and telemetry.
pub const RING_SLOT_OFF_RECORD: usize = std::mem::offset_of!(Slot, words);
/// Offset of `queue_delay_ns` (u64) inside a slot.
pub const RING_SLOT_OFF_QUEUE_DELAY_NS: usize = std::mem::offset_of!(Slot, queue_delay_ns);
/// Offset of `exec_ns` (u64) inside a slot.
pub const RING_SLOT_OFF_EXEC_NS: usize = std::mem::offset_of!(Slot, exec_ns);
/// Offset of `worker_id` (u32) inside a slot.
pub const RING_SLOT_OFF_WORKER_ID: usize = std::mem::offset_of!(Slot, worker_id);
/// Offset of `outcome_flags` (u32) inside a slot.
pub const RING_SLOT_OFF_OUTCOME_FLAGS: usize = std::mem::offset_of!(Slot, outcome_flags);

#[cfg(not(loom))]
mod layout_asserts {
    use super::*;

    assert_eq_size!(Slot, [u8; RING_SLOT_BYTES]);
    const_assert_eq!(std::mem::align_of::<Slot>(), 128);
    const_assert_eq!(std::mem::offset_of!(Slot, seq), 0);
    const_assert_eq!(RING_SLOT_OFF_QUEUE_DELAY_NS, 8);
    const_assert_eq!(RING_SLOT_OFF_EXEC_NS, 16);
    const_assert_eq!(RING_SLOT_OFF_WORKER_ID, 24);
    const_assert_eq!(RING_SLOT_OFF_OUTCOME_FLAGS, 28);
    const_assert_eq!(RING_SLOT_OFF_RECORD, 32);
    const_assert_eq!(RING_SLOT_OFF_RECORD + RING_RECORD_MAX, RING_SLOT_BYTES);

    assert_eq_size!(RingShared, [u8; 256]);
    const_assert_eq!(std::mem::align_of::<RingShared>(), 64);
    const_assert_eq!(std::mem::offset_of!(RingShared, capacity), 0);
    const_assert_eq!(std::mem::offset_of!(RingShared, slot_bytes), 8);
    const_assert_eq!(std::mem::offset_of!(RingShared, _pad0), 16);
    const_assert_eq!(std::mem::offset_of!(RingShared, waiting), 64);
    const_assert_eq!(std::mem::offset_of!(RingShared, _pad1), 68);
    const_assert_eq!(std::mem::offset_of!(RingShared, overflow), 128);
    const_assert_eq!(std::mem::offset_of!(RingShared, _pad2), 136);
    const_assert_eq!(std::mem::offset_of!(RingShared, tail), 192);
    const_assert_eq!(std::mem::offset_of!(RingShared, _pad3), 200);
}

#[cfg(all(test, not(loom)))]
mod tests {
    use super::*;
    use std::sync::Arc;

    fn rec(t: u64) -> [u8; 8] {
        t.to_ne_bytes()
    }

    #[test]
    fn capacity_rounds_up_and_full_ring_refuses() {
        let r = Ring::new(3);
        assert_eq!(r.shared().capacity, 4);
        for t in 1..=4 {
            assert!(r.try_publish(&rec(t), None));
        }
        assert!(
            !r.try_publish(&rec(5), None),
            "a full ring must refuse, not overwrite"
        );
        let mut head = 0;
        assert_eq!(r.pop_for_test(&mut head).map(|w| w[0]), Some(1));
        assert!(r.try_publish(&rec(5), None), "a freed slot is reusable");
        let got: Vec<u64> =
            std::iter::from_fn(|| r.pop_for_test(&mut head).map(|w| w[0])).collect();
        assert_eq!(got, vec![2, 3, 4, 5]);
    }

    #[test]
    fn waiter_is_taken_exactly_once() {
        let r = Ring::new(2);
        assert!(!r.take_waiter());
        r.shared().waiting.store(1, Ordering::SeqCst);
        assert!(r.take_waiter());
        assert!(!r.take_waiter(), "one park, one token");
    }

    #[test]
    fn failed_wake_records_in_upper_bits_without_disturbing_waiter_bit() {
        let r = Ring::new(2);
        r.shared().waiting.store(1, Ordering::SeqCst);
        assert!(r.take_waiter());
        assert_eq!(r.shared().waiting.load(Ordering::SeqCst), 0);

        // Simulate failed pipe write after take_waiter().
        r.note_failed_wake();
        let val = r.shared().waiting.load(Ordering::SeqCst);
        assert_eq!(val & 1, 0, "waiter bit must remain clear");
        assert_eq!(val >> 1, 1, "failed wake count must be 1");

        // Reader sets bit 0 again while failed wake is still unread.
        r.shared().waiting.fetch_or(1, Ordering::SeqCst);
        assert!(r.take_waiter(), "take_waiter must still take bit 0");
        let after = r.shared().waiting.load(Ordering::SeqCst);
        assert_eq!(after & 1, 0);
        assert_eq!(after >> 1, 1, "take_waiter must preserve failed wake count");
    }

    /// The park handshake is a Dekker pair: never may the reader decide to
    /// park (it swapped `waiting = 1`, then found the slot unpublished) while
    /// the publisher skips the wake token (it published, then found
    /// `waiting == 0`). The reader side is written as Go's `waitRing`
    /// behaves: `atomic.SwapUint32(waiting, 1)` (sequentially consistent swap,
    /// `SWPALW` on ARM64) followed by an atomic load of the slot sequence.
    /// Small enough for Miri, whose weak-memory emulation is what can expose
    /// a missing fence:
    /// `cargo +nightly miri test -p gusset --lib ring -- -Zmiri-many-seeds`.
    #[test]
    fn park_handshake_never_loses_a_wake() {
        use std::sync::atomic::AtomicBool;
        let rounds = if cfg!(miri) { 20 } else { 2000 };
        for _ in 0..rounds {
            let r = Arc::new(Ring::new(2));
            let token = Arc::new(AtomicBool::new(false));
            let producer = {
                let r = Arc::clone(&r);
                let token = Arc::clone(&token);
                std::thread::spawn(move || {
                    assert!(r.try_publish(&rec(7), None));
                    if r.take_waiter() {
                        token.store(true, Ordering::SeqCst);
                    }
                })
            };
            // Reader (Go's waitRing): announce with atomic swap, then re-check the ring.
            r.shared().waiting.swap(1, Ordering::SeqCst);
            let parks = r.slots[0].seq.load(Ordering::SeqCst) != 1;
            if producer.join().is_err() {
                panic!("producer panicked");
            }
            assert!(
                !parks || token.load(Ordering::SeqCst),
                "reader parked on an unpublished slot and no wake token was written"
            );
        }
    }

    #[test]
    fn concurrent_producers_lose_and_duplicate_nothing() {
        let r = Arc::new(Ring::new(8));
        let per = if cfg!(miri) { 128u64 } else { 20_000u64 };
        let producers: Vec<_> = (0..4u64)
            .map(|p| {
                let r = Arc::clone(&r);
                std::thread::spawn(move || {
                    for i in 0..per {
                        let t = p * per + i + 1;
                        let mut record = [0u8; 24];
                        record[..8].copy_from_slice(&t.to_ne_bytes());
                        record[8..16].copy_from_slice(&(!t).to_ne_bytes());
                        while !r.try_publish(&record, None) {
                            std::hint::spin_loop();
                        }
                    }
                })
            })
            .collect();
        let mut head = 0u64;
        let mut seen = Vec::with_capacity((4 * per) as usize);
        while seen.len() < (4 * per) as usize {
            if let Some(w) = r.pop_for_test(&mut head) {
                assert_eq!(w[1], !w[0], "a record was torn");
                seen.push(w[0]);
            } else {
                std::hint::spin_loop();
            }
        }
        for p in producers {
            if p.join().is_err() {
                panic!("producer panicked");
            }
        }
        seen.sort_unstable();
        assert!(seen.iter().copied().eq(1..=4 * per));
    }

    #[test]
    fn telemetry_none_leaves_the_slot_fields_untouched() {
        let r = Ring::new(2);
        let sentinel = SlotTelemetry {
            queue_delay_ns: 0xDEAD_BEEF_CAFE_BABE,
            exec_ns: 0x1122_3344_5566_7788,
            worker_id: 0xABCD_1234,
            outcome_flags: 0x5678_EF01,
        };
        r.set_slot_telemetry_sentinel_for_test(0, sentinel);
        assert!(r.try_publish(&rec(42), None));

        let mut head = 0;
        let (words, got) = match r.pop_with_telemetry_for_test(&mut head) {
            Some(v) => v,
            None => panic!("expected published slot"),
        };
        assert_eq!(words[0], 42);
        assert_eq!(
            got, sentinel,
            "try_publish with telemetry=None must not write the slot telemetry"
        );
    }

    #[test]
    fn telemetry_some_writes_all_four_fields_before_release() {
        let r = Ring::new(2);
        let want = SlotTelemetry {
            queue_delay_ns: 12_345,
            exec_ns: 67_890,
            worker_id: 3,
            outcome_flags: TELEMETRY_OUTCOME_OK | TELEMETRY_OUTCOME_INLINE,
        };
        assert!(r.try_publish(&rec(99), Some(want)));

        let mut head = 0;
        let (words, got) = match r.pop_with_telemetry_for_test(&mut head) {
            Some(v) => v,
            None => panic!("expected published slot"),
        };
        assert_eq!(words[0], 99);
        assert_eq!(got, want);
    }
}

#[cfg(kani)]
mod kani_proofs {
    use super::*;

    #[kani::proof]
    #[kani::unwind(4)]
    fn verify_ring_try_publish_sequence_arithmetic() {
        let r = Ring::new(2);
        let base: u64 = kani::any();
        // Initialize ring at an arbitrary starting sequence (including near u64::MAX
        // wrap-around) to verify wrapping sequence arithmetic across boundaries.
        r.shared.tail.store(base, Ordering::Relaxed);
        r.slots[(base & r.mask) as usize]
            .seq
            .store(base, Ordering::Relaxed);
        r.slots[(base.wrapping_add(1) & r.mask) as usize]
            .seq
            .store(base.wrapping_add(1), Ordering::Relaxed);

        let rec1: [u8; 8] = kani::any();
        let rec2: [u8; 8] = kani::any();
        let rec3: [u8; 8] = kani::any();

        // First two publishes fill capacity 2 and advance seq to pos + 1.
        assert!(r.try_publish(&rec1, None));
        assert_eq!(
            r.slots[(base & r.mask) as usize]
                .seq
                .load(Ordering::Acquire),
            base.wrapping_add(1)
        );
        assert_eq!(
            r.slots[(base & r.mask) as usize].words[0].load(Ordering::Relaxed),
            u64::from_ne_bytes(rec1)
        );

        assert!(r.try_publish(&rec2, None));
        assert_eq!(
            r.slots[(base.wrapping_add(1) & r.mask) as usize]
                .seq
                .load(Ordering::Acquire),
            base.wrapping_add(2)
        );
        assert_eq!(r.shared.tail.load(Ordering::Relaxed), base.wrapping_add(2));

        // Third publish sees a full ring and must refuse without mutating tail or slot 0.
        assert!(!r.try_publish(&rec3, None));
        assert_eq!(r.shared.tail.load(Ordering::Relaxed), base.wrapping_add(2));
        assert_eq!(
            r.slots[(base & r.mask) as usize].words[0].load(Ordering::Relaxed),
            u64::from_ne_bytes(rec1)
        );

        // Consumer frees slot at `base` by storing `base + capacity`.
        r.slots[(base & r.mask) as usize]
            .seq
            .store(base.wrapping_add(2), Ordering::Release);

        // Now the third publish succeeds and writes into the freed slot.
        assert!(r.try_publish(&rec3, None));
        assert_eq!(
            r.slots[(base & r.mask) as usize]
                .seq
                .load(Ordering::Acquire),
            base.wrapping_add(3)
        );
        assert_eq!(
            r.slots[(base & r.mask) as usize].words[0].load(Ordering::Relaxed),
            u64::from_ne_bytes(rec3)
        );
        assert_eq!(r.shared.tail.load(Ordering::Relaxed), base.wrapping_add(3));
    }

    #[kani::proof]
    #[kani::unwind(4)]
    fn verify_ring_try_publish_full_slot_refusal() {
        let r = Ring::new(2);
        let pos: u64 = kani::any();
        let neg_delta: i64 = kani::any();
        kani::assume(neg_delta < 0);

        r.shared.tail.store(pos, Ordering::Relaxed);
        let idx = (pos & r.mask) as usize;
        let slot_seq = pos.wrapping_add(neg_delta as u64);
        r.slots[idx].seq.store(slot_seq, Ordering::Relaxed);

        let rec: [u8; 8] = kani::any();
        assert!(!r.try_publish(&rec, None));
        assert_eq!(r.shared.tail.load(Ordering::Relaxed), pos);
        assert_eq!(r.slots[idx].seq.load(Ordering::Relaxed), slot_seq);
    }
}
#[cfg(all(test, loom))]
mod loom_tests {
    use super::super::sync::{Arc, AtomicBool, AtomicUsize, Ordering, fence};
    use super::*;

    fn rec(t: u64) -> [u8; 8] {
        t.to_ne_bytes()
    }

    /// Deterministic model check of the Dekker park handshake between Rust's
    /// `try_publish` + `take_waiter` and Go's `waitRing` (`ticket_reader.go`).
    ///
    /// Go's `atomic.OrUint32(waiting, 1)` emits `LDSETALW` on ARM64 (RCsc
    /// sequentially consistent RMW), modeled by `announce_park_for_test` as
    /// `fetch_or(1)` plus `fence(SeqCst)` before reading the slot sequence
    /// (`ringReady`).
    /// Weakening `fence(Ordering::SeqCst)` in `Ring::take_waiter` allows
    /// StoreLoad reordering and fails this test deterministically.
    #[test]
    fn dekker_park_handshake_never_loses_a_wake() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let token = Arc::new(AtomicBool::new(false));
            let producer = {
                let r = Arc::clone(&r);
                let token = Arc::clone(&token);
                loom::thread::spawn(move || {
                    assert!(r.try_publish(&rec(7), None));
                    if r.take_waiter() {
                        token.store(true, Ordering::Release);
                    }
                })
            };

            // Reader (Go's waitRing): announce waiting, then re-check the ring.
            r.announce_park_for_test();
            let parks = r.slots[0].seq.load(Ordering::Acquire) != 1;
            let took = if parks {
                // Reader parks on the pipe while `waiting` remains 1, and
                // clears `waiting` only after waking (once the producer ran).
                if producer.join().is_err() {
                    panic!("producer panicked");
                }
                r.shared().waiting.swap(0, Ordering::AcqRel) & 1 == 0
            } else {
                // Reader observed the completion and skips parking, clearing
                // `waiting` concurrently with the producer's `take_waiter`.
                let took = r.shared().waiting.swap(0, Ordering::AcqRel) & 1 == 0;
                if producer.join().is_err() {
                    panic!("producer panicked");
                }
                took
            };

            let woke = token.load(Ordering::Acquire);
            assert!(
                !parks || woke,
                "reader parked on an unpublished slot and no wake token was written"
            );
            assert_eq!(
                took, woke,
                "reader's tokensOwed accounting disagreed with producer's wake token"
            );
        });
    }

    /// Multi-producer `try_publish` with slot wrap-around (2 producers across
    /// two rounds on a 2-slot ring, plus full-ring refusal) loses, duplicates,
    /// and tears nothing.
    #[test]
    fn mpsc_try_publish_wrap_around_loses_and_duplicates_nothing() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let mut head = 0u64;
            let mut seen = Vec::with_capacity(4);

            for round in 0..2u64 {
                let producers: Vec<_> = (0..2u64)
                    .map(|p| {
                        let r = Arc::clone(&r);
                        loom::thread::spawn(move || {
                            let t = round * 2 + p + 1;
                            let mut record = [0u8; 16];
                            record[..8].copy_from_slice(&t.to_ne_bytes());
                            record[8..16].copy_from_slice(&(!t).to_ne_bytes());
                            assert!(
                                r.try_publish(&record, None),
                                "ring of capacity 2 must accept 2 concurrent publishes"
                            );
                        })
                    })
                    .collect();

                for p in producers {
                    if p.join().is_err() {
                        panic!("producer panicked");
                    }
                }

                // Ring is now full; a third publish must be refused.
                assert!(
                    !r.try_publish(&rec(99), None),
                    "full ring must refuse rather than overwrite"
                );

                // Drain both slots so the next round wraps around onto them.
                for _ in 0..2 {
                    let w = match r.pop_for_test(&mut head) {
                        Some(w) => w,
                        None => panic!("expected published record in round {round}"),
                    };
                    assert_eq!(w[1], !w[0], "a record was torn");
                    seen.push(w[0]);
                }
            }

            seen.sort_unstable();
            assert_eq!(seen, vec![1, 2, 3, 4]);
        });
    }

    /// Concurrent `note_overflow` increments never lose updates and remain
    /// ordered after the pipe write observed by `waitRing`'s `overflowPending`.
    #[test]
    fn concurrent_note_overflow_races() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let pipe_records = Arc::new(AtomicUsize::new(0));

            let p1 = {
                let r = Arc::clone(&r);
                let pipe_records = Arc::clone(&pipe_records);
                loom::thread::spawn(move || {
                    pipe_records.fetch_add(1, Ordering::Release);
                    r.note_overflow();
                })
            };
            let p2 = {
                let r = Arc::clone(&r);
                let pipe_records = Arc::clone(&pipe_records);
                loom::thread::spawn(move || {
                    pipe_records.fetch_add(1, Ordering::Release);
                    r.note_overflow();
                })
            };

            // Reader checks overflowPending() after announcing waiting, as in
            // Go's waitRing.
            r.shared().waiting.fetch_or(1, Ordering::AcqRel);
            fence(Ordering::SeqCst);
            let ov = r.shared().overflow.load(Ordering::Acquire);
            if ov > 0 {
                assert!(
                    pipe_records.load(Ordering::Acquire) >= ov as usize,
                    "overflow counter advanced ahead of the pipe write"
                );
            }

            if p1.join().is_err() || p2.join().is_err() {
                panic!("producer panicked");
            }

            assert_eq!(r.shared().overflow.load(Ordering::SeqCst), 2);
            assert_eq!(pipe_records.load(Ordering::SeqCst), 2);
        });
    }
}
