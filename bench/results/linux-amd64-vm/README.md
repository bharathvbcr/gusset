# linux/amd64 VM: before and after, on one host

Every file here was recorded on the same machine by `bench/record.sh`: a lock,
one process per arm, CPU idle checked before and after (≥ 93% idle throughout),
and a provenance header in each file. "Before" is the original main (`9d25f87`),
built in a separate worktree. "After" is this branch at `dc9f8ad`. The same
`bench/bench_test.go` was used for both, with the `BufferLarge` input fix
(`a97e216`) applied to "before" as well, so those two rows measure the same work.

Host: 4 vCPU Intel Xeon @ 2.80 GHz (AVX-512), Linux 6.18 guest, Go 1.27.1, Rust
1.98.1 (release profile, fat LTO).

This directory sits below `bench/results/`, so `tools/benchdoc` and
`tools/benchplot` do not read it. The README's generated table and charts still
describe the darwin-arm64 host, and those numbers predate the
spin-then-park completion path below.

## Why the "before" numbers are so slow here

A no-op call cost 90 µs on this VM, against 13 µs on the darwin host. A pure-Go
pipe round trip on the same VM costs 4.5 µs. The difference is thread wake-ups.
Each call slept twice, once in a Rust worker's `recv` and once in the Go
reader's netpoll, and on a virtualized host waking a thread whose vCPU went
idle costs tens of microseconds. The fix polls briefly before parking, on both
sides (`pool::queue`, and the drain reader in `handle.go`). An idle handle polls
once and then sleeps, so it costs no CPU at rest.

## Gusset's own suite (`main-*.txt`, benchstat, n=8)

| Benchmark | before | after | Δ |
| --- | ---: | ---: | ---: |
| Call no-op | 90.3 µs | 10.6 µs | −88% |
| Call parallel | 24.5 µs | 5.9 µs | −76% |
| Submit & Wait | 88.7 µs | 10.7 µs | −88% |
| 64 KiB buffer, copy | 116.5 µs | 44.9 µs | −61% |
| 64 KiB buffer, zero-copy | 89.3 µs | 16.6 µs | −81% |
| Channel hop (pure Go floor) | 56.4 ns | 56.8 ns | ~ |

Allocations are unchanged: 2/op on `Call` and `Submit`. `B/op` is within 2 bytes,
except zero-copy at +25 B/op, which is the `*Buffer`'s `owner` and budget fields
(the owner closes a GC use-after-free).

## Later rounds: instruction counts and inline completions

Both were measured after the tables above, in a later container. Its CPU
reports 2.10 GHz rather than 2.80 GHz, so it may not be the same host. Compare
rows within one table, not across tables.

`a4e8f0b` cut instructions on the Rust submit and complete path, found with
callgrind on `crates/gusset/examples/rt_latency.rs`: 78.3M → 56.3M
instructions for 20k round trips. Because `a4e8f0b` ran on the 2.10 GHz
container rather than the 2.80 GHz host above, its wall-clock timings are
compared only within the same-host inline-record table below, not against
`main-after.txt`.

Inline completion records then carry results of up to 48 bytes inside the
pipe record, which removes two cgo calls and a Rust buffer per small call.
`inline-before-a4e8f0b.txt` and `inline-after.txt` hold the two arms,
interleaved four times (n=8 each). They were run by hand with `go test -bench`,
not through `bench/record.sh`, so they carry no provenance header.

| Benchmark | a4e8f0b | inline records | Δ |
| --- | ---: | ---: | ---: |
| Call no-op | 7.76 µs | 7.67 µs | ~ (p=0.80) |
| Call parallel | 3.97 µs | 3.24 µs | −18.5% |
| Submit & Wait | 8.11 µs | 7.53 µs | ~ (p=0.07) |

The serial rows are bound by thread wake-ups, which this does not change.
Allocations stay at 2/op.

## Shared-memory completion ring (`ring-*.txt`)

Measured in the same later container as the inline-record round. "Before"
is `907ecb1`, built in its own worktree, and "after" is the ring with the
adaptive reader spin. The arms alternated four times. The crossover names
carry each run's measured job time, which is stripped so the rows pair
(`sed -E 's/(it)-[0-9]+us/\1/'`).

Timing each phase of a serial call showed where the time went. The Rust
work was about 1.6 µs in all: 1 µs submit, 0.2 µs pickup, 0.4 µs run. Most
of the rest was the completion's trip back. That trip was a `write` by the
worker, a `read` by the drain reader, and about two `read`s per call that
returned `EAGAIN` while the reader polled. It is now a slot in a ring the
reader polls with atomic loads. The pipe only wakes a reader that has parked.

Gusset's suite (n=8):

| Benchmark | 907ecb1 | ring | Δ |
| --- | ---: | ---: | ---: |
| Call no-op | 7.46 µs | 3.73 µs | −50% |
| Call parallel | 3.18 µs | 2.44 µs | −23% |
| Submit & Wait | 7.45 µs | 3.73 µs | −50% |
| 64 KiB buffer, copy | 33.7 µs | 34.1 µs | ~ (p=0.96) |
| 64 KiB buffer, zero-copy | 12.4 µs | 11.3 µs | −9% |

Same work as raw cgo, Gusset arm only (n=4):

| Sweep | Work | 907ecb1 | ring | Δ |
| --- | --- | ---: | ---: | ---: |
| serial | no-op | 7.97 µs | 3.50 µs | −56% |
| serial | 1 µs | 8.92 µs | 5.42 µs | −39% |
| serial | 10 µs | 19.1 µs | 16.7 µs | −12% |
| serial | 100 µs | 124 µs | 121 µs | ~ |
| serial | 1 ms | 1.23 ms | 1.24 ms | ~ |
| parallel | no-op | 3.00 µs | 2.40 µs | −20% |
| parallel | 1 µs | 3.38 µs | 2.43 µs | −28% |
| parallel | 10 µs | 5.74 µs | 4.71 µs | −18% |
| parallel | 100 µs | 49.8 µs | 44.8 µs | −10% |
| parallel | 1 ms | 323 µs | 316 µs | −2% |

Allocations are unchanged. The zero-copy row prints 4 or 5 allocs/op
because testing rounds down. Counted exactly over 50,000 calls, it is
4.998 before and 5.000 after.

A same-binary A/B (`BenchmarkCompletionTransport` in the root package,
ring against the unexported pipe-only mode) first showed the ring 11%
slower on serial 64 KiB results. The profile pointed at the Go runtime.
The scavenger and `madvise` ran about four times as much, and `memmove`
doubled on pages it had to fault back in. `GODEBUG=madvdontneed=0` closed
most of the gap. The cause was the reader's flat 200 µs spin for a lone
job. Once polling no longer made system calls, the reader spun through
every GC pause and kept its P from the GC's idle mark workers. Adding
pacing between yields made this worse, not better. The lone-job window is
now twice a moving average of recent completion gaps, clamped to
50–200 µs. Serial, ring against pipe:

<!-- BENCHPLOT-VM-TRANSPORT:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

Same-binary A/B (`BenchmarkCompletionTransport`, `bench/results/linux-amd64-vm/completion-transport.txt`), medians and 95% confidence intervals:

| Work | Mode | pipe | ring (adaptive) | Δ (ring vs pipe) |
| --- | --- | ---: | ---: | ---: |
| 64 KiB buffer | serial | 95.40 µs ± 66% | 72.21 µs ± 16% | -24.3% |
| no-op | serial | 5.10 µs ± 3% | 3.54 µs ± 3% | -30.6% |
| no-op | parallel | 4.47 µs ± 4% | 2.59 µs ± 2% | -41.9% |
| 10k iters | serial | 20.54 µs ± 34% | 17.75 µs ± 4% | -13.6% |
| 10k iters | parallel | 7.28 µs ± 7% | 5.65 µs ± 2% | -22.3% |
| 100k iters | serial | 156.04 µs ± 3% | 151.35 µs ± 2% | -3.0% |
| 100k iters | parallel | 63.25 µs ± 4% | 55.94 µs ± 7% | -11.6% |
<!-- BENCHPLOT-VM-TRANSPORT:END -->

The work-queue change in the same commit was measured on its own, on top
of the ring. Pollers check an atomic length before taking the lock, and
the first 5 µs of polling does not yield. Serial no-op −2.4%, parallel
no-op −2.9%, parallel 10 µs −6.4%, and neutral elsewhere.

An idle handle still costs no measurable CPU: about 130 µs of CPU time
over one second.

## Reused result channels (`waitchan-*.txt`, n=8)

"Before" is `2b3b32c` and "after" reuses each handle's result channels. The
arms alternated four times on this host, which measured slower overall than
the ring round above: compare within this table only.

| Benchmark | 2b3b32c | reused channels | Δ | allocs/op | B/op |
| --- | ---: | ---: | ---: | --- | --- |
| Call no-op | 4.76 µs | 4.40 µs | −7.6% | 2 → 1 | 160 → 1 |
| Call parallel | 3.19 µs | 2.81 µs | −12% | 2 → 1 | 157 → 1 |
| Submit & Wait | 4.77 µs | 4.44 µs | −6.9% | 2 → 1 | 160 → 1 |
| 64 KiB buffer, copy | 44.3 µs | 46.7 µs | ~ (p=0.28) | 2 → 1 | 64.16 → 64.00 KiB |
| 64 KiB buffer, zero-copy | 15.1 µs | 14.9 µs | ~ (p=0.80) | 4 → 3 | 295 → 136 |

The allocation left on `Call` is the result slice returned to the caller.

## Against one blocking cgo call per request (`transport-after.txt`, certified)

The same integer loop on both transports (`rs_spin` and diagnostic mode 11), so
the difference is transport alone. Recorded on one idle 4-vCPU Linux VM
(`Intel(R) Xeon(R) CPU @ 2.30GHz`, Go 1.27.5, Rust 1.100.1) via `bench/record.sh`.
Because `transport-before.txt` was recorded on a different 2.80 GHz host, it is
not combined into the same ratio table below.

<!-- BENCHPLOT-VM-CROSSOVER:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

Medians and 95% confidence intervals from `bench/results/linux-amd64-vm/transport-after.txt` (certified via `bench/record.sh`, passing the 10% calibration tolerance).

| work per call | cgo, serial | Gusset, serial | ratio | cgo, 4 goroutines | Gusset, 4 goroutines | ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 57.23 ns ± 2% | 3.44 µs ± 8% | 60.2× | 16.52 ns ± 5% | 2.81 µs ± 4% | 170× |
| 1 µs | 1.31 µs ± 1% | 5.08 µs ± 10% | 3.88× | 419.10 ns ± 3% | 2.64 µs ± 5% | 6.31× |
| 1 µs | 2.54 µs ± 27% | 5.41 µs ± 9% | 2.12× | 595.40 ns ± 3% | 2.97 µs ± 4% | 4.99× |
| 12 µs | 12.77 µs ± 3% | 17.80 µs ± 5% | 1.39× | 4.02 µs ± 3% | 5.38 µs ± 6% | 1.34× |
| 17 µs | 18.52 µs ± 1% | 23.93 µs ± 9% | 1.29× | 5.85 µs ± 4% | 7.40 µs ± 6% | 1.27× |
| 124 µs | 136.86 µs ± 3% | 152.74 µs ± 1% | 1.12× | 36.66 µs ± 5% | 54.89 µs ± 3% | 1.50× |
| 1.2 ms | 1.3 ms ± 1% | 1.5 ms ± 2% | 1.14× | 325.51 µs ± 2% | 360.99 µs ± 1% | 1.11× |

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 12 µs (1.39×); not at 1 µs (2.12×) | no arm; the largest, 1.2 ms, is 1.14× | none of the 7 arms |
| 4 goroutines | from 12 µs (1.34×); not at 1 µs (4.99×) | no arm; the largest, 1.2 ms, is 1.11× | none of the 7 arms |

The arms recorded are noop, 1 µs, 1 µs, 12 µs, 17 µs, 124 µs and 1.2 ms, 6 repetitions each. A crossover is bracketed by those arms, not interpolated between them.
<!-- BENCHPLOT-VM-CROSSOVER:END -->

Two tuning steps keep parallel overhead bounded:

- The pollers yield (`sched_yield`, `Gosched`) instead of spinning.
- The reader's longer 200 µs poll is kept for a lone in-flight job, the serial
  pattern, rather than taking a core from workers under parallel load.

## Threads and memory under concurrency (`scaling-*.txt`, `threads-*.txt`)

What blocking cgo costs is threads: each in-flight call pins an OS thread.
The table below is generated by `tools/benchplot` (`make docs`) and checked by
`make docs-check`:

<!-- BENCHPLOT-VM-SCALING:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot) from scaling-rawcgo.txt and scaling-gusset-after.txt. Do not edit by hand. -->

| In-flight requests | raw cgo threads | Gusset threads | raw cgo peak RSS | Gusset peak RSS | RSS Δ | raw cgo VSZ | Gusset VSZ | Gusset time vs cgo |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 30 (IQR 3, 95% CI 29–33, n=6) | 11 (IQR 0, 95% CI 7–11, n=6) | 10.0 MiB (IQR 0.2, 95% CI 9.6–10.1, n=6) | 10.5 MiB (IQR 0.2, 95% CI 10.0–10.8, n=6) | +5.6% | 3.2 GiB | 2.2 GiB | +2.2% |
| 128 | 47 (IQR 10, 95% CI 36–47, n=6) | 11 (IQR 0, 95% CI 11–11, n=6) | 11.1 MiB (IQR 0.3, 95% CI 10.8–11.3, n=6) | 12.0 MiB (IQR 0.1, 95% CI 11.8–12.0, n=6) | +7.9% | 3.5 GiB | 2.2 GiB | +5.1% |
| 512 | 47 (IQR 0, 95% CI 47–47, n=6) | 11 (IQR 0, 95% CI 11–11, n=6) | 12.4 MiB (IQR 0.2, 95% CI 12.3–12.5, n=6) | 14.8 MiB (IQR 0.2, 95% CI 14.7–15.9, n=6) | +19.8% | 3.5 GiB | 2.2 GiB | +6.3% |
| 2048 | 47 (IQR 0, 95% CI 47–47, n=6) | 11 (IQR 0, 95% CI 11–11, n=6) | 16.3 MiB (IQR 0.4, 95% CI 15.9–16.6, n=6) | 20.1 MiB (IQR 4.7, 95% CI 18.2–23.6, n=6) | +23.4% | 3.5 GiB | 2.2 GiB | +7.4% |

Across 32 → 2048 in-flight requests (`n=6` per arm), Gusset uses **+5.6% to +23.4%** more peak RSS than blocking cgo (**20.1 MiB** vs **16.3 MiB** at 2048 calls), while holding peak OS threads at **11** vs **47**.
<!-- BENCHPLOT-VM-SCALING:END -->

The thread count is flat at the pool size whatever the concurrency; that is I4.
Raw cgo's count is capped here by `GOMAXPROCS=4` plus Go's thread reuse. On the
18-core darwin host in `bench/results/crossover/` it grows much further. On this
Linux VM, Gusset trades that thread bound for +2.2% to +7.4% wall time (similar
to `scaling-gusset-before.txt`: 99.8 / 382 / 1520 / 6071 ms against 98.7 / 381 /
1516 / 6050 ms after) and **+5.6% to +23.4%** higher peak resident memory
(**20.1 MiB** vs **16.3 MiB** at 2048 in-flight calls).

## cgo floor on this host (`seed-micro.txt`, median of 6)

| Benchmark | ns/op |
| --- | ---: |
| cgo into a Rust no-op | 39.4 |
| cgo into an inline C no-op | 36.7 |
| cgo into a Rust no-op, `RunParallel` | 11.3 (wall time per op across 4 Ps) |
| Batch of 16 / 256 / 4096 items per call | 44.6 / 147.7 / 1860 (per call) |
| Buffered channel send | 56.0 |
| Unbuffered request/response | 422 |

## Go SIMD against a Gusset call (`simd-*.txt`, `GOEXPERIMENT=simd`, certified)

The sum of squares over bytes. The Rust side is diagnostic mode 10, which checks
cancellation once per 4 KiB chunk so that LLVM vectorizes the loop and dispatches
at run time to AVX-512BW or AVX2 (`pool::sys::sum_squares_chunk`). Recorded on
one idle 4-vCPU Linux VM (`Intel(R) Xeon(R) CPU @ 2.30GHz`, AVX2, Go 1.27.5,
Rust 1.100.1) via `bench/record.sh`, across baseline x86-64 SSE2 (`simd-sse2.txt`),
`-C target-cpu=native` (`simd-native.txt`), and the default multiversioned build
(`simd-ring-multiversion.txt`).

<!-- BENCHPLOT-VM-SIMD:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

**Go scalar vs Go SIMD (`GOEXPERIMENT=simd`) vs Gusset → Rust (multiversioned).** Medians and 95% confidence intervals from `bench/results/linux-amd64-vm/simd-ring-multiversion.txt`. For 64 KiB and 1 MiB inputs, `Gusset (copy)` copies `in` into a reusable Rust `Buffer` inside the timed loop (symmetric with Go's input slice), while `Gusset (zero-copy)` submits a pre-filled `Buffer`.

| Input | Go scalar | Go SIMD | Gusset (copy) | Gusset (zero-copy) |
| --- | ---: | ---: | ---: | ---: |
| 256 B | 154.30 ns ± 1% | 93.94 ns ± 4% | 3.75 µs ± 6% | — (inline) |
| 4000 B | 2.26 µs ± 1% | 1.27 µs ± 1% | 5.08 µs ± 8% | — (inline) |
| 64 KiB | 36.70 µs ± 1% | 20.37 µs ± 1% | 18.05 µs ± 10% | 8.10 µs ± 3% |
| 1 MiB | 602.54 µs ± 1% | 332.43 µs ± 1% | 421.95 µs ± 63% | 97.63 µs ± 3% |

*Provenance: `simd-ring-multiversion.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), recorded 2026-12-14.*

At 1 MiB on this host, median throughput is **1.74 GB/s** for Go scalar, **3.15 GB/s** for Go SIMD, **2.49 GB/s** for Gusset (copy), and **10.74 GB/s** for Gusset (zero-copy).

**Rust kernel build baselines on the same host.** Baseline x86-64 SSE2 (`simd-sse2.txt`), `-C target-cpu=native` (`simd-native.txt`), and the default runtime-multiversioned build (`simd-ring-multiversion.txt`), medians and 95% confidence intervals:

| Input | Mode | Baseline x86-64 (SSE2) | `-C target-cpu=native` | Multiversioned (default) |
| --- | --- | ---: | ---: | ---: |
| 64 KiB | Gusset (copy) | 26.55 µs ± 10% | 22.71 µs ± 59% | 18.05 µs ± 10% |
| 64 KiB | Gusset (zero-copy) | 18.09 µs ± 5% | 8.12 µs ± 9% | 8.10 µs ± 3% |
| 1 MiB | Gusset (copy) | 548.39 µs ± 4% | 399.65 µs ± 4% | 421.95 µs ± 63% |
| 1 MiB | Gusset (zero-copy) | 303.12 µs ± 5% | 97.00 µs ± 2% | 97.63 µs ± 3% |

*Provenance: `simd-sse2.txt` + `simd-native.txt` + `simd-ring-multiversion.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), recorded 2026-12-14.*
<!-- BENCHPLOT-VM-SIMD:END -->

## Reproduce

```sh
make build && cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
RECORD_DIR=. RECORD_PKG=./bench bench/record.sh OUT.txt 1s 8 'GussetCallNoop$' …
bench/record.sh bench/results/linux-amd64-vm/transport-after.txt 1s 6 \
  CrossoverSerial/RawCgo CrossoverSerial/Gusset CrossoverParallel/RawCgo CrossoverParallel/Gusset
GOEXPERIMENT=simd go test ./bench -run '^TestSIMDSumSquaresMatchesScalarAndRust$' -count=1
GOEXPERIMENT=simd RECORD_DIR=. RECORD_PKG=./bench bench/record.sh \
  bench/results/linux-amd64-vm/simd-ring-multiversion.txt 1s 6 '^BenchmarkSumSquares$'
go test -run '^TestRing' -count=1 .
RECORD_DIR=. RECORD_PKG=. bench/record.sh bench/results/linux-amd64-vm/completion-transport.txt 1s 6 \
  'BenchmarkCompletionTransport/buf64k' 'BenchmarkCompletionTransport/noop' \
  'BenchmarkCompletionTransport/spin10us' 'BenchmarkCompletionTransport/spin100us'
make docs
```
