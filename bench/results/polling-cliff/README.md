# CPU Telemetry and Smoothing the Two-Caller Polling Cliff

These recordings measure the effect of:

1. Adding `getrusage(RUSAGE_SELF)` `cpu-ns/op` telemetry across `bench/` and
   `bench/seed/go`, plus `BenchmarkCrossoverConcurrency` (`1/2/4/8/GOMAXPROCS`)
   and `BenchmarkCoLocatedWakeup` (200 µs sleeper wakeup latency).
2. Replacing `quietProcs atomic.Bool` with `cachedProcs atomic.Int32` (refreshed
   every `gomaxprocsRefresh` = 10 ms) and replacing the binary `len(s.sem) > 1`
   polling cliff with a headroom-aware two-stage rule:
   - `maxQuietCallers(procs) = min(procs - 2, 2)` for `procs >= 3`, `0` for `procs <= 2`.
   - Quiet hot burst (`ticketReaderSpinHot = 15 µs`) followed by yielding every
     8th poll (`ticketReaderYieldStride = 8`) instead of yielding every single poll.
   - Shorter waiter spin cap (`waiterSpin = 25 µs`, down from `50 µs`) in `wait.go`.
   - Preserving `handOff` yield in `drain.go` whenever `deliver` readies a parked
     waiter (with `parkedWaiters` counted for `len(s.sem) <= maxQuietCallers(procs)`).

All `RECORD_VARIANTS` files compare `before` (base `main` polling logic with the
new benchmark harness) against `after` (this branch), interleaved round by round
via `bench/record.sh` on an idle 4-core Linux x86_64 host (Intel Xeon @ 2.30 GHz,
Go 1.27.0, Rust 1.100.1).

## Summary of Measurements

- **Regression gate (`suite-*.txt`, 10 interleaved rounds):**
  - `BenchmarkGussetCallNoop-4`: `~` (p=0.123, n=10)
  - `BenchmarkGussetCallParallel-4`: `~` (p=0.869, n=10)
  - `benchgate regress -threshold 10 -min-samples 10`: **PASS** (no regression beyond 10%).
  - Allocations: `1 B/op`, `1 allocs/op` unchanged.
- **Serial `cpu-ns/op` (`serial-crossover-*.txt`, GOMAXPROCS 2, 3, 4):**
  - `100000it` (~124 µs work) at `GOMAXPROCS=3`: wall-clock `-10.20%` (p=0.004), `cpu-ns/op` `-9.84%` (p=0.002).
  - `100000it` (~124 µs work) at `GOMAXPROCS=4`: wall-clock `-12.03%` (p=0.004), `cpu-ns/op` `-13.37%` (p=0.002).
  - `GOMAXPROCS=2`: unchanged (`~`, p=0.31–0.94), preserving the `GOMAXPROCS <= 2` invariant.
- **Two-caller polling cliff (`ab-concurrency-*.txt`, GOMAXPROCS=4):**
  - `conc2/100000it-4`: wall-clock `116.55 µs → 78.08 µs` (**`-33.00%`**, p=0.002), `cpu-ns/op` `287.9 µs → 225.0 µs` (**`-21.82%`**, p=0.002).
  - `conc4` and `conc8`: unchanged (`~`, p=0.13–1.00), preserving high-concurrency throughput.
- **Co-located 200 µs sleeper wakeup (`wakeup-*.txt`, GOMAXPROCS 2, 3, 4, 8):**
  - `Idle`: ~980 µs median late (Linux `epoll_wait(1)` floor).
  - `Serial-2`: `3.29 µs` median late (no starvation at `GOMAXPROCS=2`).
  - `Serial-3,4,8`: `245–287 µs → 93–122 µs` (**`-49%` to `-68%`**, p=0.002).
  - `TwoCallers-2,3,4,8`: `3–24 µs` median late (far below idle baseline).
- **Rust worker spin (`crates/gusset/src/pool/queue.rs`):**
  - Kept unchanged (`WORKER_SPIN_HOT = 5 µs`, `WORKER_SPIN = 50 µs`). With Go-side
    waiter spin capped and two-stage reader polling active, serial and 2-caller
    `cpu-ns/op` already drop by 13%–22% on ~124 µs jobs without adding condvar
    wake penalties on short calls.
- **R15 chart & table source (`concurrency-*.txt`):**
  - Clean two-arm recording (`CrossoverConcurrency/RawCgo` and
    `CrossoverConcurrency/Gusset` at 1, 2, 4, 8 callers) consumed by
    `tools/benchplot` to generate the concurrency & CPU-time table in
    `docs/choosing.md` and `docs/img/concurrency-cpu.svg`.
