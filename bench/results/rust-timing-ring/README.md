# Per-Job Rust Timings & Observer Benchmarks

Recorded on `linux/amd64` (`Intel(R) Xeon(R) CPU @ 2.30GHz`, 4 vCPUs, 99.0%–99.5% idle, exclusive) via `bench/record.sh`.

## 1. Interleaved A/B: Uninstrumented Hot Path (`main` vs candidate)

10 alternating rounds (`base` vs `cand` flipped each round), `-benchtime=500ms`, raw data in `ab-uninstrumented.txt`:

```text
$ benchstat -col variant bench/results/rust-timing-ring/ab-uninstrumented.txt
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz
                     │     base     │                cand                 │
                     │    sec/op    │    sec/op     vs base               │
GussetCallNoop-4       3.491µ ± 24%   3.296µ ± 18%       ~ (p=0.105 n=10)
GussetCallParallel-4   2.746µ ±  5%   2.811µ ±  5%       ~ (p=0.448 n=10)
GussetSubmitWait-4     3.531µ ±  4%   3.561µ ±  9%       ~ (p=0.853 n=10)
geomean                3.234µ         3.207µ        -0.86%

                     │    base    │                cand                 │
                     │    B/op    │    B/op     vs base                 │
GussetCallNoop-4       1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetCallParallel-4   1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetSubmitWait-4     1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
geomean                1.000        1.000       +0.00%
¹ all samples are equal

                     │    base    │                cand                 │
                     │ allocs/op  │ allocs/op   vs base                 │
GussetCallNoop-4       1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetCallParallel-4   1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetSubmitWait-4     1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
geomean                1.000        1.000       +0.00%
¹ all samples are equal
```

All three uninstrumented benchmarks show no statistically significant regression (`~` at α=0.05) and identical allocation counts (`1 B/op`, `1 allocs/op`).

## 2. Opt-in `WithObserver` Overhead

10 samples per benchmark, `-benchtime=500ms`, raw data in `observer-overhead.txt`:

```text
$ benchstat bench/results/rust-timing-ring/observer-overhead.txt
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz
                             │ bench/results/rust-timing-ring/observer-overhead.txt │
                             │                        sec/op                        │
GussetCallNoop-4                                                       3.358µ ±  8%
GussetCallParallel-4                                                   2.764µ ±  3%
GussetCallNoopObserver-4                                               3.770µ ±  5%
GussetCallParallelObserver-4                                           3.097µ ± 77%
geomean                                                                3.226µ

                             │ bench/results/rust-timing-ring/observer-overhead.txt │
                             │                         B/op                         │
GussetCallNoop-4                                                         1.000 ± 0%
GussetCallParallel-4                                                     1.000 ± 0%
GussetCallNoopObserver-4                                                 1.000 ± 0%
GussetCallParallelObserver-4                                             1.000 ± 0%
geomean                                                                  1.000

                             │ bench/results/rust-timing-ring/observer-overhead.txt │
                             │                      allocs/op                       │
GussetCallNoop-4                                                         1.000 ± 0%
GussetCallParallel-4                                                     1.000 ± 0%
GussetCallNoopObserver-4                                                 1.000 ± 0%
GussetCallParallelObserver-4                                             1.000 ± 0%
geomean                                                                  1.000
```

Enabling `WithObserver` adds ~330–410 ns/op (+12%) on noop calls (Go `time.Now()`/`time.Since()`, `s.timings` side-map insert/pop, Rust `Instant::now()` post-dispatch, and two relaxed atomic ring stores/loads) with **0 extra heap allocations** (`1 B/op`, `1 allocs/op`).
