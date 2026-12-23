//! Bounded lock-free MPMC work queue with spin-then-park workers.
//!
//! Replaces `Mutex<VecDeque<T>>` with a bounded Vyukov-style MPMC ring buffer
//! modeled on [`crate::pool::ring`], paired with atomic spinner/sleeper
//! counters and a condvar slow path used only when idle workers park or wake.
//!
//! In steady state, concurrent `push` and `pop` operations execute without
//! acquiring any mutex: producers claim slots via CAS on `tail`, consumers
//! claim slots via CAS on `head`, and each slot's sequence number publishes
//! availability with Release/Acquire ordering. The top bit of `tail` acts as
//! the `CLOSED` flag, making `push` vs `close` linearizable without locking.
#![allow(unsafe_code)]

use super::sync::{fence, lock_recover, thread, Arc, AtomicUsize, Condvar, Mutex, Ordering};
use std::cell::UnsafeCell;
use std::mem::MaybeUninit;
use std::time::Duration;
#[cfg(not(loom))]
use std::time::Instant;

#[inline]
fn spin_hint() {
    #[cfg(loom)]
    thread::yield_now();
    #[cfg(not(loom))]
    std::hint::spin_loop();
}

/// How long an idle worker polls before parking.
pub const WORKER_SPIN: Duration = Duration::from_micros(50);

/// The first part of [`WORKER_SPIN`], polled without yielding.
///
/// A request/response caller resubmits a few microseconds after its result
/// lands. `sched_yield` in that window let a spinning Go thread take the
/// worker's core, and the resubmitted unit then waited for the worker to be
/// scheduled back: the 9-20 us tail at p90 of a serial call on 4 vCPUs.
/// After this, polls yield as before, so a longer idle spin still gives up
/// its core to threads that have work.
pub const WORKER_SPIN_HOT: Duration = Duration::from_micros(5);

/// Top bit of `tail`: set by [`JobQueue::close`] to refuse all subsequent pushes
/// while preserving the exact final sequence position so workers drain every
/// unit accepted before close.
const CLOSED_BIT: usize = 1usize << (usize::BITS - 1);

/// Cache-line padded wrapper to prevent false sharing between hot atomics.
#[repr(align(64))]
struct CachePadded<T>(T);

/// One ring slot: sequence number plus uninitialized storage for `T`.
///
/// Aligned to 64 bytes so neighboring slots touched by different producers or
/// workers do not share a cache line. Not `#[repr(C)]` because this is an
/// internal Rust type, not part of the C ABI.
#[repr(align(64))]
struct QueueSlot<T> {
    seq: AtomicUsize,
    val: UnsafeCell<MaybeUninit<T>>,
}

/// Outcome of one non-blocking [`JobQueue::try_pop`] attempt.
enum TryPop<T> {
    /// Successfully dequeued an item.
    Item(T),
    /// Queue is currently empty (still open).
    Empty,
    /// Queue is closed, but a producer that won `tail` before close has not
    /// finished publishing its slot yet; consumer must retry, not return `None`.
    InFlight,
    /// Queue is closed and every accepted item has been drained.
    Closed,
}

/// The shared lock-free bounded MPMC queue. Workers hold an `Arc` and call [`JobQueue::pop`].
pub struct JobQueue<T> {
    slots: Box<[QueueSlot<T>]>,
    mask: usize,
    ring_cap: usize,
    cap: usize,
    /// Next position a producer claims; top bit [`CLOSED_BIT`] marks closed.
    tail: CachePadded<AtomicUsize>,
    /// Next position a consumer claims.
    head: CachePadded<AtomicUsize>,
    /// Number of published items currently in the ring (incremented before
    /// publishing `slot.seq`, decremented after `spinning` on fast take).
    queued: CachePadded<AtomicUsize>,
    /// Workers currently in their polling phase.
    spinning: CachePadded<AtomicUsize>,
    /// Workers currently parked (or about to park) in the condvar slow path.
    sleepers: CachePadded<AtomicUsize>,
    /// Guards only the condvar wait/notify handshake (never touched on the
    /// steady-state hot path when `sleepers == 0`).
    sleep_mu: Mutex<()>,
    ready: Condvar,
    /// Test-only: how long a polling taker pauses after releasing the slot
    /// with a unit in hand, and how many times it did. Widens the window
    /// between the take and the return so the wake decision in `push` can be
    /// checked deterministically.
    #[cfg(all(test, not(loom)))]
    pause_after_fast_take: Mutex<Option<Duration>>,
    #[cfg(all(test, not(loom)))]
    fast_take_pauses: AtomicUsize,
}

// SAFETY: `JobQueue<T>` transfers ownership of `T` from producers to consumers
// through atomic sequence-number handoffs (Release on write, Acquire on read).
// Only one thread owns a slot's `UnsafeCell<MaybeUninit<T>>` at any time.
unsafe impl<T: Send> Send for JobQueue<T> {}
unsafe impl<T: Send> Sync for JobQueue<T> {}

impl<T> Drop for JobQueue<T> {
    fn drop(&mut self) {
        // Exclusive &mut self: drain any remaining initialized slots so `T`
        // destructors run and Miri sees no leaked allocations.
        let mut pos = self.head.0.load(Ordering::Relaxed);
        let end = self.tail.0.load(Ordering::Relaxed) & !CLOSED_BIT;
        while pos != end {
            let slot = &mut self.slots[pos & self.mask];
            if slot.seq.load(Ordering::Relaxed) == pos.wrapping_add(1) {
                // SAFETY: `seq == pos + 1` guarantees this slot holds an
                // initialized `T` that was never consumed.
                unsafe {
                    slot.val.get_mut().assume_init_drop();
                }
            }
            pos = pos.wrapping_add(1);
        }
    }
}

/// Why a push was refused.
#[derive(Debug)]
pub enum PushError<T> {
    /// The queue holds `cap` units already.
    Full(T),
    /// The sending side is gone (handle closing).
    Closed(T),
}

impl<T> JobQueue<T> {
    /// A queue holding at most `cap` units, and its sending half.
    pub fn new(cap: usize) -> (QueueSender<T>, Arc<JobQueue<T>>) {
        let logical_cap = cap.max(1);
        // Vyukov ring requires power-of-two capacity >= 2 so `pos + ring_cap`
        // is distinct from `pos + 1`.
        let ring_cap = logical_cap.max(2).next_power_of_two();
        let slots: Box<[QueueSlot<T>]> = (0..ring_cap)
            .map(|i| QueueSlot {
                seq: AtomicUsize::new(i),
                val: UnsafeCell::new(MaybeUninit::uninit()),
            })
            .collect();
        let q = Arc::new(JobQueue {
            slots,
            mask: ring_cap - 1,
            ring_cap,
            cap: logical_cap,
            tail: CachePadded(AtomicUsize::new(0)),
            head: CachePadded(AtomicUsize::new(0)),
            queued: CachePadded(AtomicUsize::new(0)),
            spinning: CachePadded(AtomicUsize::new(0)),
            sleepers: CachePadded(AtomicUsize::new(0)),
            sleep_mu: Mutex::new(()),
            ready: Condvar::new(),
            #[cfg(all(test, not(loom)))]
            pause_after_fast_take: Mutex::new(None),
            #[cfg(all(test, not(loom)))]
            fast_take_pauses: AtomicUsize::new(0),
        });
        (QueueSender(Arc::clone(&q)), q)
    }

    fn push(&self, item: T) -> Result<(), PushError<T>> {
        let mut raw_tail = self.tail.0.load(Ordering::Acquire);
        loop {
            if (raw_tail & CLOSED_BIT) != 0 {
                return Err(PushError::Closed(item));
            }
            let pos = raw_tail;
            let slot = &self.slots[pos & self.mask];
            let seq = slot.seq.load(Ordering::Acquire);
            match seq.wrapping_sub(pos) as isize {
                0 => {
                    // When the requested logical capacity is smaller than the
                    // rounded power-of-two ring capacity (e.g. cap = 1 or 3),
                    // enforce the exact logical bound against `head`.
                    if self.cap < self.ring_cap {
                        let head = self.head.0.load(Ordering::Acquire);
                        if (pos.wrapping_sub(head) as isize) >= (self.cap as isize) {
                            return Err(PushError::Full(item));
                        }
                    }
                    match self.tail.0.compare_exchange_weak(
                        raw_tail,
                        pos.wrapping_add(1),
                        Ordering::AcqRel,
                        Ordering::Acquire,
                    ) {
                        Ok(_) => {
                            // SAFETY: Winning the CAS on `tail` grants
                            // exclusive write ownership of `slot.val` until we
                            // release-store `slot.seq = pos + 1`.
                            unsafe {
                                (*slot.val.get()).write(item);
                            }
                            // Increment `queued` before publishing `slot.seq`
                            // so `queued` can never underflow if a consumer
                            // pops immediately.
                            let q = self.queued.0.fetch_add(1, Ordering::Release) + 1;
                            slot.seq.store(pos.wrapping_add(1), Ordering::Release);
                            // Full Dekker fence pairing with the worker's
                            // `sleepers.fetch_add(1); fence(SeqCst)` before its
                            // final `try_pop()`, and with a fast-taking worker's
                            // `spinning.fetch_sub(1); fence(SeqCst)`.
                            fence(Ordering::SeqCst);
                            if self.sleepers.0.load(Ordering::Relaxed) > 0
                                && q > self.spinning.0.load(Ordering::Relaxed)
                            {
                                let _g = lock_recover(&self.sleep_mu);
                                self.ready.notify_one();
                            }
                            return Ok(());
                        }
                        Err(now) => raw_tail = now,
                    }
                }
                // Either the queue is genuinely full (`pos - head >= cap`),
                // another producer already advanced `tail`, or `tail` wrapped
                // around to a slot whose consumer already advanced `head` but
                // has not yet stored `slot.seq = pos`.
                d if d < 0 => {
                    let cur_tail = self.tail.0.load(Ordering::Acquire);
                    if cur_tail != raw_tail {
                        raw_tail = cur_tail;
                        continue;
                    }
                    let head = self.head.0.load(Ordering::Acquire);
                    if (pos.wrapping_sub(head) as isize) >= (self.cap as isize) {
                        return Err(PushError::Full(item));
                    }
                    spin_hint();
                    raw_tail = self.tail.0.load(Ordering::Acquire);
                }
                // Another producer claimed `pos`; catch up to current `tail`.
                _ => raw_tail = self.tail.0.load(Ordering::Acquire),
            }
        }
    }

    fn close(&self) {
        self.tail.0.fetch_or(CLOSED_BIT, Ordering::SeqCst);
        // Lock `sleep_mu` briefly so `notify_all` cannot land between a
        // worker's `try_pop()` check and its `ready.wait(g)`.
        let _g = lock_recover(&self.sleep_mu);
        self.ready.notify_all();
    }

    fn try_pop(&self) -> TryPop<T> {
        let mut pos = self.head.0.load(Ordering::Relaxed);
        loop {
            let slot = &self.slots[pos & self.mask];
            let seq = slot.seq.load(Ordering::Acquire);
            match seq.wrapping_sub(pos.wrapping_add(1)) as isize {
                0 => match self.head.0.compare_exchange_weak(
                    pos,
                    pos.wrapping_add(1),
                    Ordering::AcqRel,
                    Ordering::Relaxed,
                ) {
                    Ok(_) => {
                        // SAFETY: Winning the CAS on `head` grants exclusive
                        // read ownership of the initialized `slot.val` until we
                        // release-store `slot.seq = pos + ring_cap`.
                        let item = unsafe { (*slot.val.get()).assume_init_read() };
                        slot.seq
                            .store(pos.wrapping_add(self.ring_cap), Ordering::Release);
                        return TryPop::Item(item);
                    }
                    Err(now) => pos = now,
                },
                d if d < 0 => {
                    // Slot `pos` is not published yet. Check if closed.
                    let raw_tail = self.tail.0.load(Ordering::Acquire);
                    if (raw_tail & CLOSED_BIT) != 0 {
                        let end = raw_tail & !CLOSED_BIT;
                        if pos == end {
                            return TryPop::Closed;
                        }
                        // A producer claimed `pos` before close and is still
                        // writing `val`/`seq`.
                        return TryPop::InFlight;
                    }
                    return TryPop::Empty;
                }
                // Another consumer claimed `pos`; catch up.
                _ => pos = self.head.0.load(Ordering::Relaxed),
            }
        }
    }

    /// The next unit, or `None` once the queue is closed and drained.
    ///
    /// Units queued before close are still handed out, as a disconnected
    /// channel drains its buffer before reporting the disconnect.
    pub fn pop(&self) -> Option<T> {
        self.spinning.0.fetch_add(1, Ordering::SeqCst);
        #[cfg(not(loom))]
        let start = Instant::now();
        #[cfg(not(loom))]
        let mut hot = true;
        let mut polls = 0u32;
        loop {
            // Fast test-and-test-and-set: only touch `head` CAS when `queued`
            // is nonzero or the queue is closed.
            if self.queued.0.load(Ordering::Acquire) > 0 {
                match self.try_pop() {
                    TryPop::Item(item) => {
                        // Decrement `spinning` BEFORE `queued`. While `spinning`
                        // still counts us, `queued` still counts our item, so a
                        // concurrent push of a second item sees `q > spinning`
                        // and wakes a sleeper; after `spinning` drops, `q >= 1`
                        // also exceeds `spinning` if no other poller remains.
                        self.spinning.0.fetch_sub(1, Ordering::SeqCst);
                        self.queued.0.fetch_sub(1, Ordering::SeqCst);
                        #[cfg(all(test, not(loom)))]
                        self.pause_after_fast_take();
                        return Some(item);
                    }
                    TryPop::Closed => break,
                    TryPop::Empty | TryPop::InFlight => {}
                }
            } else if (self.tail.0.load(Ordering::Acquire) & CLOSED_BIT) != 0 {
                // Closed and (as far as the load shows) empty: confirm in the
                // slow path, which also drains any in-flight producer.
                break;
            }
            polls = polls.wrapping_add(1);
            #[cfg(loom)]
            {
                const LOOM_SPIN_POLLS: u32 = 1;
                if polls >= LOOM_SPIN_POLLS {
                    break;
                }
                thread::yield_now();
            }
            #[cfg(not(loom))]
            {
                if polls.is_multiple_of(32) {
                    let spent = start.elapsed();
                    if spent >= WORKER_SPIN {
                        break;
                    }
                    hot = spent < WORKER_SPIN_HOT;
                }
                // Past the hot window, yield rather than burn: under load, the
                // core this poll would occupy belongs to a worker with a unit to
                // run. Pure spinning cost ~6% on 1 ms parallel jobs on 4 vCPUs;
                // sched_yield returns at once when nothing else is runnable, so
                // an idle poll stays as fast as a spin.
                if !hot && polls.is_multiple_of(4) {
                    thread::yield_now();
                } else {
                    std::hint::spin_loop();
                }
            }
        }
        self.spinning.0.fetch_sub(1, Ordering::SeqCst);

        let mut g = lock_recover(&self.sleep_mu);
        loop {
            // Announce sleeping followed by a SeqCst fence before checking
            // the ring (formal C++11 Dekker fence-fence pair with `push`'s
            // `slot.seq.store(Release); fence(SeqCst); sleepers.load(Relaxed)`).
            self.sleepers.0.fetch_add(1, Ordering::Relaxed);
            fence(Ordering::SeqCst);
            match self.try_pop() {
                TryPop::Item(item) => {
                    self.sleepers.0.fetch_sub(1, Ordering::SeqCst);
                    self.queued.0.fetch_sub(1, Ordering::SeqCst);
                    return Some(item);
                }
                TryPop::Closed => {
                    self.sleepers.0.fetch_sub(1, Ordering::SeqCst);
                    return None;
                }
                TryPop::InFlight => {
                    self.sleepers.0.fetch_sub(1, Ordering::SeqCst);
                    drop(g);
                    spin_hint();
                    g = lock_recover(&self.sleep_mu);
                    continue;
                }
                TryPop::Empty => {}
            }
            g = self.ready.wait(g).unwrap_or_else(|e| e.into_inner());
            self.sleepers.0.fetch_sub(1, Ordering::SeqCst);
        }
    }
}

#[cfg(all(test, not(loom)))]
impl<T> JobQueue<T> {
    fn pause_after_fast_take(&self) {
        let pause = *lock_recover(&self.pause_after_fast_take);
        if let Some(d) = pause {
            self.fast_take_pauses.fetch_add(1, Ordering::SeqCst);
            std::thread::sleep(d);
        }
    }
}

/// The sending half. Closing it, or dropping it, closes the queue, like
/// dropping the last `SyncSender`: workers drain what is queued, then see
/// `None`, and every later `try_send` is refused as [`PushError::Closed`].
pub struct QueueSender<T>(Arc<JobQueue<T>>);

impl<T> QueueSender<T> {
    /// Queues `item` without blocking.
    pub fn try_send(&self, item: T) -> Result<(), PushError<T>> {
        self.0.push(item)
    }

    /// Closes the queue. Idempotent. `push` atomically checks `CLOSED_BIT` on
    /// `tail`, so a send either queued its unit before this or is refused.
    pub fn close(&self) {
        self.0.close();
    }
}

impl<T> Drop for QueueSender<T> {
    fn drop(&mut self) {
        self.0.close();
    }
}

#[cfg(all(test, not(loom)))]
mod tests {
    use super::*;

    #[test]
    fn fifo_bounded_and_drains_after_close() {
        let (tx, q) = JobQueue::new(2);
        assert!(tx.try_send(1).is_ok());
        assert!(tx.try_send(2).is_ok());
        assert!(matches!(tx.try_send(3), Err(PushError::Full(3))));
        assert_eq!(q.pop(), Some(1));
        drop(tx);
        assert_eq!(q.pop(), Some(2), "queued units survive close");
        assert_eq!(q.pop(), None);
    }

    #[test]
    fn non_power_of_two_and_single_slot_bounds_are_exact() {
        for cap in [1usize, 3, 5] {
            let (tx, q) = JobQueue::new(cap);
            for i in 0..cap {
                assert!(tx.try_send(i).is_ok(), "cap={cap} push {i}");
            }
            assert!(matches!(tx.try_send(999), Err(PushError::Full(999))));
            assert_eq!(q.pop(), Some(0));
            assert!(tx.try_send(cap).is_ok());
            assert!(matches!(tx.try_send(1000), Err(PushError::Full(1000))));
            drop(tx);
            let mut got = Vec::new();
            while let Some(v) = q.pop() {
                got.push(v);
            }
            let expected: Vec<usize> = (1..=cap).collect();
            assert_eq!(got, expected);
        }
    }

    #[test]
    fn drop_releases_unconsumed_items() {
        use std::sync::atomic::AtomicUsize;
        struct Tracked(Arc<AtomicUsize>);
        impl Drop for Tracked {
            fn drop(&mut self) {
                self.0.fetch_add(1, Ordering::SeqCst);
            }
        }
        let dropped = Arc::new(AtomicUsize::new(0));
        let (tx, q) = JobQueue::new(4);
        for _ in 0..3 {
            assert!(tx.try_send(Tracked(Arc::clone(&dropped))).is_ok());
        }
        assert!(q.pop().is_some());
        assert_eq!(dropped.load(Ordering::SeqCst), 1);
        drop(tx);
        drop(q);
        assert_eq!(dropped.load(Ordering::SeqCst), 3);
    }

    /// A unit pushed while the only polling worker is returning with the
    /// previous unit must wake a sleeping worker (I3, I4).
    #[test]
    fn push_during_a_fast_take_wakes_a_sleeping_worker() {
        use std::sync::mpsc;
        let pause = if cfg!(miri) {
            Duration::from_millis(1500)
        } else {
            Duration::from_millis(600)
        };
        let attempts = if cfg!(miri) { 20 } else { 200 };
        let recv_timeout = if cfg!(miri) {
            Duration::from_millis(750)
        } else {
            Duration::from_millis(300)
        };
        for attempt in 0..attempts {
            let (tx, q) = JobQueue::<u32>::new(8);
            // The sleeper: parks in the slow path and reports what it gets.
            let (got_tx, got_rx) = mpsc::channel();
            let sleeper = {
                let q = Arc::clone(&q);
                std::thread::spawn(move || {
                    while let Some(v) = q.pop() {
                        if got_tx.send(v).is_err() {
                            break;
                        }
                    }
                })
            };
            let start = Instant::now();
            while q.sleepers.0.load(Ordering::SeqCst) != 1 {
                assert!(
                    start.elapsed() < Duration::from_secs(10),
                    "sleeper never parked"
                );
                std::thread::yield_now();
            }
            *lock_recover(&q.pause_after_fast_take) = Some(pause);
            // A fresh poller, as a worker that has just finished a unit.
            let poller = {
                let q = Arc::clone(&q);
                std::thread::spawn(move || q.pop())
            };
            // Seen polling, or already parked (its 50 us window can pass
            // before this thread looks): then retry the arrangement.
            let polling = loop {
                if q.spinning.0.load(Ordering::SeqCst) == 1 {
                    break true;
                }
                if q.sleepers.0.load(Ordering::SeqCst) == 2 {
                    break false;
                }
                std::thread::yield_now();
            };
            if !polling {
                drop(tx);
                let _ = poller.join();
                let _ = sleeper.join();
                continue;
            }
            if tx.try_send(1).is_err() {
                panic!("push A refused");
            }
            // Wait for the poller to take A in its polling phase. If its
            // 50 us window ran out first it took A from the slow path (or the
            // sleeper did), and this arrangement proves nothing: retry.
            let start = Instant::now();
            let fast = loop {
                if q.fast_take_pauses.load(Ordering::SeqCst) == 1 {
                    break true;
                }
                if q.queued.0.load(Ordering::SeqCst) == 0
                    && q.fast_take_pauses.load(Ordering::SeqCst) == 0
                    && start.elapsed() > Duration::from_millis(50)
                {
                    break false;
                }
                std::thread::yield_now();
            };
            if !fast {
                drop(tx);
                let _ = poller.join();
                let _ = sleeper.join();
                continue;
            }
            // The poller holds A and is between its take and its return.
            if tx.try_send(2).is_err() {
                panic!("push B refused");
            }
            let woke = got_rx.recv_timeout(recv_timeout);
            drop(tx);
            let _ = poller.join();
            let _ = sleeper.join();
            assert_eq!(
                woke.ok(),
                Some(2),
                "attempt {attempt}: unit B stayed queued behind a poller that already \
                 held unit A while a worker slept"
            );
            return;
        }
        panic!("the poller never took a unit in its polling phase");
    }

    #[test]
    fn no_unit_is_lost_or_duplicated_across_sleepers_and_spinners() {
        let (tx, q) = JobQueue::new(1024);
        let total = if cfg!(miri) { 200u64 } else { 20_000u64 };
        let gap_every = if cfg!(miri) { 50u64 } else { 997u64 };
        let gap_sleep = if cfg!(miri) {
            Duration::from_micros(100)
        } else {
            Duration::from_micros(200)
        };
        let workers: Vec<_> = (0..4)
            .map(|_| {
                let q = Arc::clone(&q);
                std::thread::spawn(move || {
                    let mut got = Vec::new();
                    while let Some(v) = q.pop() {
                        got.push(v);
                    }
                    got
                })
            })
            .collect();
        for i in 0..total {
            let mut v = i;
            loop {
                match tx.try_send(v) {
                    Ok(()) => break,
                    Err(PushError::Full(back)) => {
                        v = back;
                        std::thread::yield_now();
                    }
                    Err(PushError::Closed(_)) => panic!("closed early"),
                }
            }
            // Bursts and gaps, so workers cross between polling and sleeping.
            if i % gap_every == 0 {
                std::thread::sleep(gap_sleep);
            }
        }
        drop(tx);
        let mut all: Vec<u64> = workers
            .into_iter()
            .flat_map(|w| match w.join() {
                Ok(v) => v,
                Err(_) => panic!("worker panicked"),
            })
            .collect();
        all.sort_unstable();
        assert_eq!(all.len() as u64, total);
        assert!(all.iter().copied().eq(0..total));
    }

    #[test]
    fn high_concurrency_mpmc_stress_and_close_race() {
        let rounds = if cfg!(miri) { 2 } else { 20 };
        let producers_n = if cfg!(miri) { 2u64 } else { 4u64 };
        let consumers_n = if cfg!(miri) { 2 } else { 4 };
        let per_producer = if cfg!(miri) { 50u64 } else { 5_000u64 };
        for round in 0..rounds {
            let (tx, q) = JobQueue::new(16);
            let tx = Arc::new(tx);
            let consumers: Vec<_> = (0..consumers_n)
                .map(|_| {
                    let q = Arc::clone(&q);
                    std::thread::spawn(move || {
                        let mut got = Vec::new();
                        while let Some(v) = q.pop() {
                            got.push(v);
                        }
                        got
                    })
                })
                .collect();
            let producers: Vec<_> = (0..producers_n)
                .map(|p| {
                    let tx = Arc::clone(&tx);
                    std::thread::spawn(move || {
                        let mut sent = Vec::new();
                        for i in 0..per_producer {
                            let val = p * per_producer + i;
                            let mut cur = val;
                            loop {
                                match tx.try_send(cur) {
                                    Ok(()) => {
                                        sent.push(val);
                                        break;
                                    }
                                    Err(PushError::Full(back)) => {
                                        cur = back;
                                        std::thread::yield_now();
                                    }
                                    Err(PushError::Closed(_)) => return sent,
                                }
                            }
                            if round % 2 == 1 && i == per_producer / 2 && p == 0 {
                                tx.close();
                            }
                        }
                        sent
                    })
                })
                .collect();
            let mut expected: Vec<u64> = producers
                .into_iter()
                .flat_map(|p| match p.join() {
                    Ok(v) => v,
                    Err(_) => panic!("producer panicked"),
                })
                .collect();
            tx.close();
            let mut got: Vec<u64> = consumers
                .into_iter()
                .flat_map(|c| match c.join() {
                    Ok(v) => v,
                    Err(_) => panic!("consumer panicked"),
                })
                .collect();
            expected.sort_unstable();
            got.sort_unstable();
            assert_eq!(
                got, expected,
                "round {round}: mismatch between accepted and drained items"
            );
        }
    }
}

#[cfg(all(test, loom))]
mod loom_tests {
    use super::*;

    /// Deterministic model check for the fast-take wake race: two workers each
    /// pop one unit while the producer pushes two units without closing the
    /// queue. If `spinning.fetch_sub(1, SeqCst)` is delayed past `drop(st)`,
    /// Loom explores the interleaving where one worker sleeps, the second
    /// fast-takes unit 1 and unlocks, and the push of unit 2 skips
    /// `notify_one()` — stranding unit 2 beside the sleeping worker and
    /// triggering a deterministic deadlock.
    #[test]
    fn push_during_fast_take_wakes_sleeping_worker() {
        loom::model(|| {
            let (tx, q) = JobQueue::<u32>::new(4);
            let w1 = {
                let q = Arc::clone(&q);
                loom::thread::spawn(move || q.pop())
            };
            let w2 = {
                let q = Arc::clone(&q);
                loom::thread::spawn(move || q.pop())
            };

            assert!(tx.try_send(1).is_ok());
            assert!(tx.try_send(2).is_ok());

            // Join both workers BEFORE closing `tx`: neither may remain parked
            // while a unit is queued.
            let v1 = match w1.join() {
                Ok(Some(v)) => v,
                Ok(None) => panic!("worker 1 observed closed queue before close"),
                Err(_) => panic!("worker 1 panicked"),
            };
            let v2 = match w2.join() {
                Ok(Some(v)) => v,
                Ok(None) => panic!("worker 2 observed closed queue before close"),
                Err(_) => panic!("worker 2 panicked"),
            };
            drop(tx);

            let mut got = [v1, v2];
            got.sort_unstable();
            assert_eq!(got, [1, 2]);
        });
    }

    /// Concurrent `push` and `pop` across spinning and sleeping workers with a
    /// bounded capacity (3 slots, 3 items) loses and duplicates nothing.
    #[test]
    fn concurrent_push_and_pop_across_workers() {
        loom::model(|| {
            let (tx, q) = JobQueue::<u32>::new(3);
            let workers: Vec<_> = (0..2)
                .map(|_| {
                    let q = Arc::clone(&q);
                    loom::thread::spawn(move || {
                        let mut got = Vec::new();
                        while let Some(v) = q.pop() {
                            got.push(v);
                        }
                        got
                    })
                })
                .collect();

            for i in 1..=3u32 {
                assert!(tx.try_send(i).is_ok());
            }
            drop(tx);

            let mut all = Vec::new();
            for w in workers {
                match w.join() {
                    Ok(mut v) => all.append(&mut v),
                    Err(_) => panic!("worker panicked"),
                }
            }
            all.sort_unstable();
            assert_eq!(all, vec![1, 2, 3]);
        });
    }

    /// Closing the queue concurrently with spinning and sleeping workers drains
    /// all already-queued units, rejects subsequent sends, and wakes every
    /// worker to exit.
    #[test]
    fn close_drains_queued_items_and_wakes_all_workers() {
        loom::model(|| {
            let (tx, q) = JobQueue::<u32>::new(2);
            let workers: Vec<_> = (0..2)
                .map(|_| {
                    let q = Arc::clone(&q);
                    loom::thread::spawn(move || {
                        let mut got = Vec::new();
                        while let Some(v) = q.pop() {
                            got.push(v);
                        }
                        got
                    })
                })
                .collect();

            assert!(tx.try_send(10).is_ok());
            assert!(tx.try_send(20).is_ok());
            tx.close();
            assert!(matches!(tx.try_send(30), Err(PushError::Closed(30))));

            let mut all = Vec::new();
            for w in workers {
                match w.join() {
                    Ok(mut v) => all.append(&mut v),
                    Err(_) => panic!("worker panicked"),
                }
            }
            all.sort_unstable();
            assert_eq!(all, vec![10, 20]);
        });
    }
}
