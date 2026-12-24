//! Bounded work queue with spin-then-park workers.
//!
//! Replaces `sync_channel` + `Mutex<Receiver>`. With a shared receiver, one
//! idle worker holds the receiver lock while blocked in `recv`, so the next
//! unit always goes to a thread asleep in the kernel. Waking it is a futex
//! wake, and on virtualized hosts a wake into an idle vCPU costs tens of
//! microseconds — measured at 41 µs of a 56 µs Rust-only round trip.
//!
//! Here nobody holds a lock while waiting. A worker that has just finished a
//! unit polls the queue for [`WORKER_SPIN`] before it sleeps, so a
//! request/response caller that submits again right away hands the unit to a
//! thread that is already running. `push` skips the wake-up syscall entirely
//! while any worker is polling. An idle pool polls once for that window and
//! then sleeps exactly as before, so it costs no CPU at rest.

use super::sync::{
    lock_recover, thread, Arc, AtomicBool, AtomicUsize, Condvar, Mutex, MutexGuard, Ordering,
    TryLockError,
};
use std::collections::VecDeque;
use std::time::Duration;
#[cfg(not(loom))]
use std::time::Instant;

/// Maximum number of independent sub-queue shards.
const MAX_SHARDS: usize = 16;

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

struct ShardState<T> {
    items: VecDeque<T>,
    closed: bool,
}

/// One bounded sub-queue shard, padded to its own cache line.
#[repr(align(64))]
struct Shard<T> {
    state: Mutex<ShardState<T>>,
    /// Number of items in this shard, readable without taking `state`.
    len: AtomicUsize,
}

impl<T> Shard<T> {
    fn new(initial_cap: usize) -> Self {
        Self {
            state: Mutex::new(ShardState {
                items: VecDeque::with_capacity(initial_cap),
                closed: false,
            }),
            len: AtomicUsize::new(0),
        }
    }

    fn try_lock_recover(&self) -> Option<MutexGuard<'_, ShardState<T>>> {
        match self.state.try_lock() {
            Ok(g) => Some(g),
            Err(TryLockError::Poisoned(e)) => Some(e.into_inner()),
            Err(TryLockError::WouldBlock) => None,
        }
    }
}

struct SleepState {
    sleepers: usize,
    closed: bool,
}

/// The shared sharded queue. Workers hold an `Arc` and call [`JobQueue::pop`].
pub struct JobQueue<T> {
    shards: Box<[Shard<T>]>,
    /// Shared sleep coordinator for parked workers. Lock order: always
    /// `sleep_mu` before any `shard.state` (never the reverse).
    sleep_mu: Mutex<SleepState>,
    ready: Condvar,
    cap: usize,
    /// Relaxed round-robin cursor for distributing pushes across shards.
    push_idx: AtomicUsize,
    /// Relaxed round-robin cursor for distributing pops across shards.
    pop_idx: AtomicUsize,
    /// Workers currently in their polling phase.
    spinning: AtomicUsize,
    /// Workers currently parked (or entering the park path) on `ready`.
    sleepers: AtomicUsize,
    /// Total items reserved/queued across all shards (enforces `cap`).
    queued: AtomicUsize,
    /// `closed`, readable without the lock, so an empty closed queue ends
    /// the poll at once instead of spinning out the window.
    closed: AtomicBool,
    /// Test-only: how long a polling taker pauses after releasing the lock
    /// with a unit in hand, and how many times it did. Widens the window
    /// between the take and the return so the wake decision in `push` can be
    /// checked deterministically.
    #[cfg(all(test, not(loom)))]
    pause_after_fast_take: Mutex<Option<Duration>>,
    #[cfg(all(test, not(loom)))]
    fast_take_pauses: AtomicUsize,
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
    /// A queue holding at most `cap` units across up to 16 shards, and its
    /// sending half.
    pub fn new(cap: usize) -> (QueueSender<T>, Arc<JobQueue<T>>) {
        let cap = cap.max(1);
        let num_shards = cap.clamp(1, MAX_SHARDS);
        let per_shard_cap = cap.div_ceil(num_shards);
        let shards: Vec<Shard<T>> = (0..num_shards).map(|_| Shard::new(per_shard_cap)).collect();
        let q = Arc::new(JobQueue {
            shards: shards.into_boxed_slice(),
            sleep_mu: Mutex::new(SleepState {
                sleepers: 0,
                closed: false,
            }),
            ready: Condvar::new(),
            cap,
            push_idx: AtomicUsize::new(0),
            pop_idx: AtomicUsize::new(0),
            spinning: AtomicUsize::new(0),
            sleepers: AtomicUsize::new(0),
            queued: AtomicUsize::new(0),
            closed: AtomicBool::new(false),
            #[cfg(all(test, not(loom)))]
            pause_after_fast_take: Mutex::new(None),
            #[cfg(all(test, not(loom)))]
            fast_take_pauses: AtomicUsize::new(0),
        });
        (QueueSender(Arc::clone(&q)), q)
    }

    fn push(&self, item: T) -> Result<(), PushError<T>> {
        if self.closed.load(Ordering::Acquire) {
            return Err(PushError::Closed(item));
        }

        // Reserve one slot against the global `cap` before locking a shard.
        let mut cur = self.queued.load(Ordering::Relaxed);
        loop {
            if cur >= self.cap {
                return Err(PushError::Full(item));
            }
            match self.queued.compare_exchange_weak(
                cur,
                cur + 1,
                Ordering::AcqRel,
                Ordering::Relaxed,
            ) {
                Ok(_) => break,
                Err(actual) => cur = actual,
            }
        }

        // Pick a shard via relaxed round-robin with non-blocking try_lock
        // probing before falling back to a blocking lock on the starting shard.
        let n = self.shards.len();
        let start = self.push_idx.fetch_add(1, Ordering::Relaxed) % n;
        let mut locked: Option<(usize, MutexGuard<'_, ShardState<T>>)> = None;
        for offset in 0..n {
            let idx = (start + offset) % n;
            let try_guard = self.shards[idx].try_lock_recover();
            if let Some(guard) = try_guard {
                locked = Some((idx, guard));
                break;
            }
        }
        let (idx, mut st) = match locked {
            Some(pair) => pair,
            None => (start, lock_recover(&self.shards[start].state)),
        };

        if st.closed {
            drop(st);
            self.queued.fetch_sub(1, Ordering::AcqRel);
            return Err(PushError::Closed(item));
        }
        st.items.push_back(item);
        // SeqCst store pairs with the sleeper's SeqCst store to `sleepers`
        // followed by its SeqCst scan of every `shard.len`.
        self.shards[idx].len.store(st.items.len(), Ordering::SeqCst);
        drop(st);

        // Wake a sleeper only when at least one worker is parked and queued
        // items exceed polling workers. Under active parallel load `sleepers`
        // is 0, so this skips `sleep_mu` and `notify_one` completely.
        if self.sleepers.load(Ordering::SeqCst) > 0 {
            let q = self.queued.load(Ordering::SeqCst);
            let sp = self.spinning.load(Ordering::SeqCst);
            if q > sp {
                let sleep = lock_recover(&self.sleep_mu);
                if sleep.sleepers > 0 {
                    self.ready.notify_one();
                }
            }
        }
        Ok(())
    }

    fn close(&self) {
        self.closed.store(true, Ordering::Release);
        for shard in &self.shards {
            lock_recover(&shard.state).closed = true;
        }
        {
            let mut sleep = lock_recover(&self.sleep_mu);
            sleep.closed = true;
            self.ready.notify_all();
        }
    }

    /// Probes shards once using relaxed round-robin and non-blocking `try_lock`
    /// before falling back to a blocking lock on a contended non-empty shard.
    ///
    /// When `decrement_spinning` is true (called from the polling loop),
    /// `self.spinning` is decremented before `self.queued` while the shard lock
    /// is still held, so a concurrent `push` never counts this worker as free
    /// to take a second unit while it is returning with the first.
    fn try_pop_once(&self, decrement_spinning: bool) -> Option<T> {
        if self.queued.load(Ordering::Acquire) == 0 {
            return None;
        }
        let n = self.shards.len();
        let start = self.pop_idx.fetch_add(1, Ordering::Relaxed) % n;
        let mut contended: Option<usize> = None;
        for offset in 0..n {
            let idx = (start + offset) % n;
            let shard = &self.shards[idx];
            if shard.len.load(Ordering::Acquire) == 0 {
                continue;
            }
            let try_guard = shard.try_lock_recover();
            match try_guard {
                Some(mut st) => {
                    let popped = st.items.pop_front();
                    if let Some(item) = popped {
                        shard.len.store(st.items.len(), Ordering::Release);
                        if decrement_spinning {
                            self.spinning.fetch_sub(1, Ordering::AcqRel);
                        }
                        self.queued.fetch_sub(1, Ordering::AcqRel);
                        return Some(item);
                    }
                }
                None => {
                    contended.get_or_insert(idx);
                }
            }
        }
        if let Some(idx) = contended {
            let shard = &self.shards[idx];
            if shard.len.load(Ordering::Acquire) > 0 {
                let mut st = lock_recover(&shard.state);
                let popped = st.items.pop_front();
                if let Some(item) = popped {
                    shard.len.store(st.items.len(), Ordering::Release);
                    if decrement_spinning {
                        self.spinning.fetch_sub(1, Ordering::AcqRel);
                    }
                    self.queued.fetch_sub(1, Ordering::AcqRel);
                    return Some(item);
                }
            }
        }
        None
    }

    /// Scans all shards with `SeqCst` length reads after a worker has published
    /// itself in `sleepers` (Dekker pair with `push`).
    fn pop_any_for_sleeper(&self) -> Option<T> {
        let n = self.shards.len();
        let start = self.pop_idx.fetch_add(1, Ordering::Relaxed) % n;
        for offset in 0..n {
            let idx = (start + offset) % n;
            let shard = &self.shards[idx];
            if shard.len.load(Ordering::SeqCst) > 0 {
                let mut st = lock_recover(&shard.state);
                let popped = st.items.pop_front();
                if let Some(item) = popped {
                    shard.len.store(st.items.len(), Ordering::Release);
                    self.queued.fetch_sub(1, Ordering::AcqRel);
                    return Some(item);
                }
            }
        }
        None
    }

    /// Final blocking scan of every shard used when draining a closed queue.
    fn pop_any_blocking(&self) -> Option<T> {
        for shard in &self.shards {
            let mut st = lock_recover(&shard.state);
            let popped = st.items.pop_front();
            if let Some(item) = popped {
                shard.len.store(st.items.len(), Ordering::Release);
                self.queued.fetch_sub(1, Ordering::AcqRel);
                return Some(item);
            }
        }
        None
    }

    /// The next unit, or `None` once the queue is closed and drained.
    ///
    /// Units queued before close are still handed out, as a disconnected
    /// channel drains its buffer before reporting the disconnect.
    pub fn pop(&self) -> Option<T> {
        // Immediate fast path: grab an already-queued item without touching
        // `spinning`, `Instant::now`, or any `SeqCst` atomic.
        if let Some(item) = self.try_pop_once(false) {
            return Some(item);
        }

        if !self.closed.load(Ordering::Acquire) {
            self.spinning.fetch_add(1, Ordering::Relaxed);
            #[cfg(not(loom))]
            let start = Instant::now();
            #[cfg(not(loom))]
            let mut hot = true;
            let mut polls = 0u32;
            loop {
                if self.queued.load(Ordering::Acquire) > 0 {
                    if let Some(item) = self.try_pop_once(true) {
                        #[cfg(all(test, not(loom)))]
                        self.pause_after_fast_take();
                        return Some(item);
                    }
                } else if self.closed.load(Ordering::Acquire) {
                    // Closed and (as far as the load shows) empty: confirm
                    // under the sleep/drain path below.
                    break;
                }
                polls = polls.wrapping_add(1);
                #[cfg(loom)]
                {
                    const LOOM_SPIN_POLLS: u32 = 2;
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
            // SeqCst only when exiting the spin window to enter the sleep path.
            self.spinning.fetch_sub(1, Ordering::SeqCst);
        }

        let mut sleep = lock_recover(&self.sleep_mu);
        loop {
            sleep.sleepers += 1;
            self.sleepers.store(sleep.sleepers, Ordering::SeqCst);

            if let Some(item) = self.pop_any_for_sleeper() {
                sleep.sleepers -= 1;
                self.sleepers.store(sleep.sleepers, Ordering::SeqCst);
                return Some(item);
            }
            if sleep.closed {
                if let Some(item) = self.pop_any_blocking() {
                    sleep.sleepers -= 1;
                    self.sleepers.store(sleep.sleepers, Ordering::SeqCst);
                    return Some(item);
                }
                sleep.sleepers -= 1;
                self.sleepers.store(sleep.sleepers, Ordering::SeqCst);
                return None;
            }
            sleep = self.ready.wait(sleep).unwrap_or_else(|e| e.into_inner());
            sleep.sleepers -= 1;
            self.sleepers.store(sleep.sleepers, Ordering::SeqCst);

            drop(sleep);
            if let Some(item) = self.try_pop_once(false) {
                return Some(item);
            }
            sleep = lock_recover(&self.sleep_mu);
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

    /// Closes the queue. Idempotent. `push` reads `closed` under the state
    /// lock, so a send either queued its unit before this or is refused.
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

    /// A unit pushed while the only polling worker is returning with the
    /// previous unit must wake a sleeping worker (I3, I4).
    ///
    /// `push` wakes a sleeper only for units the polling workers cannot take,
    /// judged by `spinning`, which it reads under the state lock. A poller
    /// that had already taken its unit and released the lock was still
    /// counted until it decremented `spinning` afterwards. A push in that gap
    /// saw one queued unit and one "spinner", skipped the wake, and the unit
    /// then waited for the spinner's whole job (or for the next push) while
    /// another worker slept. With a pool of two and two concurrent calls, the
    /// second call ran after the first instead of beside it, and a deadline
    /// shorter than the first job expired with a worker idle.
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
            while lock_recover(&q.sleep_mu).sleepers != 1 {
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
                if q.spinning.load(Ordering::SeqCst) == 1 {
                    break true;
                }
                if lock_recover(&q.sleep_mu).sleepers == 2 {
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
                if q.queued.load(Ordering::SeqCst) == 0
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
            // The poller holds A and is between its unlock and its return.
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
