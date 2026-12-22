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

use std::sync::atomic::{fence, AtomicU32, AtomicU64, Ordering};

use super::INLINE_RECORD_MAX;

/// Bytes per slot: the sequence word and up to [`INLINE_RECORD_MAX`] bytes
/// of record, padded to two cache lines so neighbouring slots written by
/// different workers never share a line.
pub const RING_SLOT_BYTES: usize = 128;

/// Record words per slot (the record format of the pipe protocol).
const RECORD_WORDS: usize = INLINE_RECORD_MAX / 8;

/// One slot. `words` holds a completion record exactly as the pipe protocol
/// would carry it: `[ticket | INLINE_RECORD_FLAG][len][data padded to 8]`, or a
/// bare ticket in word 0. `queue_delay_ns` and `exec_duration_ns` sit in the
/// tail of the 128-byte cache-line-padded slot and are populated when
/// `GUSSET_FLAG_TIMING` is set on the submission (zero otherwise).
#[repr(C, align(128))]
pub struct Slot {
    seq: AtomicU64,
    words: [AtomicU64; RECORD_WORDS],
    queue_delay_ns: AtomicU64,
    exec_duration_ns: AtomicU64,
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
                words: std::array::from_fn(|_| AtomicU64::new(0)),
                queue_delay_ns: AtomicU64::new(0),
                exec_duration_ns: AtomicU64::new(0),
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
    /// 8) with zero timing fields, or returns false when the ring is full.
    pub fn try_publish(&self, record: &[u8]) -> bool {
        self.try_publish_timed(record, 0, 0)
    }

    /// Publishes `record` (at most `INLINE_RECORD_MAX` bytes, a multiple of
    /// 8) along with per-job Rust timings in nanoseconds, or returns false
    /// when the ring is full.
    pub fn try_publish_timed(
        &self,
        record: &[u8],
        queue_delay_ns: u64,
        exec_duration_ns: u64,
    ) -> bool {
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
                        slot.queue_delay_ns.store(queue_delay_ns, Ordering::Relaxed);
                        slot.exec_duration_ns
                            .store(exec_duration_ns, Ordering::Relaxed);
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
    /// The reader stores `waiting = 1` and then re-checks the ring; this side
    /// stores a slot's sequence and then loads `waiting`. The full fence makes
    /// that a Dekker pair: at least one side sees the other's store, so a
    /// completion is never left in the ring behind a parked reader.
    pub fn take_waiter(&self) -> bool {
        fence(Ordering::SeqCst);
        self.shared.waiting.load(Ordering::Relaxed) != 0
            && self.shared.waiting.swap(0, Ordering::AcqRel) != 0
    }

    /// Records that one completion went through the pipe instead.
    pub fn note_overflow(&self) {
        self.shared.overflow.fetch_add(1, Ordering::SeqCst);
    }

    /// Test helper: takes the next completion as the reader would, returning
    /// its record words and `(queue_delay_ns, exec_duration_ns)`.
    #[cfg(test)]
    pub fn pop_timed_for_test(&self, head: &mut u64) -> Option<([u64; RECORD_WORDS], u64, u64)> {
        let slot = &self.slots[(*head & self.mask) as usize];
        if slot.seq.load(Ordering::Acquire) != head.wrapping_add(1) {
            return None;
        }
        let words = std::array::from_fn(|i| slot.words[i].load(Ordering::Relaxed));
        let q = slot.queue_delay_ns.load(Ordering::Relaxed);
        let e = slot.exec_duration_ns.load(Ordering::Relaxed);
        slot.seq
            .store(head.wrapping_add(self.mask + 1), Ordering::Release);
        *head = head.wrapping_add(1);
        Some((words, q, e))
    }

    /// Test helper: takes the next completion as the reader would, returning
    /// its record words.
    #[cfg(test)]
    pub fn pop_for_test(&self, head: &mut u64) -> Option<[u64; RECORD_WORDS]> {
        self.pop_timed_for_test(head).map(|(w, _, _)| w)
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
/// Offset of `queue_delay_ns` inside a slot.
pub const RING_SLOT_OFF_QUEUE_NS: usize = std::mem::offset_of!(Slot, queue_delay_ns);
/// Offset of `exec_duration_ns` inside a slot.
pub const RING_SLOT_OFF_EXEC_NS: usize = std::mem::offset_of!(Slot, exec_duration_ns);

const _: () = assert!(std::mem::size_of::<Slot>() == RING_SLOT_BYTES);
const _: () = assert!(RING_SLOT_OFF_RECORD == 8);
const _: () = assert!(RING_SLOT_OFF_QUEUE_NS == 72);
const _: () = assert!(RING_SLOT_OFF_EXEC_NS == 80);

#[cfg(test)]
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

    #[test]
    fn slot_size_stays_128_bytes_with_timing_offsets() {
        assert_eq!(std::mem::size_of::<Slot>(), 128);
        assert_eq!(std::mem::align_of::<Slot>(), 128);
        assert_eq!(RING_SLOT_OFF_RECORD, 8);
        assert_eq!(RING_SLOT_OFF_QUEUE_NS, 72);
        assert_eq!(RING_SLOT_OFF_EXEC_NS, 80);
    }

    #[test]
    fn timed_publish_delivers_timings_before_seq_release() {
        let r = Arc::new(Ring::new(4));
        let producer = {
            let r = Arc::clone(&r);
            std::thread::spawn(move || {
                for i in 1..=200u64 {
                    let q = i * 1_000;
                    let e = i * 10_000 + 7;
                    while !r.try_publish_timed(&rec(i), q, e) {
                        std::hint::spin_loop();
                    }
                }
            })
        };
        let mut head = 0u64;
        for i in 1..=200u64 {
            let (words, q, e) = loop {
                if let Some(item) = r.pop_timed_for_test(&mut head) {
                    break item;
                }
                std::hint::spin_loop();
            };
            assert_eq!(words[0], i);
            assert_eq!(q, i * 1_000, "queue_delay_ns mismatch for ticket {i}");
            assert_eq!(
                e,
                i * 10_000 + 7,
                "exec_duration_ns mismatch for ticket {i}"
            );
        }
        if producer.join().is_err() {
            panic!("producer panicked");
        }
        // Subsequent untimed publish resets timing words to zero on slot reuse.
        assert!(r.try_publish(&rec(999)));
        let (words, q, e) = match r.pop_timed_for_test(&mut head) {
            Some(item) => item,
            None => panic!("expected untimed record"),
        };
        assert_eq!(words[0], 999);
        assert_eq!(q, 0);
        assert_eq!(e, 0);
    }
}
