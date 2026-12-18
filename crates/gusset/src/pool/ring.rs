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

use super::sync::{fence, AtomicU32, AtomicU64, Ordering};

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
                words: std::array::from_fn(|_| AtomicU64::new(0)),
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

    /// The park handshake is a Dekker pair: never may the reader decide to
    /// park (it stored `waiting = 1`, then found the slot unpublished) while
    /// the publisher skips the wake token (it published, then found
    /// `waiting == 0`). The reader side is written as Go's `sync/atomic`
    /// behaves: sequentially consistent store and load. Small enough for
    /// Miri, whose weak-memory emulation is what can expose a missing fence:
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
            // Reader (Go's waitRing): announce, then re-check the ring.
            r.shared().waiting.store(1, Ordering::SeqCst);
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
    #[cfg_attr(miri, ignore)]
    fn concurrent_producers_lose_and_duplicate_nothing() {
        let r = Arc::new(Ring::new(8));
        let per = 20_000u64;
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

#[cfg(all(test, loom))]
mod loom_tests {
    use super::*;
    use loom::model::Builder;
    use loom::sync::atomic::AtomicUsize;
    use loom::sync::{Arc, Mutex};
    use loom::thread;

    fn rec(t: u64) -> [u8; 8] {
        t.to_ne_bytes()
    }

    fn multi_word_rec(t: u64) -> [u8; 24] {
        let mut buf = [0u8; 24];
        buf[..8].copy_from_slice(&t.to_ne_bytes());
        buf[8..16].copy_from_slice(&(!t).to_ne_bytes());
        buf[16..24].copy_from_slice(&(t.wrapping_mul(0x9E37_79B9_7F4A_7C15)).to_ne_bytes());
        buf
    }

    fn join_checked(h: thread::JoinHandle<()>) {
        if h.join().is_err() {
            panic!("loom worker thread panicked");
        }
    }

    fn bounded_builder(preemption_bound: usize) -> Builder {
        let mut b = Builder::new();
        b.preemption_bound = Some(preemption_bound);
        b
    }

    /// Multi-producer `Ring::try_publish` with concurrent consumer `pop_for_test`
    /// on a capacity-2 ring: every published multi-word record must be observed
    /// exactly once with no lost, duplicated, or torn words under weak-memory
    /// semantics.
    #[test]
    fn loom_multi_producer_publish_and_pop() {
        bounded_builder(2).check(|| {
            let r = Arc::new(Ring::new(2));
            let p1 = {
                let r = Arc::clone(&r);
                thread::spawn(move || {
                    while !r.try_publish(&multi_word_rec(1)) {
                        thread::yield_now();
                    }
                })
            };
            let p2 = {
                let r = Arc::clone(&r);
                thread::spawn(move || {
                    while !r.try_publish(&multi_word_rec(2)) {
                        thread::yield_now();
                    }
                })
            };

            let mut head = 0u64;
            let mut seen = Vec::new();
            while seen.len() < 2 {
                if let Some(w) = r.pop_for_test(&mut head) {
                    assert_eq!(w[1], !w[0], "torn word 1 in ring slot");
                    assert_eq!(
                        w[2],
                        w[0].wrapping_mul(0x9E37_79B9_7F4A_7C15),
                        "torn word 2 in ring slot"
                    );
                    seen.push(w[0]);
                } else {
                    thread::yield_now();
                }
            }
            join_checked(p1);
            join_checked(p2);
            seen.sort_unstable();
            assert_eq!(seen, vec![1, 2]);
        });
    }

    /// Full-ring overflow path (`Ring::try_publish` returning false -> pipe
    /// fallback + `Ring::note_overflow`): 2 producers publish 3 records total
    /// into a capacity-2 ring while 1 consumer drains both ring and pipe.
    /// Every record must be delivered once and `overflow` must match
    /// `overflow_seen`.
    #[test]
    fn loom_full_ring_overflow_and_note_overflow() {
        bounded_builder(2).check(|| {
            let r = Arc::new(Ring::new(2));
            let pipe = Arc::new(Mutex::new(Vec::<u64>::new()));

            let publish_or_overflow = |r: &Ring, pipe: &Mutex<Vec<u64>>, ticket: u64| {
                if !r.try_publish(&rec(ticket)) {
                    {
                        let mut guard = match pipe.lock() {
                            Ok(g) => g,
                            Err(e) => e.into_inner(),
                        };
                        guard.push(ticket);
                    }
                    r.note_overflow();
                }
            };

            let p1 = {
                let r = Arc::clone(&r);
                let pipe = Arc::clone(&pipe);
                thread::spawn(move || {
                    publish_or_overflow(&r, &pipe, 1);
                    publish_or_overflow(&r, &pipe, 2);
                })
            };
            let p2 = {
                let r = Arc::clone(&r);
                let pipe = Arc::clone(&pipe);
                thread::spawn(move || {
                    publish_or_overflow(&r, &pipe, 3);
                })
            };

            let mut head = 0u64;
            let mut seen = Vec::new();
            let mut overflow_seen = 0u64;
            while seen.len() < 3 {
                if let Some(w) = r.pop_for_test(&mut head) {
                    seen.push(w[0]);
                    continue;
                }
                let ov = r.shared().overflow.load(Ordering::SeqCst);
                if ov > overflow_seen {
                    let drained: Vec<u64> = {
                        let mut guard = match pipe.lock() {
                            Ok(g) => g,
                            Err(e) => e.into_inner(),
                        };
                        std::mem::take(&mut *guard)
                    };
                    if !drained.is_empty() {
                        overflow_seen += drained.len() as u64;
                        seen.extend(drained);
                        continue;
                    }
                }
                thread::yield_now();
            }

            join_checked(p1);
            join_checked(p2);
            seen.sort_unstable();
            assert_eq!(seen, vec![1, 2, 3]);
            assert_eq!(r.shared().overflow.load(Ordering::SeqCst), overflow_seen);
        });
    }

    /// Dekker handshake between `Ring::try_publish` + `Ring::take_waiter` and
    /// Go's `waitRing` (`ticket_reader.go:223-236`):
    /// - Reader: `waiting.swap(1, SeqCst)`, re-check `ringReady` (`slot.seq == 1`),
    ///   park if not ready, then `if waiting.swap(0, SeqCst) == 0 { tokens_owed += 1 }`.
    /// - Producer: `try_publish`, then `if take_waiter() { tokens_written += 1 }`.
    ///
    /// Proves across all C11/C++11 weak-memory interleavings that:
    /// 1. The reader never parks on an unpublished slot without a wake token.
    /// 2. `tokens_owed` matches the exact number of wake tokens written.
    #[test]
    fn loom_dekker_take_waiter_handshake() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let tokens_written = Arc::new(AtomicUsize::new(0));

            let producer = {
                let r = Arc::clone(&r);
                let tokens_written = Arc::clone(&tokens_written);
                thread::spawn(move || {
                    assert!(r.try_publish(&rec(7)));
                    if r.take_waiter() {
                        tokens_written.fetch_add(1, Ordering::SeqCst);
                    }
                })
            };

            // Go's waitRing (ticket_reader.go:226-235): Go's `sync/atomic`
            // provides a sequentially consistent StoreLoad barrier between
            // `atomic.SwapUint32(waiting, 1)` and `atomic.LoadUint64(slot.seq)`
            // (`SWPALW` + `LDAR` on ARM64, `XCHG` + `MOV` on x86). Loom 0.7
            // disables SC ordering on individual `Ordering::SeqCst` ops and
            // models SC barriers via `fence(Ordering::SeqCst)`, so we place
            // the explicit fence between the reader's swap and load.
            r.shared().waiting.swap(1, Ordering::AcqRel);
            fence(Ordering::SeqCst);
            let parks = r.slots[0].seq.load(Ordering::Acquire) != 1;
            let mut tokens_owed = 0usize;
            if !parks && r.shared().waiting.swap(0, Ordering::AcqRel) == 0 {
                tokens_owed += 1;
            }

            join_checked(producer);

            let written = tokens_written.load(Ordering::SeqCst);
            assert!(
                !parks || written > 0,
                "lost wake-up: reader parked on unpublished slot with 0 wake tokens"
            );
            if parks && r.shared().waiting.swap(0, Ordering::AcqRel) == 0 {
                tokens_owed += 1;
            }
            assert_eq!(
                tokens_owed, written,
                "wake token accounting mismatch: owed {tokens_owed}, written {written}"
            );
        });
    }

    /// Two concurrent producers racing with Go's `waitRing`: at most one wake
    /// token is emitted per park cycle, never zero if the reader parks, and
    /// `tokens_owed` equals the exact count of written wake tokens.
    #[test]
    fn loom_dekker_two_producers_take_waiter() {
        bounded_builder(3).check(|| {
            let r = Arc::new(Ring::new(2));
            let tokens_written = Arc::new(AtomicUsize::new(0));

            let spawn_producer = |ticket: u64| {
                let r = Arc::clone(&r);
                let tokens_written = Arc::clone(&tokens_written);
                thread::spawn(move || {
                    assert!(r.try_publish(&rec(ticket)));
                    if r.take_waiter() {
                        tokens_written.fetch_add(1, Ordering::SeqCst);
                    }
                })
            };

            let p1 = spawn_producer(1);
            let p2 = spawn_producer(2);

            r.shared().waiting.swap(1, Ordering::AcqRel);
            fence(Ordering::SeqCst);
            let parks = r.slots[0].seq.load(Ordering::Acquire) != 1;
            let mut tokens_owed = 0usize;
            if !parks && r.shared().waiting.swap(0, Ordering::AcqRel) == 0 {
                tokens_owed += 1;
            }

            join_checked(p1);
            join_checked(p2);

            let written = tokens_written.load(Ordering::SeqCst);
            assert!(
                written <= 1,
                "at most one wake token per park cycle, got {written}"
            );
            assert!(
                !parks || written == 1,
                "lost wake-up with 2 producers: reader parked with {written} wake tokens"
            );
            if parks && r.shared().waiting.swap(0, Ordering::AcqRel) == 0 {
                tokens_owed += 1;
            }
            assert_eq!(tokens_owed, written);
        });
    }

    /// Negative fault-conviction test: omitting `fence(Ordering::SeqCst)` in
    /// `take_waiter` breaks the Dekker pair under C11 weak-memory semantics and
    /// must deterministically fail with a lost wake-up witness.
    #[test]
    #[should_panic(expected = "lost wake-up")]
    fn loom_fault_conviction_missing_seqcst_fence_loses_wake() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let tokens_written = Arc::new(AtomicUsize::new(0));

            let producer = {
                let r = Arc::clone(&r);
                let tokens_written = Arc::clone(&tokens_written);
                thread::spawn(move || {
                    assert!(r.try_publish(&rec(7)));
                    // Deliberately omit `fence(Ordering::SeqCst)` from `take_waiter`.
                    let took = r.shared().waiting.load(Ordering::Relaxed) != 0
                        && r.shared().waiting.swap(0, Ordering::AcqRel) != 0;
                    if took {
                        tokens_written.fetch_add(1, Ordering::SeqCst);
                    }
                })
            };

            r.shared().waiting.swap(1, Ordering::AcqRel);
            fence(Ordering::SeqCst);
            let parks = r.slots[0].seq.load(Ordering::Acquire) != 1;

            join_checked(producer);

            assert!(
                !parks || tokens_written.load(Ordering::SeqCst) > 0,
                "lost wake-up: missing SeqCst fence allowed reader to park without a token"
            );
        });
    }

    /// Negative fault-conviction test: weakening `slot.seq` publication from
    /// `Release`/`Acquire` to `Relaxed` allows the consumer to observe the
    /// published sequence number without observing the payload word store,
    /// deterministically producing a torn record under `loom`.
    #[test]
    #[should_panic(expected = "torn payload")]
    fn loom_fault_conviction_relaxed_seq_breaks_payload_visibility() {
        loom::model(|| {
            let r = Arc::new(Ring::new(2));
            let producer = {
                let r = Arc::clone(&r);
                thread::spawn(move || {
                    r.slots[0].words[0].store(0xDEAD_BEEF_CAFE_BABE, Ordering::Relaxed);
                    // Broken: Relaxed store instead of Release.
                    r.slots[0].seq.store(1, Ordering::Relaxed);
                })
            };

            // Broken: Relaxed load instead of Acquire.
            if r.slots[0].seq.load(Ordering::Relaxed) == 1 {
                let payload = r.slots[0].words[0].load(Ordering::Relaxed);
                assert_eq!(
                    payload, 0xDEAD_BEEF_CAFE_BABE,
                    "torn payload: saw published seq=1 with stale word {payload:#x}"
                );
            }
            join_checked(producer);
        });
    }
}
