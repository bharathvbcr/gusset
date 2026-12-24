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

use super::INLINE_RECORD_MAX;

/// Bytes per slot: the sequence word and up to [`INLINE_RECORD_MAX`] bytes
/// of record, padded to two cache lines so neighbouring slots written by
/// different workers never share a line.
pub const RING_SLOT_BYTES: usize = 128;

/// Record words per slot (the record format of the pipe protocol).
const RECORD_WORDS: usize = INLINE_RECORD_MAX / 8;

/// One slot. `words` holds a completion record exactly as the pipe protocol
/// would carry it: `[ticket | INLINE_RECORD_FLAG][len][data padded to 8]`, or a
/// bare ticket in word 0.
#[repr(C, align(128))]
pub struct Slot {
    seq: AtomicU64,
    words: [AtomicU64; RECORD_WORDS],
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

    /// Publishes `record` (at most `INLINE_RECORD_MAX` bytes, a multiple of
    /// 8), or returns false when the ring is full.
    pub fn try_publish(&self, record: &[u8]) -> bool {
        debug_assert!(record.len() <= INLINE_RECORD_MAX && record.len().is_multiple_of(8));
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

    /// Test helper: takes the next completion as the reader would, returning
    /// its record words.
    #[cfg(test)]
    pub fn pop_for_test(&self, head: &mut u64) -> Option<[u64; RECORD_WORDS]> {
        let slot = &self.slots[(*head & self.mask) as usize];
        if slot.seq.load(Ordering::Acquire) != head.wrapping_add(1) {
            return None;
        }
        let words = std::array::from_fn(|i| slot.words[i].load(Ordering::Relaxed));
        slot.seq
            .store(head.wrapping_add(self.mask + 1), Ordering::Release);
        *head = head.wrapping_add(1);
        Some(words)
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
/// Offset of the record inside a slot (the sequence word comes first).
pub const RING_SLOT_OFF_RECORD: usize = std::mem::offset_of!(Slot, words);

#[cfg(not(loom))]
const _: () = assert!(std::mem::size_of::<Slot>() == RING_SLOT_BYTES);
#[cfg(not(loom))]
const _: () = assert!(RING_SLOT_OFF_RECORD == 8);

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
            assert!(r.try_publish(&rec(t)));
        }
        assert!(
            !r.try_publish(&rec(5)),
            "a full ring must refuse, not overwrite"
        );
        let mut head = 0;
        assert_eq!(r.pop_for_test(&mut head).map(|w| w[0]), Some(1));
        assert!(r.try_publish(&rec(5)), "a freed slot is reusable");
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
                    assert!(r.try_publish(&rec(7)));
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
                        while !r.try_publish(&record) {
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
        assert!(r.try_publish(&rec1));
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

        assert!(r.try_publish(&rec2));
        assert_eq!(
            r.slots[(base.wrapping_add(1) & r.mask) as usize]
                .seq
                .load(Ordering::Acquire),
            base.wrapping_add(2)
        );
        assert_eq!(r.shared.tail.load(Ordering::Relaxed), base.wrapping_add(2));

        // Third publish sees a full ring and must refuse without mutating tail or slot 0.
        assert!(!r.try_publish(&rec3));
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
        assert!(r.try_publish(&rec3));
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
        assert!(!r.try_publish(&rec));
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
    /// sequentially consistent RMW), modeled here as `fetch_or(1, AcqRel)` plus
    /// `fence(SeqCst)` before reading the slot sequence (`ringReady`).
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
                    assert!(r.try_publish(&rec(7)));
                    if r.take_waiter() {
                        token.store(true, Ordering::Release);
                    }
                })
            };

            // Reader (Go's waitRing): announce waiting with an AcqRel swap
            // and sequential-consistency barrier, then re-check the ring.
            r.shared().waiting.fetch_or(1, Ordering::AcqRel);
            fence(Ordering::SeqCst);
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
                                r.try_publish(&record),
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
                    !r.try_publish(&rec(99)),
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
