# Should you adopt Gusset?

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md) · [Benchmarks, Plotted](benchmarks.md)

Short answer: **only if your Rust calls are slow enough and concurrent enough**,
and only as a pinned dependency you are willing to read. This page gives you the
two numbers that decide it, what each adoption tier actually has to do
differently, and where Gusset is the wrong tool.

Every figure here is drawn from committed benchmark output by
[`tools/benchplot`](../tools/benchplot), the same way the README's table is drawn
by `tools/benchdoc`. `make docs-check` fails if a chart, table, spread, or
provenance caption drifts from its data. Each generated table below states its
own host, platform, Go version, Rust version, and recording date: the
darwin/arm64 transport crossover was recorded on Go 1.27.2 / Rust 1.99.0, the
darwin/arm64 concurrency sweep on Go 1.27.1 / Rust 1.98.0, and the
Linux x86-64 crossover, concurrency and SIMD copy-in datasets on Go 1.27.0 / Rust 1.100.1.
[Benchmarks, plotted](benchmarks.md) charts the rest of the committed results.
Re-run `make bench-crossover && make bench-scaling` on yours; the shapes should
hold, the constants will not.

---

## Gusset does not save overhead. It caps it.

This is the thing to be clear about before anything else. **On one call, Gusset
cannot beat raw cgo, by construction.** It does everything the cgo call does and
then a semaphore, a submit, a worker hop, a pipe write and a netpoller wake on
top — a few microseconds a blocking `C.rs_do_work()` does not pay.

(At high concurrency, blocking cgo still wins on wall clock: on the committed
darwin/arm64 scaling sweep, raw cgo beats Gusset on all 6/6 samples at 2048
in-flight calls by 10.03% — 874.50 ms vs 962.21 ms median — with 3.23× tighter
spread (22.19 ms vs 71.64 ms), and wins 6/6 at 512 concurrency by 6.29%. Gusset
is not faster at high concurrency; it trades that wall-clock overhead for
bounded OS threads and cancellable callers.)

What it changes is the *shape* of the cost. A blocking cgo call is cheap per
call and unbounded in aggregate: each in-flight call parks an OS thread, so your
thread count tracks your request concurrency. Gusset is a few microseconds per
call and flat in aggregate: concurrency queues on a Go channel and the thread
count tracks the pool you configured.

So the question is never "is Gusset faster". It is **"is my per-call overhead
small enough relative to my work, and is my concurrency high enough to care
about the threads".**

---

## The two numbers that decide it

### 1. How long does one call into Rust take?

![Gusset's cost as a ratio of blocking cgo, against work per call](img/crossover.svg)

![Gusset's cost as a ratio of blocking cgo on Linux x86-64, against work per call](img/crossover-linux-amd64.svg)

Both transports run a byte-identical Rust loop (`rs_spin` in
`bench/seed/rs`, and diagnostic mode 11 in `gusset::pool`), so the gap between
them is transport and nothing else.

The curve is the whole argument. At a noop the ratio is orders of magnitude
(the table under "The measured numbers" has the figures), and that is the
honest worst case — it is also a workload nobody has.
By the time a call does a few hundred microseconds of real work the coordination
has disappeared into the noise.

| work per call | what Gusset costs you |
| --- | --- |
| under ~1 µs | **don't**. The overhead is the workload. Write it in Go, or call it with raw cgo. |
| ~1–10 µs | serial, a multiple of raw cgo at the low end, closing toward it by 10 µs; under parallel load still several times raw cgo, because the coordination caps throughput. Write it in Go or raw cgo unless the thread bound is the point |
| ~70 µs | noticeable — single-digit percent serial, more under load |
| ~700 µs | a few percent |
| milliseconds and up | unmeasurable against the work |

If you are embedding Rust for a tokenizer, a regex scan, a proof verifier, an
image or audio transform, a search-index probe or a large parse, you are almost
certainly in the "few percent" band. If you are embedding it to add two numbers,
you are in the "don't" band and no amount of tuning fixes that.

**Where raw cgo wins, and where Go does.** On a single call raw cgo wins by
construction (see the top of this page); what the measurement adds is by how
much, and from what size it stops mattering. The crossover table under "The
measured numbers" gives, for a serial caller and for the parallel load its rows
name, the work size from which Gusset comes within each of the table's ratio
limits of raw cgo, and lists any arm in which Gusset comes out ahead. It is
generated from the committed recording, so read the limits, the goroutine count
and the answer there, not here. Under parallel load the lines sit at larger work
sizes than serial, because the coordination caps Gusset's throughput while
blocking cgo runs the calls side by side. The arms are the table's rows and
nothing is interpolated between them, so a workload between two rows is
somewhere between their answers.

The Linux x86-64 crossover table also includes three baselines alongside raw cgo
and Gusset (the darwin/arm64 recording predates them):
**PureGo** (the exact same `rs_spin` loop compiled as Go), **SemCgo** (raw cgo
behind a buffered-channel semaphore sized to `poolSize()`), and **IsolateIPC**
(the same spin loop sent over `internal/isolate`'s pipe-backed helper process).
PureGo measures the boundary directly rather than inferring it from the noop row:
below ~1 µs, plain Go beats every FFI transport because it crosses no boundary at
all; once the spin loop dominates (~12 µs and up), PureGo, raw cgo, and SemCgo
converge on the work itself. SemCgo shows what a five-line Go channel semaphore
buys: it bounds OS threads nearly as tightly as Gusset at a fraction of the
per-call overhead. If a thread cap is all you need, SemCgo is enough. Reach for
Gusset when you also need its panic firewall (catching Rust panics instead of
aborting the Go process), cooperative cancellation and deadline release (freeing
the caller goroutine without waiting for Rust to return), and dedicated worker
thread isolation; reach for out-of-process IsolateIPC only when native code can
`SIGSEGV` or `SIGABRT` and justifies hundreds of microseconds of IPC overhead per
call. See also the [ecosystem transport baselines](#ecosystem-transport-baselines)
below, which extend this comparison to in-process WebAssembly (`Wasm (wazero)`)
and a local Rust `gRPC sidecar` on the identical `rs_spin` workload. Gusset sets
no target ratio to raw cgo on small calls: it caps overhead rather than removing
it, and this page reports where the measured line falls instead of claiming it
clears a bar.

### 2. How many calls are in flight at once?

![Peak OS threads against concurrent in-flight calls](img/threads.svg)

![Peak OS threads against concurrent in-flight calls on Linux x86-64](img/threads-linux-amd64.svg)

This is the failure Gusset exists to prevent, and it only appears above
`GOMAXPROCS`. Below that the Go runtime already has the threads it needs and
blocking cgo looks free — which is exactly why a benchmark using
`testing.B.RunParallel` will tell you cgo is fine. It runs `GOMAXPROCS`
goroutines.

A server does not work that way. With hundreds of in-flight requests each
holding a thread inside Rust, Go's `sysmon` hands the P to a fresh M, that
goroutine enters cgo too, and the count climbs. Go's hard ceiling is 10,000
threads; past it the process dies with `runtime: program exceeds 10000-thread
limit`.

The effect is a function of *how long each call blocks*, not just how many there
are. `sysmon` only retakes a P after ~20 µs and wakes on a 20 µs–10 ms tick, so
short calls return before it looks. Millisecond-scale calls retake every time.
The chart above uses ~7 ms calls.

## The measured numbers

Everything in this section is generated from the committed recordings by
`tools/benchplot`, the same medians the charts above are drawn from. Do not edit
it by hand — `make docs-check` fails when it drifts from the data, which is
exactly how the previous, hand-typed version of this table came to quote thread
counts three recordings out of date.

<!-- BENCHPLOT:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

**Cost per call, by how much work the call does (darwin/arm64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread. Both transports run a byte-identical Rust loop, so the difference is transport alone.

| work per call | cgo, serial | Gusset, serial | ratio | cgo, 18 goroutines | Gusset, 18 goroutines | ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 16.27 ns ± 3% (15.80 ns–17.09 ns) | 1.34 µs ± 3% (1.30 µs–1.38 µs) | 82.2× | 1.52 ns ± 8% (1.40 ns–1.66 ns) | 2.66 µs ± 5% (2.50 µs–2.81 µs) | 1743× |
| 718 ns | 702.15 ns ± 1% (697.40 ns–710.10 ns) | 2.17 µs ± 28% (2.05 µs–20.02 µs) ⚠ 828.4% | 3.09× | 44.94 ns ± 6% (44.02 ns–53.35 ns) | 2.73 µs ± 7% (2.52 µs–2.86 µs) | 60.8× |
| 7 µs | 7.29 µs ± 6% (7.17 µs–7.88 µs) | 9.04 µs ± 3% (8.83 µs–9.54 µs) | 1.24× | 495.15 ns ± 9% (439.60 ns–549.50 ns) | 3.00 µs ± 3% (2.94 µs–3.16 µs) | 6.06× |
| 72 µs | 75.24 µs ± 6% (73.21 µs–80.34 µs) | 79.53 µs ± 6% (76.23 µs–151.14 µs) ⚠ 94.2% | 1.06× | 4.49 µs ± 4% (4.43 µs–4.72 µs) | 5.18 µs ± 5% (4.82 µs–5.39 µs) | 1.15× |
| 720 µs | 724.30 µs ± 3% (710.31 µs–753.78 µs) | 738.11 µs ± 1% (728.84 µs–742.69 µs) | 1.02× | 45.90 µs ± 5% (44.12 µs–49.37 µs) | 47.18 µs ± 4% (46.28 µs–49.10 µs) | 1.03× |

> **High-variance rows** (`⚠` marks `(max − min) / median ≥ 50%`):
> - `BenchmarkCrossoverSerial/Gusset/1000it-697ns`: median 2.17 µs, range 2.05 µs–20.02 µs (**828.4%** spread across 10 samples)
> - `BenchmarkCrossoverSerial/Gusset/100000it-71us`: median 79.53 µs, range 76.23 µs–151.14 µs (**94.2%** spread across 10 samples)

*Provenance: `transport-darwin-arm64-go1.27.2-rust1.99.0.txt` — host `Bharaths-MacBook-Pro.local` (Apple M5 Pro, darwin/arm64), Go 1.27.2, Rust 1.99.0, recorded 2026-10-10.*

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 7 µs (1.24×); not at 718 ns (3.09×) | from 72 µs (1.06×; 95% CI up to 1.15× crosses 1.1×); not at 7 µs (1.24×) | none of the 5 arms |
| 18 goroutines | from 72 µs (1.15×); not at 7 µs (6.06×) | from 720 µs (1.03×; 95% CI up to 1.11× crosses 1.1×); not at 72 µs (1.15×) | none of the 5 arms |

The arms recorded are noop, 718 ns, 7 µs, 72 µs and 720 µs, 10 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency (darwin/arm64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, Gusset | peak RSS, cgo | peak RSS, Gusset | wall clock, cgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 28 ± 44% (26–41) ⚠ 52.6% | 11 ± 0% (11–11) | 11.4 MiB ± 12% (10.0–12.6) | 10.7 MiB ± 6% (10.1–11.4) | 15.6 ms ± 22% (14.7 ms–19.0 ms) | 15.4 ms ± 12% (14.7 ms–17.3 ms) |
| 128 | 90 ± 26% (67–90) | 15 ± 13% (13–15) | 16.9 MiB ± 16% (14.3–17.6) | 13.7 MiB ± 10% (12.3–14.3) | 58.1 ms ± 13% (55.7 ms–65.6 ms) | 59.2 ms ± 12% (58.9 ms–66.3 ms) |
| 512 | 178 ± 0% (178–178) | 21 ± 0% (21–21) | 24.3 MiB ± 6% (22.9–24.8) | 18.3 MiB ± 8% (16.9–18.8) | 220.3 ms ± 2% (216.2 ms–223.2 ms) | 234.1 ms ± 2% (229.2 ms–239.7 ms) |
| 2048 | 255 ± 0% (255–255) | 21 ± 0% (21–21) | 33.4 MiB ± 6% (31.2–34.6) | 24.4 MiB ± 3% (23.6–24.6) | 874.5 ms ± 2% (869.0 ms–891.2 ms) | 962.2 ms ± 5% (910.7 ms–982.3 ms) |

*Provenance: `scaling-rawcgo-darwin-arm64-go1.27.1-rust1.98.0.txt` + `scaling-gusset-darwin-arm64-go1.27.1-rust1.98.0.txt` — host `Mac.lan` (Apple M5 Pro, darwin/arm64), Go 1.27.1, Rust 1.98.0, recorded 2026-09-21.*

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **14.2 GiB** for blocking cgo and **643 MiB** for Gusset, over 226 and 10 extra OS threads — **64 MiB and 64 MiB per thread** respectively.

**Cost per call, by how much work the call does (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread. Every transport runs the identical `rs_spin` integer loop, so the difference is transport alone.

| work per call | PureGo, serial | RawCgo, serial | SemCgo, serial | Gusset, serial | IsolateIPC, serial | Gusset/RawCgo | PureGo, 4 goroutines | RawCgo, 4 goroutines | SemCgo, 4 goroutines | Gusset, 4 goroutines | IsolateIPC, 4 goroutines | Gusset/RawCgo |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 1.18 ns ± 1% (1.17 ns–1.19 ns) | 58.32 ns ± 2% (57.24 ns–59.57 ns) | 122.55 ns ± 3% (118.90 ns–125.30 ns) | 3.83 µs ± 11% (3.40 µs–3.93 µs) | 307.63 µs ± 4% (296.45 µs–318.76 µs) | 65.6× | 0.51 ns ± 2% (0.51 ns–0.52 ns) | 17.04 ns ± 7% (15.80 ns–17.65 ns) | 161.60 ns ± 2% (157.80 ns–165.40 ns) | 2.66 µs ± 7% (2.47 µs–2.77 µs) | 106.84 µs ± 5% (101.11 µs–112.59 µs) | 156× |
| 1 µs | 1.29 µs ± 2% (1.27 µs–1.32 µs) | 1.35 µs ± 2% (1.31 µs–1.37 µs) | 1.41 µs ± 6% (1.39 µs–1.49 µs) | 5.25 µs ± 11% (4.67 µs–5.84 µs) | 323.66 µs ± 6% (305.55 µs–344.62 µs) | 3.90× | 333.55 ns ± 6% (322.90 ns–352.50 ns) | 421.50 ns ± 7% (408.10 ns–449.60 ns) | 592.40 ns ± 9% (575.70 ns–647.60 ns) | 2.61 µs ± 7% (2.50 µs–2.80 µs) | 104.92 µs ± 9% (101.20 µs–114.76 µs) | 6.20× |
| 1 µs | 1.89 µs ± 7% (1.87 µs–2.02 µs) | 1.94 µs ± 3% (1.89 µs–1.99 µs) | 2.02 µs ± 3% (1.98 µs–2.09 µs) | 5.99 µs ± 22% (5.92 µs–7.31 µs) | 315.35 µs ± 9% (308.15 µs–342.30 µs) | 3.09× | 475.95 ns ± 11% (470.90 ns–529.10 ns) | 603.00 ns ± 4% (595.40 ns–624.70 ns) | 787.50 ns ± 14% (680.10 ns–881.20 ns) | 2.92 µs ± 6% (2.73 µs–3.08 µs) | 107.80 µs ± 4% (105.55 µs–111.72 µs) | 4.83× |
| 12 µs | 12.88 µs ± 1% (12.73 µs–12.97 µs) | 12.90 µs ± 4% (12.79 µs–13.40 µs) | 13.24 µs ± 8% (12.85 µs–14.36 µs) | 21.24 µs ± 11% (18.99 µs–21.63 µs) | 358.39 µs ± 3% (346.42 µs–363.23 µs) | 1.65× | 3.24 µs ± 10% (3.22 µs–3.57 µs) | 4.16 µs ± 3% (4.03 µs–4.30 µs) | 4.24 µs ± 4% (4.18 µs–4.40 µs) | 5.71 µs ± 5% (5.52 µs–5.98 µs) | 113.62 µs ± 8% (111.44 µs–122.63 µs) | 1.37× |
| 18 µs | 18.72 µs ± 1% (18.57 µs–18.86 µs) | 19.25 µs ± 4% (18.62 µs–19.98 µs) | 19.04 µs ± 5% (18.60 µs–20.03 µs) | 32.61 µs ± 24% (26.30 µs–40.32 µs) | 371.42 µs ± 5% (365.99 µs–390.19 µs) | 1.69× | 4.77 µs ± 2% (4.68 µs–4.86 µs) | 6.05 µs ± 7% (5.85 µs–6.45 µs) | 6.09 µs ± 5% (5.84 µs–6.37 µs) | 7.61 µs ± 4% (7.40 µs–7.94 µs) | 116.73 µs ± 5% (113.06 µs–122.83 µs) | 1.26× |
| 125 µs | 129.16 µs ± 7% (128.47 µs–137.84 µs) | 130.07 µs ± 1% (128.32 µs–131.50 µs) | 130.51 µs ± 13% (129.13 µs–147.03 µs) | 191.74 µs ± 108% (168.96 µs–398.70 µs) ⚠ 119.8% | 539.44 µs ± 7% (531.95 µs–575.71 µs) | 1.47× | 32.46 µs ± 2% (32.10 µs–33.07 µs) | 36.64 µs ± 14% (35.52 µs–41.72 µs) | 39.78 µs ± 10% (35.98 µs–42.26 µs) | 60.53 µs ± 3% (58.49 µs–61.82 µs) | 168.22 µs ± 4% (160.90 µs–172.04 µs) | 1.65× |
| 1.3 ms | 1.3 ms ± 5% (1.3 ms–1.4 ms) | 1.3 ms ± 4% (1.3 ms–1.4 ms) | 1.3 ms ± 4% (1.3 ms–1.3 ms) | 1.6 ms ± 2% (1.6 ms–1.6 ms) | 1.9 ms ± 3% (1.8 ms–1.9 ms) | 1.22× | 326.63 µs ± 1% (324.28 µs–330.79 µs) | 334.19 µs ± 7% (331.03 µs–358.39 µs) | 337.32 µs ± 8% (331.15 µs–362.91 µs) | 373.96 µs ± 8% (369.08 µs–402.56 µs) | 544.72 µs ± 1% (536.88 µs–550.32 µs) | 1.12× |

> **High-variance rows** (`⚠` marks `(max − min) / median ≥ 50%`):
> - `BenchmarkCrossoverSerial/Gusset/100000it-130us`: median 191.74 µs, range 168.96 µs–398.70 µs (**119.8%** spread across 6 samples)

*Provenance: `transport-linux-amd64-go1.27.0-rust1.100.1.txt` + `isolate-linux-amd64-go1.27.0-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.0, Rust 1.100.1, recorded 2026-12-18.*

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 12 µs (1.65×; 95% CI up to 3.11× crosses 2×); not at 1 µs (3.09×) | no arm; the largest, 1.3 ms, is 1.22× | none of the 7 arms |
| 4 goroutines | from 12 µs (1.37×); not at 1 µs (4.83×) | no arm; the largest, 1.3 ms, is 1.12× | none of the 7 arms |

The arms recorded are noop, 1 µs, 1 µs, 12 µs, 18 µs, 125 µs and 1.3 ms, 6 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, SemCgo | peak threads, Gusset | peak RSS, cgo | peak RSS, SemCgo | peak RSS, Gusset | wall clock, cgo | wall clock, SemCgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 33 ± 0% (33–33) | 11 ± 0% (11–11) | 8 ± 12% (7–8) | 8.9 MiB ± 4% (8.5–9.0) | 8.6 MiB ± 4% (8.3–8.8) | 9.3 MiB ± 7% (8.7–9.4) | 116.0 ms ± 3% (113.4 ms–119.3 ms) | 128.0 ms ± 3% (124.2 ms–129.2 ms) | 122.4 ms ± 3% (119.6 ms–125.9 ms) |
| 128 | 52 ± 8% (52–56) | 11 ± 0% (11–11) | 8 ± 0% (8–8) | 10.0 MiB ± 2% (9.8–10.0) | 9.7 MiB ± 1% (9.6–9.8) | 10.1 MiB ± 2% (10.0–10.3) | 427.4 ms ± 2% (424.9 ms–436.5 ms) | 487.2 ms ± 1% (483.0 ms–492.8 ms) | 467.3 ms ± 2% (463.2 ms–475.3 ms) |
| 512 | 61 ± 0% (61–61) | 12 ± 0% (12–12) | 9 ± 11% (8–9) | 11.6 MiB ± 2% (11.4–11.7) | 12.9 MiB ± 2% (12.7–13.0) | 13.2 MiB ± 1% (13.0–13.3) | 1.68 s ± 2% (1.66 s–1.71 s) | 1.94 s ± 1% (1.93 s–1.95 s) | 1.86 s ± 1% (1.84 s–1.88 s) |
| 2048 | 63 ± 0% (63–63) | 12 ± 4% (12–13) | 9 ± 0% (9–9) | 15.2 MiB ± 2% (15.2–15.5) | 16.2 MiB ± 2% (15.9–16.3) | 19.7 MiB ± 5% (19.4–20.8) | 6.64 s ± 6% (6.61 s–7.04 s) | 7.77 s ± 2% (7.68 s–7.94 s) | 7.46 s ± 1% (7.42 s–7.52 s) |

*Provenance: `scaling-rawcgo-linux-amd64-go1.27.0-rust1.100.1.txt` + `scaling-semcgo-linux-amd64-go1.27.0-rust1.100.1.txt` + `scaling-gusset-linux-amd64-go1.27.0-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.0, Rust 1.100.1, recorded 2026-12-18.*

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **304 MiB** for blocking cgo, **108 MiB** for SemCgo, and **40 MiB** for Gusset, over 30, 2, and 1 extra OS threads — **10 MiB, 72 MiB, and 40 MiB per thread** respectively.
<!-- BENCHPLOT:END -->

Two things to read off the darwin/arm64 concurrency table. Blocking cgo's thread count tracks
concurrency; Gusset's tracks its pool, which is why the 2048 row costs Gusset
far fewer peak threads than it costs blocking cgo. Read both counts off that
row of the table; they are not typed here.

The wall-clock columns tell a clear story at high concurrency: raw cgo is
faster. On the committed darwin/arm64 sweep, raw cgo beats Gusset on all 6/6
samples at 512 concurrency by 6.29% (220.25 ms vs 234.10 ms median) and beats
Gusset on all 6/6 samples at 2048 concurrency by 10.03% (874.50 ms vs 962.21 ms
median) with 3.23× tighter spread (22.19 ms vs 71.64 ms). At lower concurrency
(32 and 128) the distributions overlap.

So do not adopt Gusset expecting higher throughput at high concurrency. You pay
roughly 6–10% wall-clock overhead in exchange for bounded OS threads (21 vs 255
peak threads at 2048 concurrency) and cooperative cancellation — one transport's
threads track your concurrency and the other's track your pool.

Thread high-water marks and RSS also move between recordings, so read the shape
rather than the digits there too.

### And the one that is less impressive than you'd expect

![Peak resident memory against concurrent in-flight calls](img/memory.svg)

Thread explosion is usually sold as a memory problem. Measured, it mostly is
not. Read the resident column of the darwin/arm64 table above: across the whole sweep the two
transports separate by roughly ten to fifteen megabytes, not the gigabytes the
thread count invites you to assume.

Reserved *virtual* address space is a different quantity and it does move. The
generated line under each concurrency table gives the growth for each transport
and the per-thread figure it works out to. On darwin/arm64 **both transports land
on the same per-thread number**, which is what makes that recording worth
quoting where earlier ones were not. An isolated VSZ delta can be anything;
two independent arms agreeing on the division is a measurement. The Linux arms do
not agree with each other: SemCgo and Gusset add only one or two threads across
the sweep, too few to divide by.

What that number is *not* is a flat 8 MiB per thread across platforms. The usual
back-of-envelope — "every thread reserves an 8 MiB stack, so a few hundred
threads reserve a couple of gigabytes" — misses OS-specific mappings and arenas
(Linux glibc arenas, Darwin thread regions), so use the measured figure for this
platform and re-measure on yours rather than multiplying by 8 MiB.

None of it is RAM. Address space matters under `vm.overcommit_memory=2`, in some
cgroup and VM accounting, and on 32-bit, and nowhere else. The RSS column is
what your container's memory limit actually sees.

The real cost of a few hundred threads is scheduler pressure, thread-creation
latency spikes on the request path, and the 10,000-thread cliff. Budget for
those, not for the RAM.

---

## Ecosystem transport baselines

The crossover charts above compare raw blocking cgo against Gusset alone. To
evaluate Gusset against the broader alternatives discussed on this page — pure
Go, semaphore-bounded cgo (`Sem cgo`), in-process WebAssembly (`Wasm (wazero)`),
out-of-process pipe IPC (`Isolate IPC`), and a local Rust gRPC sidecar over a
Unix domain socket (`gRPC sidecar`) — the isolated `bench/baselines` module runs
all seven transports on the identical `rs_spin` loop, with one process per
transport arm (`make bench-baselines`).

![Ecosystem transport latency per call on identical rs_spin work](img/baselines.svg)

<!-- BENCHPLOT_BASELINES:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot) from bench/results/baselines/. Do not edit by hand. -->

**Serial latency per call across all seven transports** (`linux-amd64-go1.27.5-rust1.100.1`, 6 repetitions per arm, identical `rs_spin` loop).

| transport | noop | 1 µs | 12 µs | 138 µs | 1.2 ms | noop allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Pure Go | 2.35 ns | 1.26 µs | 12.76 µs | 125.84 µs | 1.3 ms | 0 |
| Raw cgo | 58.03 ns | 1.32 µs | 12.79 µs | 133.64 µs | 1.3 ms | 0 |
| Sem cgo | 119.45 ns | 1.38 µs | 12.79 µs | 131.72 µs | 1.3 ms | 0 |
| Gusset | 3.41 µs | 4.57 µs | 18.14 µs | 161.50 µs | 1.5 ms | 1 |
| Wasm (wazero) | 150.90 ns | 1.48 µs | 13.17 µs | 130.40 µs | 1.3 ms | 2 |
| Isolate IPC | 265.50 µs | 263.96 µs | 296.19 µs | 463.68 µs | 1.7 ms | 9 |
| gRPC sidecar | 231.67 µs | 237.50 µs | 249.55 µs | 394.86 µs | 1.6 ms | 98 |

**Parallel throughput (4 goroutines) and 512-concurrency thread pressure** (10,000,000 iterations per call, one transport per process).

| transport | parallel noop | parallel 1.2 ms | 512-conc wall clock | peak OS threads | peak RSS | 512-conc allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Pure Go | 0.59 ns | 315.86 µs | 1.64 s | 8 | 20.4 MiB | 1545 |
| Raw cgo | 17.51 ns | 330.63 µs | 1.69 s | 60 | 21.5 MiB | 1514 |
| Sem cgo | 192.05 ns | 328.40 µs | 1.87 s | 12 | 23.3 MiB | 8693 |
| Gusset | 2.85 µs | 364.42 µs | 1.79 s | 8 | 24.8 MiB | 8842 |
| Wasm (wazero) | 255.05 ns | 325.06 µs | 1.84 s | 8 | 27.3 MiB | 7356 |
| Isolate IPC | 82.90 µs | 497.88 µs | 1.97 s | 8 | 23.0 MiB | 13507 |
| gRPC sidecar | 81.72 µs | 526.24 µs | 1.81 s | 8 | 27.2 MiB | 59088 |
<!-- BENCHPLOT_BASELINES:END -->

Two points to read off the ecosystem tables:

- **Pure Go and `Sem cgo`:** Pure Go pays zero boundary overhead. Adding a
  `GOMAXPROCS`-sized Go channel semaphore around raw cgo (`Sem cgo`) bounds peak
  OS threads just as Gusset does, without Gusset's panic firewall, cooperative
  cancellation, or handle poisoning.
- **In-process Wasm (`wazero`) vs. out-of-process IPC (`Isolate IPC`, `gRPC sidecar`):**
  All three keep Go OS threads bounded under 512-way concurrency, while trading
  in-process execution speed or per-call serialization/IPC latency for stronger
  isolation. Read the exact medians and allocations from the generated tables
  above.

---

## The decision, in one rule

> Use Gusset when per-call Rust work is **≥ ~100 µs** *and* in-flight concurrency
> can exceed `GOMAXPROCS`. Otherwise use raw cgo and keep the simplicity.

100 µs is not a cliff — it is where the trade stops being obviously bad. Gusset's
fixed cost is the noop row of the table above, serial and under parallel load,
and it moves between recordings. At 100 µs of work you are paying a few percent
of *the Rust call* serial and low tens of percent under load, which is usually a
low single-digit percent of the request around it. Decide against your request budget, not
against the call. Below ~10 µs under parallel load there is no budget in which
this works out.

Everything below is refinement of that rule.

---

## What switching actually saves

Not compute, and not memory. Be blunt about this, because most write-ups of
bounded-thread-pool designs are not.

At 2048 in-flight calls raw cgo beats Gusset on all 6/6 samples by 10.03%
(874.50 ms vs 962.21 ms median) with 3.23× tighter spread (22.19 ms vs
71.64 ms), and wins 6/6 at 512 concurrency by 6.29%. Same cores, no throughput
advantage — you pay roughly 6–10% wall time at high concurrency, so **the same
number of instances** (or slightly more if CPU-bound).
Peak RSS differs by a little over ten megabytes. There is no line in a cloud
bill that moves because you adopted Gusset. If someone shows you a business case
built on RAM savings, check which quantity they measured: a per-thread stack
figure estimates *reserved address space*, and address space is not memory. The
resident figure is the one your container limit enforces, and it moves by tens
of megabytes.

What you are buying is the failure mode. And the sharp edge is not the thread
count — it is this:

> **A goroutine inside a blocking cgo call cannot be cancelled.** Not by
> `context`, not by a deadline, not by `Close`. Go has no mechanism to interrupt
> it. It returns when Rust returns, and until then it holds a goroutine, an OS
> thread, and whatever request is waiting on it.

Gusset's caller parks on a Go channel instead, so a deadline releases it. The
work keeps running — cancellation is cooperative — but the *request tier* is
free, and the pool permit stays with the work, so nothing over-admits behind it.
That is the whole difference, and it only shows up on your worst day.
[`docs/why.md`](why.md) has the runtime mechanism in full.

### A worked example

Fictional, and the business inputs are assumptions you must replace with your
own — only the transport numbers are measured.

**Meridian**, a document-intelligence SaaS. Go API tier, Rust engine for PDF
extraction and tokenisation. 12 instances × 16 vCPU, 2,400 documents/sec at
peak. The Rust call is 35 ms at p50 and 900 ms at p99 — comfortably inside the
band where Gusset's low-tens-of-microseconds coordination costs nothing that
matters.

The problem is not the p99. It is the p99.999: roughly **1 document in 50,000**
has a pathological structure — a deeply nested or adversarially malformed PDF —
that takes the parser **20–40 seconds**. At 207M documents/day that is ~4,100 of
them, normally a trickle of about three a minute across the fleet.

Then one customer bulk-uploads 40,000 documents exported by a broken tool, and
several hundred pathological parses land on one instance inside a minute.

| | raw blocking cgo | Gusset |
| --- | --- | --- |
| Caller with a 2 s deadline | **ignores it** — no way to interrupt a cgo call | returns `context.DeadlineExceeded` at 2 s |
| Goroutines held | one per stuck parse, for 20–40 s | freed at the deadline |
| OS threads held | one per stuck parse | bounded by pool size |
| Client behaviour | request times out, server goroutine **stays stuck** → retry adds another → **amplification** | fast error → retry budget and backoff behave |
| Other Rust traffic on that instance | queues behind the stuck parses, indefinitely | pool is saturated too, so it queues — but each caller leaves at *its own* deadline |
| Non-Rust routes, health checks, load shedding | competing with hundreds of pinned threads | unaffected; no goroutine is pinned |
| Blast radius | instance becomes a black hole; LB sheds to peers, which receive the same uploads | instance degrades visibly and stays controllable |

Be clear about what the right-hand column is *not*. Gusset does not make the
pathological documents fast, and it does not keep serving Rust work while its
pool is full of 30-second parses — several hundred of those saturate a 32-worker
pool exactly as they saturate anything else. Cancellation is cooperative, so
unless the parser calls `ctx.check()` the work runs to completion either way.

What changes is that the failure is **bounded and visible instead of unbounded
and silent**: every caller leaves at its own deadline, no goroutine or OS thread
is pinned, queue depth is a number you can export, and the process stays healthy
enough to shed load and answer its health check. The cgo column is a cascade.
The Gusset column is a bad afternoon you can see on a dashboard.

**The arithmetic.** Everything here is an assumption except the transport
behaviour above:

- Assume this shape of incident costs a **90-minute partial outage** and happens
  **twice a year**.
- Assume Meridian is at **$400M ARR** ≈ $760/minute of revenue, and assume a
  partial outage impairs **40%** of it.
- → 90 × $760 × 0.40 × 2 ≈ **$55k/year** in direct revenue, before SLA credits,
  support load, and churn.

That is tens of thousands, not millions — at $400M ARR. **The number scales
linearly with revenue-per-minute.** Run the same two incidents at a company
doing $5B and the direct figure is ~$685k; make it four hours instead of ninety
minutes and you are past $1.8M. "Millions" is reachable, but only at a scale
where a single cascading outage is already a millions-scale event. Plug in your
own revenue-per-minute and your own incident history; do not take the headline.

**The second line item is usually larger, and it is engineering.** The normal
response to "our Go service dies when the Rust engine misbehaves" is to move
Rust out of process behind a gRPC or shared-memory sidecar. That is a real
project — assume 3 engineers for 6 months, ≈ **$1M** fully loaded — and it adds
a serialisation and transport cost to *every* call forever (see the committed
`gRPC sidecar` and `Isolate IPC` rows in the
[ecosystem transport baselines](#ecosystem-transport-baselines) table above
compared to in-process `Gusset`). If Gusset removes the reason to build that
sidecar, that is the largest
single number in this comparison. It is also the one to be most sceptical of:
it only counts if you would genuinely have built it.

**Where this stops being true.** If your engine can `SIGSEGV` — `unsafe` Rust, a
wrapped C/C++ library, a GPU driver — you need the separate process regardless,
and Gusset does not save you that project. It contains `panic!`, not signals.

---

## Average, commercial, enterprise

These are about **what you have to do differently**, not headcount or spend.
Most teams are a tier lower than their org chart suggests, and the tier can
differ per service inside one company.

### Average — evaluating, or a single-binary tool

*A CLI, a batch job, a side project, a single-tenant service. Concurrency at or
below core count.*

**You probably do not need Gusset.** Raw cgo is one function call and no
lifecycle. Reach for Gusset here only if you want the panic firewall for its own
sake: a `panic!` in your Rust engine returns an error instead of aborting the
process, and after it the handle refuses work rather than half-working.

If you do adopt it, the defaults are the whole configuration:

```go
h, err := gusset.Open(gusset.WithPoolSize(runtime.GOMAXPROCS(0)))
if err != nil {
	return err
}
defer h.Close()

ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
defer cancel()
out, err := h.Call(ctx, payload)
```

**What to watch:** nothing operational. Pin the version.

### Commercial — a production service with paying users

*Multi-tenant HTTP or gRPC, in-flight requests well above core count, running in
containers, someone carries a pager for it.* **This is what Gusset is for.**

Five things stop being defaults and become capacity decisions:

- **Pool size is your Rust concurrency limit *and* your queue depth.** It is not
  a performance dial — it is how many OS threads you are willing to own and how
  much work can be in flight before callers wait.
- **A full pool means `Submit` blocks until a permit frees.** That is
  backpressure working, and you should export it as a metric, not discover it as
  latency. A caller whose context expires while queued never reaches Rust at all.
- **Every call needs a deadline.** A context deadline bounds *the caller*; it
  does not stop the engine. Cancellation is cooperative — an engine that never
  calls `JobContext::check` runs to completion regardless, and the only thing
  the deadline changes is that nobody is blocked on it. Write `ctx.check()` into
  your engine's loops if you want the work to actually stop.
- **Payloads over 4 KiB need a `*Buffer`.** `Submit`/`Call` reject a `[]byte`
  longer than 4096 bytes rather than copying it; use `h.NewBuffer(n)` and
  `CallBuffer` above that. This is a hard error, not a slow path, so it shows up
  the first time real input arrives rather than in your load test.
- **Shutdown is two calls.** `gusset.Shutdown(budget)` drains with a bound, then
  `Close` each handle. `Close` requests cancellation and then *joins* its worker
  threads for at most 30 seconds. Cancellation is cooperative, so an engine that
  never calls `JobContext::check` can outlast that: `Close` then returns an error
  and the pool stays allocated in the background until the worker exits. Pick
  the `Shutdown` budget for your own deadline; the 30 seconds in `Close` is a
  backstop, not a tuning knob.

Wire `gusset.AdviseMemoryLimit` to your container limit so Go's heap budget
accounts for Rust's live bytes, and `gusset.Stats()` into your metrics.

### Enterprise — platform, regulated, or many teams

*Strict SLOs, a security review you must pass, several engines, an org-wide
standardisation decision, an answer required for "what happens when it breaks
at 3am".*

**Do not standardise on it yet.** Adopt it in one service, with a pinned version
and a named owner who reads the Rust. What is missing is not engineering care —
it is mileage:

- **v0.0.3, one adopter outside this repository.** Audits keep finding real
  defects: one made context deadlines decorative for any engine that does not
  cooperate, and v0.0.2 shipped a `WaitBuffer` write-after-free that v0.0.3
  fixes, in a tree that already had a large test suite and a detailed audit trail.
  That is a healthy audit and an immature codebase at the same time: the defects
  still being found are ones only real use surfaces. You would be early.
- **Linux and macOS only.** Windows, and every unix other than those two, is a
  `compile_error!`, not a gap. Completions travel
  in a Rust-owned ring, but a parked reader still waits on a POSIX pipe, and
  the signal protection is `sigaltstack`.
- **In-process is a fault domain, not a sandbox.** Gusset contains Rust
  `panic!`. It cannot contain `SIGSEGV`, `SIGBUS`, `std::process::abort`, a
  corrupt C library or a GPU driver fault — those take the Go process with them.
  If any engine uses `unsafe` Rust, wraps a C/C++ library, or touches a device
  driver, the right boundary is a separate process, and Gusset's Phase 4 answer
  to that depends on an iceoryx2 Go binding that has no merged code, tag or
  release yet: `eclipse-iceoryx/iceoryx2-go` was created on 2026-10-23 and holds
  only its initial commit, with its first pull request open (as of 2026-10-24).
  iceoryx2 itself ships C, C++, Python, Rust and C#.
- **No typed RPC.** Gusset moves bytes and an opcode. Schema is yours —
  Protobuf, FlatBuffers, `bincode`, or a hand-rolled layout.

---

## Go SIMD changes the "is it worth Rust?" question, not Gusset's overhead

Go 1.27 ships a portable `simd` package behind `GOEXPERIMENT=simd`, backed by
AVX/AVX2/AVX-512 on amd64 and Neon on arm64, and emulated elsewhere. It does not
speed up Gusset itself. Gusset's Go path is a semaphore, a poll of the
completion ring, and `copy()`, and the runtime's memmove is already vectorized. The whole suite
passes with the experiment enabled.

What it moves is the line in the table below. A data-parallel kernel that was
only fast in Rust can now be fast in Go, with no boundary at all.
`bench/simd_crossover_test.go` (build tag `goexperiment.simd`) runs one kernel,
sum of squares over bytes, three ways and checks that they agree.

Measured on a 4-vCPU Linux VM (`Intel(R) Xeon(R) CPU @ 2.30GHz`, AVX2), taking
6 repetitions per arm through `bench/record.sh`. The raw certified files
(`simd-ring-multiversion.txt`, `simd-native.txt`, `simd-sse2.txt`, and
`simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt`) live under
[`bench/results/linux-amd64-vm/`](../bench/results/linux-amd64-vm/README.md).
The tables below are generated by `tools/benchplot` and checked by `make docs-check`:

<!-- BENCHPLOT-SIMD:BEGIN -->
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

**Per-call buffer allocation + copy-in (`GussetCopyIn`, AVX2).** Unlike `Gusset (copy)` above (which reuses one `Buffer`), `GussetCopyIn` allocates a fresh `Buffer`, copies input bytes, submits, waits, and frees on every call. Cells show `median (min–max)`.

| Input | Go scalar | Go SIMD | Gusset → Rust (zero-copy) | Gusset → Rust (copy-in) |
| --- | ---: | ---: | ---: | ---: |
| 256 B | 176.00 ns (174.10 ns–179.40 ns) | 93.78 ns (93.06 ns–95.45 ns) | 3.69 µs (3.61 µs–3.91 µs) | 4.11 µs (3.94 µs–4.37 µs) |
| 4 KB | 2.62 µs (2.61 µs–2.63 µs) | 1.29 µs (1.27 µs–1.30 µs) | 4.80 µs (4.59 µs–4.97 µs) | 8.59 µs (7.96 µs–9.27 µs) |
| 64 KiB | 42.79 µs (42.61 µs–54.53 µs) | 24.87 µs (20.22 µs–30.79 µs) | 8.19 µs (8.05 µs–8.49 µs) | 23.95 µs (21.60 µs–26.63 µs) |
| 1 MiB | 697.08 µs (692.18 µs–713.29 µs) | 331.77 µs (330.45 µs–361.34 µs) | 97.55 µs (96.57 µs–100.26 µs) | 539.77 µs (531.31 µs–576.21 µs) |

*Provenance: `simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.0, Rust 1.100.1, recorded 2026-12-18.*
<!-- BENCHPLOT-SIMD:END -->

- **For vectorizable kernels, try Go SIMD first.** When input bytes start in Go
  memory (`Gusset (copy)` with a reusable buffer, or `GussetCopyIn` allocating
  and freeing a `Buffer` per call), copying a large slice into a Rust `Buffer`
  adds real cost — at 1 MiB on this host, `GOEXPERIMENT=simd` stays ahead of
  both copy-in modes because there is no boundary or input copy to pay.
- **Zero-copy `Buffer` ownership changes the crossover.** When the input bytes
  already live in a Rust-owned `Buffer` (`Gusset (zero-copy)`), the multiversioned
  Rust kernel pulls well ahead of Go SIMD from 64 KiB upward. Note that Rust only
  vectorizes cleanly when `ctx.check()` runs once per 4 KiB chunk rather than
  inside the inner byte loop; see [adoption](adoption.md#4-use-the-handle) for
  the chunked and runtime-dispatch patterns.
- **Runtime multiversioning matches `-C target-cpu=native` without giving up
  portability.** Compare the `Baseline x86-64 (SSE2)`, `-C target-cpu=native`,
  and `Multiversioned (default)` columns in the generated table above: all three
  were recorded on the same host via `bench/record.sh`.
- **The experiment is an experiment.** Its API can change between releases, and
  its docs list known bugs: reflection calls and SIMD-dependent global
  initializers don't work. Keep SIMD kernels behind the `goexperiment.simd`
  build tag with a scalar fallback, as the benchmark does.

Run it yourself (verify parity first, then record through `bench/record.sh`):

```sh
make build
GOEXPERIMENT=simd go test ./bench -run '^TestSIMDSumSquaresMatchesScalarAndRust$' -count=1
GOEXPERIMENT=simd RECORD_DIR=. RECORD_PKG=./bench bench/record.sh bench/results/linux-amd64-vm/simd-ring-multiversion.txt 1s 6 '^BenchmarkSumSquares$'
make docs
```

---

## When it is the wrong tool

| Situation | Use instead |
| --- | --- |
| Per-call work under ~10 µs | Pure Go, or raw cgo |
| A data-parallel kernel whose input starts in Go memory and stays below the copy-included SIMD crossover (see the generated SIMD table above) | Pure Go with `simd` (Go 1.27, `GOEXPERIMENT=simd`); see above |
| Concurrency at or below `GOMAXPROCS` | Raw cgo |
| Engine can segfault (`unsafe`, C libs, GPU) | A separate process |
| You need Windows | Not Gusset — it will not compile |
| You want generated types across the boundary | `uniffi-bindgen-go` or Protobuf, *over* Gusset's transport |
| You want a sandbox for untrusted code | WebAssembly (an in-process fault domain; see the committed `Wasm (wazero)` row in [ecosystem transport baselines](#ecosystem-transport-baselines) for measured call latency, throughput, and thread cost) |

---

## How to decide in an afternoon

1. Measure your Rust call's duration under realistic input. One number.
2. Measure your service's p99 in-flight concurrency for that call. One number.
3. Put them on the two charts above.
4. If you are in the "few percent" band on the first and above `GOMAXPROCS` on
   the second, run `make bench-crossover` on your own hardware and confirm the
   shape holds there.

If step 3 says raw cgo, take raw cgo. Fewer moving parts is a real feature, and
this page exists to talk you out of Gusset as readily as into it.
