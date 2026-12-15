# Should you adopt Gusset?

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md) · [Benchmarks, Plotted](benchmarks.md)

Short answer: **only if your Rust calls are slow enough and concurrent enough**,
and only as a pinned dependency you are willing to read. This page gives you the
two numbers that decide it, what each adoption tier actually has to do
differently, and where Gusset is the wrong tool.

Every figure here is drawn from committed benchmark output by
[`tools/benchplot`](../tools/benchplot), the same way the README's table is drawn
by `tools/benchdoc`. `make docs-check` fails if a chart and its data disagree.
The numbers come from one machine — Intel Xeon @ 2.30 GHz, 4 cores, linux/amd64, Go
1.27.0, Rust 1.100.1. [Benchmarks, plotted](benchmarks.md) charts the rest of the
committed results, including the darwin suite and the historical Linux VM recordings. Re-run `make bench-crossover && make bench-scaling` on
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

![Transport cost as a ratio of blocking cgo, against work per call](img/crossover.svg)

All six transports run the identical integer loop (`rs_spin` in
`bench/seed/rs`, diagnostic mode 11 in `gusset::pool`, and a matching pure-Go
loop), so the gap between them is transport and runtime alone.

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

For work no longer than a bare cgo call (the noop row's `cgo` column), plain
Go is cheaper than any boundary transport, because it has no boundary to cross.
The `Pure Go` column in the unified table under "The measured numbers" measures
that floor directly on the identical loop alongside `cgo`, `purego`, `Gusset`,
`Wasm`, and `gRPC`. Gusset sets no target ratio to raw cgo on small calls: it
caps overhead rather than removing it, and this page reports where the measured
line falls instead of claiming it clears a bar.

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

**Cost per call, by how much work the call does.** All six transports run the identical integer loop (`rs_spin` / diagnostic mode 11 / pure Go), so the difference is transport and runtime alone.

*Serial (one call at a time):*

| work per call | Pure Go | cgo | purego | Gusset | Wasm | gRPC | Gusset ÷ cgo |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 2.33 ns | 57.95 ns | 497.50 ns | 3.48 µs | 57.18 ns | 327.15 µs | 60.1× |
| 1 µs | 1.26 µs | 1.31 µs | 1.77 µs | 5.00 µs | 1.36 µs | 344.36 µs | 3.82× |
| 1 µs | 1.87 µs | 1.91 µs | 2.34 µs | 5.46 µs | 1.94 µs | 354.01 µs | 2.86× |
| 12 µs | 12.91 µs | 12.94 µs | 13.37 µs | 19.09 µs | 13.17 µs | 342.98 µs | 1.48× |
| 17 µs | 18.44 µs | 18.52 µs | 19.10 µs | 27.86 µs | 19.03 µs | 351.91 µs | 1.50× |
| 123 µs | 126.39 µs | 130.00 µs | 129.87 µs | 156.86 µs | 129.22 µs | 477.67 µs | 1.21× |
| 1.2 ms | 1.3 ms | 1.3 ms | 1.3 ms | 1.5 ms | 1.3 ms | 1.7 ms | 1.17× |

*Parallel (4 goroutines):*

| work per call | Pure Go | cgo | purego | Gusset | Wasm | gRPC | Gusset ÷ cgo |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 0.60 ns | 17.21 ns | 154.60 ns | 2.63 µs | 14.64 ns | 106.34 µs | 153× |
| 1 µs | 317.95 ns | 439.05 ns | 586.50 ns | 2.66 µs | 349.60 ns | 105.16 µs | 6.07× |
| 1 µs | 460.95 ns | 635.95 ns | 781.70 ns | 2.83 µs | 489.60 ns | 104.35 µs | 4.45× |
| 12 µs | 3.17 µs | 4.33 µs | 4.47 µs | 5.64 µs | 3.30 µs | 111.62 µs | 1.30× |
| 17 µs | 4.59 µs | 6.10 µs | 6.51 µs | 7.59 µs | 4.75 µs | 115.39 µs | 1.24× |
| 123 µs | 31.89 µs | 38.16 µs | 40.66 µs | 60.44 µs | 32.74 µs | 162.69 µs | 1.58× |
| 1.2 ms | 317.96 µs | 329.85 µs | 353.39 µs | 376.52 µs | 329.06 µs | 593.75 µs | 1.14× |

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 12 µs (1.48×); not at 1 µs (2.86×) | no arm; the largest, 1.2 ms, is 1.17× | none of the 7 arms |
| 4 goroutines | from 12 µs (1.30×); not at 1 µs (4.45×) | no arm; the largest, 1.2 ms, is 1.14× | none of the 7 arms |

The arms recorded are noop, 1 µs, 1 µs, 12 µs, 17 µs, 123 µs and 1.2 ms, 6 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency.** Medians over the committed sweep, each transport in its own process.

*Peak OS threads:*

| in-flight calls | Pure Go | cgo | purego | Gusset | Wasm | gRPC |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 8 | 33 | 35 | 8 | 8 | 8 |
| 128 | 8 | 60 | 55 | 8 | 8 | 8 |
| 512 | 8 | 65 | 65 | 8 | 8 | 9 |
| 2048 | 8 | 65 | 65 | 9 | 8 | 9 |

*Peak resident memory (RSS):*

| in-flight calls | Pure Go | cgo | purego | Gusset | Wasm | gRPC |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 19.4 MiB | 20.0 MiB | 20.3 MiB | 19.9 MiB | 35.8 MiB | 20.4 MiB |
| 128 | 20.0 MiB | 21.3 MiB | 21.7 MiB | 21.5 MiB | 50.7 MiB | 23.4 MiB |
| 512 | 21.6 MiB | 22.6 MiB | 24.5 MiB | 24.2 MiB | 93.6 MiB | 28.7 MiB |
| 2048 | 26.2 MiB | 26.6 MiB | 34.2 MiB | 30.9 MiB | 864.6 MiB | 48.7 MiB |

*Wall clock per batch:*

| in-flight calls | Pure Go | cgo | purego | Gusset | Wasm | gRPC |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 114.5 ms | 115.3 ms | 113.7 ms | 120.3 ms | 145.8 ms | 116.4 ms |
| 128 | 419.1 ms | 420.6 ms | 417.8 ms | 468.5 ms | 442.9 ms | 430.6 ms |
| 512 | 1.66 s | 1.65 s | 1.63 s | 1.87 s | 1.70 s | 1.73 s |
| 2048 | 6.48 s | 6.60 s | 6.52 s | 7.36 s | 6.64 s | 6.88 s |


Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **256 MiB** for blocking cgo and **136 MiB** for Gusset, over 32 and 1 extra OS threads — **8 MiB and 136 MiB per thread** respectively.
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
Rust out of process behind a gRPC or shared-memory sidecar. That is a real
project — assume 3 engineers for 6 months, ≈ **$1M** fully loaded — and it adds
an IPC and serialisation cost to *every* call forever: compare the measured
`gRPC` (persistent Unix-domain socket) column against `Gusset` in the unified
table under "The measured numbers" above. If Gusset removes the reason to build
that sidecar, that is the largest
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

It was measured on a 4-vCPU Linux VM (Xeon, AVX-512), taking the median of 6
runs. The raw data and the full before/after comparison are in
[`bench/results/linux-amd64-vm/`](../bench/results/linux-amd64-vm/README.md).
The two tables in this section are not generated: they are medians of 6
transcribed by hand from `bench/results/linux-amd64-vm/simd.txt` and
`simd-ring-multiversion.txt`, and `make docs-check` does not check them. Every
table median was re-derived from those files on 2026-10-24 (the first table
leaves out the 256 B row). The GB/s and crossover-size figures in the prose are
arithmetic on those medians, or come from the write-up beside the raw files
(`bench/results/linux-amd64-vm/README.md`); none is regenerated. A no-op Gusset round trip costs about 10 µs on that VM:

| Input | Go scalar | Go SIMD | Gusset → Rust (chunked kernel) |
| --- | --- | --- | --- |
| 4 KB | 2.7 µs | 0.9 µs | 11.6 µs (mostly round trip) |
| 64 KiB | 42 µs | 14 µs | 20 µs |
| 1 MiB | 725 µs | 242 µs | 151 µs |

- **For vectorizable kernels, try Go SIMD first.** It ran about 3× faster than
  scalar Go at every size. Below roughly `round trip × 4 GB/s` of input, about
  100 KB here, it wins outright, because there is no boundary to cross.
- **Rust still wins on throughput once the kernel vectorizes.** The same kernel
  in Rust ran at about 7 GB/s against Go SIMD's 4 GB/s, and won at 1 MiB. It only got there after
  a fix: the original version called `ctx.check()` inside the hot loop, and
  that branch stopped LLVM from vectorizing it. An earlier hand-recorded run put
  that version at about 1.4 GB/s, but no raw file for it is committed, so treat
  that figure as historical and unbacked. The 7 GB/s and 4 GB/s figures are
  1 MiB over the medians in `bench/results/linux-amd64-vm/simd.txt` (151 µs and
  242 µs). See
  [adoption](adoption.md#4-use-the-handle) for the chunked pattern.

The table above was measured before the completion ring and before the Rust
kernel picked its vector width at run time. Both changed the answer. On a
later 4-vCPU container (Xeon with AVX-512BW and VBMI), the round trip is
about 4 µs, and the kernel compiles to AVX-512 at run time
(`bench/results/linux-amd64-vm/simd-ring-multiversion.txt`, median of 6):

| Input | Go scalar | Go SIMD | Gusset → Rust (multiversioned) |
| --- | --- | --- | --- |
| 256 B | 0.13 µs | 0.03 µs | 4.5 µs |
| 4 KB | 2.8 µs | 0.29 µs | 6.6 µs |
| 64 KiB | 43 µs | 4.4 µs | 7.9 µs |
| 1 MiB | 756 µs | 69 µs | 46 µs |

Go SIMD ran about 15 GB/s on that host, and the Rust kernel about 23 GB/s.
Go SIMD wins up to roughly `round trip / (1/15 − 1/23 GB/s)`, about 170 KB
here, and Rust wins above it. Before the Rust kernel dispatched at run time,
it was built for baseline x86-64 (SSE2) and ran 1 MiB in 148 µs, losing to
Go SIMD at every size on this host. If your kernels matter at this level,
see [adoption](adoption.md#4-use-the-handle) for the dispatch pattern.

- **The experiment is an experiment.** Its API can change between releases, and
  its docs list known bugs: reflection calls and SIMD-dependent global
  initializers don't work. Keep SIMD kernels behind the `goexperiment.simd`
  build tag with a scalar fallback, as the benchmark does.

Run it yourself:

```sh
make build
GOEXPERIMENT=simd go test ./bench -run SIMD -bench SumSquares -benchtime=1s -count=6
```

---

## When it is the wrong tool

| Situation | Use instead |
| --- | --- |
| Per-call work under ~10 µs | Pure Go, or raw cgo |
| A data-parallel kernel below the SIMD crossover (~170 KB on the AVX-512 host above) | Pure Go with `simd` (Go 1.27, `GOEXPERIMENT=simd`); see above |
| Concurrency at or below `GOMAXPROCS` | Raw cgo |
| Engine can segfault (`unsafe`, C libs, GPU) | A separate process |
| You need Windows | Not Gusset — it will not compile |
| You want generated types across the boundary | `uniffi-bindgen-go` or Protobuf, *over* Gusset's transport |
| You want a sandbox for untrusted code | WebAssembly (see the measured `Wasm` columns under "The measured numbers": bounded OS threads and near-native integer compute with pooled `wazero` compiler instances, at the cost of per-instance RSS under high concurrency) |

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
