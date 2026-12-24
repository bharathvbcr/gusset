# Should you adopt Gusset?

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md) · [Benchmarks, Plotted](benchmarks.md)

Short answer: **only if your Rust calls are slow enough and concurrent enough**,
and only as a pinned dependency you are willing to read. This page gives you the
two numbers that decide it, what each adoption tier actually has to do
differently, and where Gusset is the wrong tool.

Every figure here is drawn from committed benchmark output by
[`tools/benchplot`](../tools/benchplot), the same way the README's table is drawn
by `tools/benchdoc`. `make docs-check` fails if a chart and its data disagree.
The numbers come from one machine — Apple M5 Pro, 18 cores, darwin/arm64, Go
1.27.2, Rust 1.99.0. [Benchmarks, plotted](benchmarks.md) charts the rest of the
committed results, including the Linux VM. Re-run `make bench-crossover && make bench-scaling` on
yours; the shapes should hold, the constants will not.

---

## Gusset does not save overhead. It caps it.

This is the thing to be clear about before anything else. **On one call, Gusset
cannot beat raw cgo, by construction.** It does everything the cgo call does and
then a semaphore, a submit, a worker hop, a pipe write and a netpoller wake on
top — a few microseconds a blocking `C.rs_do_work()` does not pay.

(At high concurrency the gap closes, because blocking cgo starts paying for its
own thread pressure. Measured at 2048 in-flight calls the two land close enough
that the ordering flips between recordings, with blocking cgo's spread several
times Gusset's. Treat that as a tie with one noisy side, not as a win for
either.)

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

For work no longer than a bare cgo call (the noop row's raw-cgo column), plain
Go is cheaper than either, because it has no boundary to cross — the
`Pure Go` column of the [six-transport comparison](#all-six-boundary-options-measured)
below measures that loop directly alongside raw cgo, `purego`, WebAssembly
(`wazero`), Gusset, and out-of-process RPC. Gusset sets no target ratio to raw
cgo on small calls: it caps overhead rather than removing it, and this page
reports where the measured line falls instead of claiming it clears a bar.

### 2. How many calls are in flight at once?

![Peak OS threads against concurrent in-flight calls](img/threads.svg)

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

**Cost per call, by how much work the call does.** Medians with 95% confidence intervals (`± %`). Both transports run a byte-identical Rust loop, so the difference is transport alone.

| work per call | cgo, serial | Gusset, serial | ratio | cgo, 18 goroutines | Gusset, 18 goroutines | ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 16.27 ns ± 3% | 1.34 µs ± 3% | 82.2× | 1.52 ns ± 8% | 2.66 µs ± 5% | 1743× |
| 718 ns | 702.15 ns ± 1% | 2.17 µs ± 28% | 3.09× | 44.94 ns ± 6% | 2.73 µs ± 7% | 60.8× |
| 7 µs | 7.29 µs ± 6% | 9.04 µs ± 3% | 1.24× | 495.15 ns ± 9% | 3.00 µs ± 3% | 6.06× |
| 72 µs | 75.24 µs ± 6% | 79.53 µs ± 6% | 1.06× | 4.49 µs ± 4% | 5.18 µs ± 5% | 1.15× |
| 720 µs | 724.30 µs ± 3% | 738.11 µs ± 1% | 1.02× | 45.90 µs ± 5% | 47.18 µs ± 4% | 1.03× |

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 7 µs (1.24×); not at 718 ns (3.09×) | from 72 µs (1.06×; 95% CI up to 1.15× crosses 1.1×); not at 7 µs (1.24×) | none of the 5 arms |
| 18 goroutines | from 72 µs (1.15×); not at 7 µs (6.06×) | from 720 µs (1.03×; 95% CI up to 1.11× crosses 1.1×); not at 72 µs (1.15×) | none of the 5 arms |

The arms recorded are noop, 718 ns, 7 µs, 72 µs and 720 µs, 10 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency.** Medians with 95% confidence intervals (`± %`) over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, Gusset | peak RSS, cgo | peak RSS, Gusset | wall clock, cgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 28 ± 44% | 11 ± 0% | 11.4 MiB ± 12% | 10.7 MiB ± 6% | 15.6 ms ± 22% | 15.4 ms ± 12% |
| 128 | 90 ± 26% | 15 ± 13% | 16.9 MiB ± 16% | 13.7 MiB ± 10% | 58.1 ms ± 13% | 59.2 ms ± 12% |
| 512 | 178 ± 0% | 21 ± 0% | 24.3 MiB ± 6% | 18.3 MiB ± 8% | 220.3 ms ± 2% | 234.1 ms ± 2% |
| 2048 | 255 ± 0% | 21 ± 0% | 33.4 MiB ± 6% | 24.4 MiB ± 3% | 874.5 ms ± 2% | 962.2 ms ± 5% |

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **14.2 GiB** for blocking cgo and **643 MiB** for Gusset, over 226 and 10 extra OS threads — **64 MiB and 64 MiB per thread** respectively.
<!-- BENCHPLOT:END -->

Two things to read off the concurrency table. Blocking cgo's thread count tracks
concurrency; Gusset's tracks its pool, which is why the 2048 row costs Gusset
far fewer peak threads than it costs blocking cgo. Read both counts off that
row of the table; they are not typed here.

The wall-clock columns are the ones to be careful with. Across the recordings
taken while writing this page the two transports landed within about ten percent
of each other at every concurrency level, and **which one was ahead changed from
recording to recording** — sometimes at the same concurrency, on the same
machine, minutes apart. Run `benchstat` over the committed files yourself and
read the ± column before the median: at low concurrency the intervals are wide
enough to swallow the difference entirely.

So do not take a throughput ratio from this table, in either direction. The
honest summary is that the two are the same speed to within the noise of the
measurement, and the reason to choose between them is the thread column, which
is not noisy at all: one tracks your concurrency and the other tracks your pool.

Thread high-water marks and RSS also move between recordings, so read the shape
rather than the digits there too.

### And the one that is less impressive than you'd expect

![Peak resident memory against concurrent in-flight calls](img/memory.svg)

Thread explosion is usually sold as a memory problem. Measured, it mostly is
not. Read the resident column of the table above: across the whole sweep the two
transports separate by roughly ten to fifteen megabytes, not the gigabytes the
thread count invites you to assume.

Reserved *virtual* address space is a different quantity and it does move. The
generated line above gives the growth for each transport and the per-thread
figure it works out to — and the thing to notice is that **both transports land
on the same per-thread number**, which is what makes this recording worth
quoting where earlier ones were not. An isolated VSZ delta can be anything;
two independent arms agreeing on the division is a measurement.

What that number is *not* is 8 MiB. The usual back-of-envelope — "every thread
reserves an 8 MiB stack, so a few hundred threads reserve a couple of gigabytes"
— predicts roughly an eighth of what this machine actually reserves per thread.
Darwin's VSZ carries mappings the arithmetic does not know about, so use the
measured figure for this platform and re-measure on yours rather than
multiplying by 8 MiB.

None of it is RAM. Address space matters under `vm.overcommit_memory=2`, in some
cgroup and VM accounting, and on 32-bit, and nowhere else. The RSS column is
what your container's memory limit actually sees.

The real cost of a few hundred threads is scheduler pressure, thread-creation
latency spikes on the request path, and the 10,000-thread cliff. Budget for
those, not for the RAM.

---

## All six boundary options, measured

The raw-cgo-versus-Gusset tables above answer only one fork in the road. In
practice a Go team choosing a boundary for Rust code weighs six options:
reimplementing in **pure Go**, calling **raw blocking cgo**, calling a shared
library through **`purego` (`dlopen`)**, running a Rust-compiled **WebAssembly
module (`wazero`)**, embedding Rust through **Gusset**, or moving Rust
**out of process** (either a **gRPC Unix-domain-socket sidecar** or Gusset's
**`internal/isolate` JSON pipe**).

The chart and tables below come from an isolated benchmark module
(`bench/alternatives`, run via `make bench-alternatives` through
`bench/record.sh`) so third-party benchmark runtimes never enter the root
`go.mod`. Every transport runs the exact same `rs_spin` integer loop at its own
best settings — pre-registered `purego` symbols, pooled `wazero` optimizing
compiler instances, and reused gRPC Unix-domain-socket channels — and unit tests
verify bit-identical `uint64` output across every work size before timing.

![Serial latency per call across all six boundary options](img/alternatives.svg)

<!-- BENCHPLOT-ALTERNATIVES:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

Recorded from `transport-linux-amd64-go1.27.0-rust1.100.1.txt` (6 repetitions per arm, `4 goroutines` parallel, each transport in its own OS process via `make bench-alternatives`). Every cell is median ± max relative spread across repetitions.

**Serial latency per call (one goroutine, identical `rs_spin` loop).**

| work per call | Pure Go | Raw cgo | purego (dlopen) | Wasm (wazero) | Gusset | gRPC (UDS) | Isolate (JSON pipe) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 1.19 ns (±4%) | 56.98 ns (±3%) | 462.20 ns (±2%) | 101.00 ns (±10%) | 3.64 µs (±30%) | 342.27 µs (±4%) | 341.37 µs (±7%) |
| 1k (1 µs) | 1.31 µs (±2%) | 1.35 µs (±5%) | 1.76 µs (±7%) | 1.43 µs (±7%) | 5.24 µs (±16%) | 355.71 µs (±5%) | 366.06 µs (±8%) |
| 1.45k (1 µs) | 1.87 µs (±11%) | 1.91 µs (±6%) | 2.42 µs (±2%) | 2.01 µs (±1%) | 6.04 µs (±12%) | 356.79 µs (±6%) | 340.37 µs (±8%) |
| 12 µs | 13.20 µs (±7%) | 12.90 µs (±1%) | 13.58 µs (±7%) | 13.23 µs (±1%) | 20.42 µs (±15%) | 372.05 µs (±6%) | 368.64 µs (±6%) |
| 18 µs | 19.14 µs (±14%) | 18.96 µs (±2%) | 19.47 µs (±13%) | 19.89 µs (±5%) | 29.04 µs (±12%) | 390.15 µs (±11%) | 385.01 µs (±5%) |
| 125 µs | 134.76 µs (±9%) | 129.09 µs (±7%) | 129.34 µs (±11%) | 132.45 µs (±4%) | 181.03 µs (±7%) | 528.15 µs (±5%) | 571.70 µs (±6%) |
| 1.3 ms | 1.3 ms (±3%) | 1.4 ms (±5%) | 1.3 ms (±9%) | 1.3 ms (±4%) | 1.5 ms (±3%) | 1.9 ms (±4%) | 1.8 ms (±5%) |
| allocs/op (noop) | 0 | 0 | 3 | 0 | 1 | 102 | 14 |

**Parallel cost per call (4 goroutines, identical `rs_spin` loop).**

| work per call | Pure Go | Raw cgo | purego (dlopen) | Wasm (wazero) | Gusset | gRPC (UDS) | Isolate (JSON pipe) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 0.51 ns (±4%) | 17.32 ns (±9%) | 144.50 ns (±12%) | 152.75 ns (±10%) | 2.79 µs (±3%) | 108.24 µs (±5%) | 108.29 µs (±6%) |
| 1k (1 µs) | 320.40 ns (±1%) | 453.20 ns (±4%) | 569.40 ns (±5%) | 745.85 ns (±16%) | 2.60 µs (±13%) | 111.02 µs (±5%) | 109.57 µs (±13%) |
| 1.45k (1 µs) | 464.55 ns (±5%) | 621.90 ns (±5%) | 754.90 ns (±9%) | 605.80 ns (±6%) | 3.05 µs (±9%) | 114.22 µs (±6%) | 113.97 µs (±6%) |
| 12 µs | 3.26 µs (±1%) | 4.33 µs (±4%) | 4.62 µs (±4%) | 3.34 µs (±7%) | 5.80 µs (±14%) | 120.96 µs (±4%) | 117.89 µs (±7%) |
| 18 µs | 4.66 µs (±2%) | 6.19 µs (±3%) | 6.41 µs (±6%) | 4.92 µs (±2%) | 7.97 µs (±8%) | 117.20 µs (±3%) | 120.28 µs (±6%) |
| 125 µs | 32.43 µs (±1%) | 39.22 µs (±2%) | 41.13 µs (±9%) | 32.84 µs (±1%) | 60.37 µs (±6%) | 163.60 µs (±8%) | 163.40 µs (±8%) |
| 1.3 ms | 325.76 µs (±3%) | 340.24 µs (±3%) | 358.81 µs (±5%) | 325.39 µs (±2%) | 380.60 µs (±3%) | 591.28 µs (±5%) | 541.58 µs (±7%) |

**Thread scaling and memory under high concurrency (~7 ms work, 10M `rs_spin` iterations, separate OS process per transport).**

| transport | 32 threads | 128 threads | 512 threads | 2048 threads | 2048 peak RSS | 2048 wall clock |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Pure Go | 7 | 7 | 8 | 8 | 26.2 MiB | 6.66 s (±1%) |
| Raw cgo | 33 | 56 | 61 | 66 | 26.7 MiB | 6.52 s (±1%) |
| purego (dlopen) | 34 | 53 | 59 | 61 | 28.8 MiB | 6.55 s (±1%) |
| Wasm (wazero) | 8 | 8 | 8 | 8 | 35.1 MiB | 7.34 s (±2%) |
| Gusset | 7 | 8 | 9 | 9 | 32.0 MiB | 7.39 s (±2%) |
| gRPC (UDS) | 8 | 8 | 9 | 9 | 47.6 MiB | 6.87 s (±1%) |
| Isolate (JSON pipe) | 8 | 9 | 10 | 10 | 30.8 MiB | 8.16 s (±2%) |
<!-- BENCHPLOT-ALTERNATIVES:END -->

Where Gusset **loses** in that table is as plain as where it **wins**:

- **Pure Go wins on short and medium scalar loops** — zero boundary overhead,
  zero allocations, and flat OS threads under concurrency. If the algorithm can
  be written cleanly in Go and does not depend on an existing Rust crate, do not
  cross a boundary at all.
- **Raw cgo and `purego` beat Gusset on single-call and low-concurrency latency**
  from noop through tens of microseconds, because neither pays for a worker hop
  or completion ring. Under high concurrency (`2048` in-flight ~7 ms calls),
  however, **both raw cgo and `purego` grow the OS thread pool** with
  concurrency, whereas Gusset, Pure Go, `wazero`, and out-of-process RPC keep
  the host process's thread count flat. Note also that `purego.RegisterLibFunc`
  pays per-call reflection allocations (`allocs/op` row above) and still runs
  unshielded in-process without a panic firewall or cooperative cancellation.
- **WebAssembly (`wazero` compiler mode) beats Gusset on small-call latency and
  keeps OS threads flat** because compiled Wasm runs directly on Go goroutines
  with a sandboxed linear memory. Its trade-offs are Wasm32 execution speed on
  heavy/SIMD workloads, no direct access to native C/OS/GPU libraries, and a
  module-instance pool to size.
- **Out-of-process RPC (`gRPC` over Unix domain socket and `internal/isolate`
  JSON pipes) pays hundreds of microseconds per call** — roughly two orders of
  magnitude above Gusset at noop — plus higher allocations and RSS. That cost
  disappears into the noise only at multi-millisecond calls, where out-of-process
  isolation is the right choice whenever the engine can `SIGSEGV` or abort.
- **Gusset wins in the middle band**: native Rust speed (including crates and
  SIMD that Wasm cannot match), roughly two orders of magnitude cheaper per call
  than out-of-process RPC, a panic firewall and cooperative deadlines that raw
  cgo and `purego` lack, and flat OS threads under high concurrency.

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

At 2048 in-flight calls the two transports finish the same work within a few
percent of each other, and which one is ahead depends on the recording. Same
cores, no reliable throughput difference, so **the same number of instances**.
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
Rust out of process behind a gRPC or pipe-based sidecar. That is a real
project — assume 3 engineers for 6 months, ≈ **$1M** fully loaded — and as the
[six-transport table](#all-six-boundary-options-measured) above measures, both
a persistent Unix-domain-socket gRPC sidecar and `internal/isolate` JSON pipes
add hundreds of microseconds and tens-to-hundreds of allocations to *every*
call, where Gusset adds single-digit microseconds and 1 allocation. If Gusset
removes the reason to build that sidecar, that is the largest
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
(`simd-ring-multiversion.txt`, `simd-native.txt`, `simd-sse2.txt`) live under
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

At 1 MiB on this host, median throughput is **1.74 GB/s** for Go scalar, **3.15 GB/s** for Go SIMD, **2.49 GB/s** for Gusset (copy), and **10.74 GB/s** for Gusset (zero-copy).

**Rust kernel build baselines on the same host.** Baseline x86-64 SSE2 (`simd-sse2.txt`), `-C target-cpu=native` (`simd-native.txt`), and the default runtime-multiversioned build (`simd-ring-multiversion.txt`), medians and 95% confidence intervals:

| Input | Mode | Baseline x86-64 (SSE2) | `-C target-cpu=native` | Multiversioned (default) |
| --- | --- | ---: | ---: | ---: |
| 64 KiB | Gusset (copy) | 26.55 µs ± 10% | 22.71 µs ± 59% | 18.05 µs ± 10% |
| 64 KiB | Gusset (zero-copy) | 18.09 µs ± 5% | 8.12 µs ± 9% | 8.10 µs ± 3% |
| 1 MiB | Gusset (copy) | 548.39 µs ± 4% | 399.65 µs ± 4% | 421.95 µs ± 63% |
| 1 MiB | Gusset (zero-copy) | 303.12 µs ± 5% | 97.00 µs ± 2% | 97.63 µs ± 3% |
<!-- BENCHPLOT-SIMD:END -->

- **For vectorizable kernels, try Go SIMD first.** When input bytes start in Go
  memory (`Gusset (copy)`), copying a large slice into a Rust `Buffer` adds real
  cost — at 1 MiB on this host, `GOEXPERIMENT=simd` stays ahead of `Gusset (copy)`
  because there is no boundary or input copy to pay.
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
| You want a sandbox for untrusted code, or pure-Go deployment with no cgo | WebAssembly (`wazero` compiler mode — see the [measured Wasm column](#all-six-boundary-options-measured) above: sub-microsecond call overhead and flat threads, at the cost of Wasm32 codegen and no native C/GPU libraries) |
| You want cgo-free dynamic loading of an existing `.so`/`.dylib` at low concurrency | `purego` (see the [measured `purego` column](#all-six-boundary-options-measured) above: simpler build, but still grows OS threads under high concurrency and has no panic firewall) |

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
