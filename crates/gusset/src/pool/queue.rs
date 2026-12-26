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

use super::sync::{Arc, AtomicBool, AtomicUsize, Condvar, Mutex, Ordering, lock_recover, thread};
use std::collections::VecDeque;
use std::time::Duration;
#[cfg(not(loom))]
use std::time::Instant;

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

struct State<T> {
    items: VecDeque<T>,
    closed: bool,
    sleepers: usize,
}

/// The shared queue. Workers hold an `Arc` and call [`JobQueue::pop`].
pub struct JobQueue<T> {
    state: Mutex<State<T>>,
    ready: Condvar,
    cap: usize,
    /// Workers currently in their polling phase.
    spinning: AtomicUsize,
    /// `items.len()`, readable without the lock.
    ///
    /// Pollers read this and take the lock only when it is nonzero
    /// (test-and-test-and-set). Polling with `try_lock` was a CAS each time,
    /// which pulls the mutex's cache line exclusive on every poll: the
    /// submitter's `lock` then fought a spinning worker for that line, and a
    /// Rust-only submit cost ~750 ns for ~600 instructions. A load keeps the
    /// line shared until a push actually writes it.
    queued: AtomicUsize,
    /// `closed`, readable without the lock, so an empty closed queue ends
    /// the poll at once instead of spinning out the window.
    closed: AtomicBool,
    /// Per-queue worker spin budget before parking on the condvar.
    /// Zero skips the polling loop completely and parks immediately.
    worker_spin: Duration,
    /// Per-queue non-yielding hot spin prefix within `worker_spin`.
    #[cfg_attr(loom, allow(dead_code))]
    worker_spin_hot: Duration,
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
    /// A queue holding at most `cap` units, and its sending half, using the
    /// default [`WORKER_SPIN`] and [`WORKER_SPIN_HOT`] polling budgets.
    pub fn new(cap: usize) -> (QueueSender<T>, Arc<JobQueue<T>>) {
        Self::with_spin(cap, WORKER_SPIN, WORKER_SPIN_HOT)
    }

    /// A queue holding at most `cap` units with explicit worker spin budgets.
    ///
    /// Passing `Duration::ZERO` for `worker_spin` disables the polling loop
    /// in [`JobQueue::pop`] so idle workers park on the condvar immediately.
    pub fn with_spin(
        cap: usize,
        worker_spin: Duration,
        worker_spin_hot: Duration,
    ) -> (QueueSender<T>, Arc<JobQueue<T>>) {
        let q = Arc::new(JobQueue {
            state: Mutex::new(State {
                items: VecDeque::with_capacity(cap),
                closed: false,
                sleepers: 0,
            }),
            ready: Condvar::new(),
            cap: cap.max(1),
            spinning: AtomicUsize::new(0),
            queued: AtomicUsize::new(0),
            closed: AtomicBool::new(false),
            worker_spin,
            worker_spin_hot: worker_spin_hot.min(worker_spin),
            #[cfg(all(test, not(loom)))]
            pause_after_fast_take: Mutex::new(None),
            #[cfg(all(test, not(loom)))]
            fast_take_pauses: AtomicUsize::new(0),
        });
        (QueueSender(Arc::clone(&q)), q)
    }

    fn push(&self, item: T) -> Result<(), PushError<T>> {
        let wake = {
            let mut st = lock_recover(&self.state);
            if st.closed {
                return Err(PushError::Closed(item));
            }
            if st.items.len() >= self.cap {
                return Err(PushError::Full(item));
            }
            st.items.push_back(item);
            self.queued.store(st.items.len(), Ordering::Release);
            // Wake a sleeper only for units the polling workers cannot take
            // right away: waking one for a unit a poller is about to grab
            // costs a syscall and a wake that finds nothing, while skipping
            // it for a second unit would serialize it behind the first. SeqCst
            // pairs with the decrement in `pop`: a worker that stopped polling
            // before this read re-checks the queue under the lock before it
            // sleeps, so no unit is stranded.
            st.sleepers > 0 && st.items.len() > self.spinning.load(Ordering::SeqCst)
        };
        if wake {
            self.ready.notify_one();
        }
        Ok(())
    }

    fn close(&self) {
        lock_recover(&self.state).closed = true;
        self.closed.store(true, Ordering::Release);
        self.ready.notify_all();
    }

    /// The next unit, or `None` once the queue is closed and drained.
    ///
    /// Units queued before close are still handed out, as a disconnected
    /// channel drains its buffer before reporting the disconnect.
    pub fn pop(&self) -> Option<T> {
        if !self.worker_spin.is_zero() {
            self.spinning.fetch_add(1, Ordering::SeqCst);
            #[cfg(not(loom))]
            let start = Instant::now();
            #[cfg(not(loom))]
            let mut hot = !self.worker_spin_hot.is_zero();
            let mut polls = 0u32;
            loop {
                // Test, then test-and-set: the lock is touched only when a load
                // says there is something to take (see `queued`). try_lock, since
                // another worker taking a unit right now is fine: poll again
                // rather than queue behind it.
                if self.queued.load(Ordering::Acquire) > 0 {
                    let lock_res = self.state.try_lock();
                    if let Ok(mut st) = lock_res {
                        let popped = st.items.pop_front();
                        if let Some(item) = popped {
                            self.queued.store(st.items.len(), Ordering::Release);
                            // Stop counting as a poller before unlocking. `push`
                            // reads `spinning` under this lock to decide whether a
                            // sleeper must be woken; decremented after the unlock,
                            // a push in between counted this worker as free to take
                            // the new unit, skipped the wake, and the unit waited
                            // out this worker's whole job beside an idle sleeper.
                            self.spinning.fetch_sub(1, Ordering::SeqCst);
                            drop(st);
                            #[cfg(all(test, not(loom)))]
                            self.pause_after_fast_take();
                            return Some(item);
                        }
                    }
                } else if self.closed.load(Ordering::Acquire) {
                    // Closed and (as far as the load shows) empty: confirm under
                    // the lock below, which also hands out a unit raced in.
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
                        if spent >= self.worker_spin {
                            break;
                        }
                        hot = spent < self.worker_spin_hot;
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
            self.spinning.fetch_sub(1, Ordering::SeqCst);
        }

        let mut st = lock_recover(&self.state);
        loop {
            if let Some(item) = st.items.pop_front() {
                self.queued.store(st.items.len(), Ordering::Release);
                return Some(item);
            }
            if st.closed {
                return None;
            }
            st.sleepers += 1;
            st = self.ready.wait(st).unwrap_or_else(|e| e.into_inner());
            st.sleepers -= 1;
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
            while lock_recover(&q.state).sleepers != 1 {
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
                if lock_recover(&q.state).sleepers == 2 {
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

    #[test]
    fn zero_spin_queue_parks_directly_and_wakes_without_loss() {
        let (tx, q) = JobQueue::with_spin(64, Duration::ZERO, Duration::ZERO);
        let total = if cfg!(miri) { 200u64 } else { 5_000u64 };
        let gap_every = if cfg!(miri) { 50u64 } else { 500u64 };
        let workers: Vec<_> = (0..4)
            .map(|_| {
                let q = Arc::clone(&q);
                std::thread::spawn(move || {
                    let mut got = Vec::new();
                    while let Some(v) = q.pop() {
                        assert_eq!(
                            q.spinning.load(Ordering::SeqCst),
                            0,
                            "zero-spin queue must never enter polling loop"
                        );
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
            if i % gap_every == 0 {
                std::thread::sleep(Duration::from_micros(100));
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
