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

(At high concurrency Gusset still pays a wall-clock cost on the committed
darwin recording: at 2048 in-flight calls Gusset's median is **962.2 ms**
against blocking cgo's **874.5 ms** (**+10.0%** slower), with **3.27×** wider
spread — IQR **34.6 ms** vs **10.6 ms**, `n=6` per arm. On the 4-vCPU Linux VM,
Gusset also uses **+5.6% to +23.4%** more peak RSS than blocking cgo across all
concurrency levels, reaching **20.1 MiB** vs **16.3 MiB** at 2048 calls. You
adopt Gusset for the thread bound and cancellable callers, not for speed or
RAM savings.)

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
Go is cheaper than either, because it has no boundary to cross. The recording
has no pure-Go arm, so that is an inference from the noop row, not a measured
line. Gusset sets no target ratio to raw cgo on small calls: it caps overhead
rather than removing it, and this page reports where the measured line falls
instead of claiming it clears a bar.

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

**Cost per call, by how much work the call does.** Both transports run a byte-identical Rust loop, so the difference is transport alone. Cells show median ± 95% CI half-width and sample count.

| work per call | cgo, serial | Gusset, serial | ratio | cgo, 18 goroutines | Gusset, 18 goroutines | ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 16.27 ns ± 2.6% (n=10) | 1.34 µs ± 2.7% (n=10) | 82.2× | 1.52 ns ± 7.7% (n=10) | 2.66 µs ± 5.0% (n=10) | 1743× |
| 718 ns | 702.15 ns ± 0.55% (n=10) | 2.17 µs ± 28% (n=10) | 3.09× | 44.94 ns ± 6.4% (n=10) | 2.73 µs ± 6.6% (n=10) | 60.8× |
| 7 µs | 7.29 µs ± 5.8% (n=10) | 9.04 µs ± 3.0% (n=10) | 1.24× | 495.15 ns ± 9.4% (n=10) | 3.00 µs ± 2.5% (n=10) | 6.06× |
| 72 µs | 75.24 µs ± 6.2% (n=10) | 79.53 µs ± 6.2% (n=10) | 1.06× | 4.49 µs ± 4.3% (n=10) | 5.18 µs ± 4.7% (n=10) | 1.15× |
| 720 µs | 724.30 µs ± 2.8% (n=10) | 738.11 µs ± 1.2% (n=10) | 1.02× | 45.90 µs ± 5.0% (n=10) | 47.18 µs ± 4.0% (n=10) | 1.03× |

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 7 µs (1.24×); not at 718 ns (3.09×) | from 72 µs (1.06×); not at 7 µs (1.24×) | none of the 5 arms |
| 18 goroutines | from 72 µs (1.15×); not at 7 µs (6.06×) | from 720 µs (1.03×); not at 72 µs (1.15×) | none of the 5 arms |

The arms recorded are noop, 718 ns, 7 µs, 72 µs and 720 µs, 10 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency.** Medians, IQR, 95% CI, and sample counts over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, Gusset | peak RSS, cgo | peak RSS, Gusset | wall clock, cgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 28 (IQR 15, 95% CI 26–41, n=6) | 11 (IQR 0, 95% CI 11–11, n=6) | 11.4 MiB (IQR 1.3, 95% CI 10.0–12.6, n=6) | 10.7 MiB (IQR 0.8, 95% CI 10.1–11.4, n=6) | 15.6 ms (IQR 3.2 ms, 95% CI 14.7 ms–19.0 ms, n=6) | 15.4 ms (IQR 1.6 ms, 95% CI 14.7 ms–17.3 ms, n=6) |
| 128 | 90 (IQR 0, 95% CI 67–90, n=6) | 15 (IQR 0, 95% CI 13–15, n=6) | 16.9 MiB (IQR 0.7, 95% CI 14.3–17.6, n=6) | 13.7 MiB (IQR 1.0, 95% CI 12.3–14.3, n=6) | 58.1 ms (IQR 4.4 ms, 95% CI 55.7 ms–65.6 ms, n=6) | 59.2 ms (IQR 267.29 µs, 95% CI 58.9 ms–66.3 ms, n=6) |
| 512 | 178 (IQR 0, 95% CI 178–178, n=6) | 21 (IQR 0, 95% CI 21–21, n=6) | 24.3 MiB (IQR 0.9, 95% CI 22.9–24.8, n=6) | 18.3 MiB (IQR 0.8, 95% CI 16.9–18.8, n=6) | 220.3 ms (IQR 3.7 ms, 95% CI 216.2 ms–223.2 ms, n=6) | 234.1 ms (IQR 3.3 ms, 95% CI 229.2 ms–239.7 ms, n=6) |
| 2048 | 255 (IQR 0, 95% CI 255–255, n=6) | 21 (IQR 0, 95% CI 21–21, n=6) | 33.4 MiB (IQR 1.4, 95% CI 31.2–34.6, n=6) | 24.4 MiB (IQR 0.6, 95% CI 23.6–24.6, n=6) | 874.5 ms (IQR 10.6 ms, 95% CI 869.0 ms–891.2 ms, n=6) | 962.2 ms (IQR 34.6 ms, 95% CI 910.7 ms–982.3 ms, n=6) |

At **2048 in-flight calls** (`n=6` per arm), Gusset's median wall clock is **962.2 ms** vs blocking cgo's **874.5 ms** (**+10.0%** slower; IQR **34.6 ms** vs **10.6 ms**, **3.27×** wider).

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **14.2 GiB** for blocking cgo and **643 MiB** for Gusset, over 226 and 10 extra OS threads — **64 MiB and 64 MiB per thread** respectively.
<!-- BENCHPLOT:END -->

Two things to read off the concurrency table. Blocking cgo's thread count tracks
concurrency; Gusset's tracks its pool, which is why the 2048 row costs Gusset
far fewer peak threads than it costs blocking cgo. Read both counts off that
row of the table; they are not typed here.

The wall-clock columns show a real cost at high concurrency in the committed
darwin recording: at 2048 in-flight calls (`n=6` per arm), Gusset's median is
**962.2 ms** vs blocking cgo's **874.5 ms** (**+10.0%** slower), and Gusset's
IQR is **34.6 ms** vs blocking cgo's **10.6 ms** (**3.27×** wider). At lower
concurrency (32–128 calls) the 95% confidence intervals overlap; by 512–2048
calls they separate in blocking cgo's favour.

So do not expect a wall-clock win from the thread bound. The reason to choose
Gusset is the thread column, where blocking cgo tracks your concurrency and
Gusset tracks your pool. On the 4-vCPU Linux VM
([`bench/results/linux-amd64-vm/README.md`](../bench/results/linux-amd64-vm/README.md)),
the same trade-off holds: Gusset bounds threads (11 vs 47) at the cost of
+2.2% to +7.4% wall clock and **+5.6% to +23.4%** higher peak RSS (**20.1 MiB**
vs **16.3 MiB** at 2048 calls).

Thread high-water marks and RSS also move between platforms and recordings, so
read the spread and confidence intervals in each cell rather than relying on a
single point estimate.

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

At 2048 in-flight calls on darwin, Gusset is **+10.0%** slower (**962.2 ms** vs
**874.5 ms**) with **3.27×** wider IQR (**34.6 ms** vs **10.6 ms**), so you do
not save compute instances. On peak RSS the direction depends on the platform:
on darwin Gusset uses ~9 MiB less at 2048 calls (`24.4 MiB` vs `33.4 MiB`),
while on the 4-vCPU Linux VM Gusset loses on peak RSS at every concurrency
level by **+5.6% to +23.4%** (**20.1 MiB** vs **16.3 MiB** at 2048 calls; see
[`bench/results/linux-amd64-vm/README.md`](../bench/results/linux-amd64-vm/README.md)).
There is no line in a cloud bill that shrinks because you adopted Gusset. If
someone shows you a business case built on RAM savings, check which quantity
they measured: a per-thread stack figure estimates *reserved address space*,
and address space is not memory. The resident figure is the one your container
limit enforces, and on Linux Gusset costs more of it, not less.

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
a serialisation and transport cost to *every* call forever, where Gusset adds
tens of microseconds. If Gusset removes the reason to build that sidecar, that
is the largest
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
The two tables in this section are generated by `tools/benchplot` from
`bench/results/linux-amd64-vm/simd.txt` and
`bench/results/linux-amd64-vm/simd-ring-multiversion.txt`, and `make docs-check`
fails if either drifts from its raw file. A no-op Gusset round trip costs about
10 µs on that VM:

<!-- BENCHPLOT-SIMD:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot) from bench/results/linux-amd64-vm/simd.txt. Do not edit by hand. -->

| Input | Go scalar | Go SIMD | Gusset → Rust (chunked kernel) |
| --- | ---: | ---: | ---: |
| 256 B | 177.05 ns (IQR 16.90 ns, 95% CI 166.90 ns–193.50 ns, n=6) | 66.20 ns (IQR 3.56 ns, 95% CI 62.88 ns–67.32 ns, n=6) | 10.51 µs (IQR 322.00 ns, 95% CI 10.37 µs–10.78 µs, n=6) |
| 4 KB | 2.67 µs (IQR 208.00 ns, 95% CI 2.50 µs–2.77 µs, n=6) | 858.05 ns (IQR 18.30 ns, 95% CI 836.40 ns–943.90 ns, n=6) | 11.61 µs (IQR 957.00 ns, 95% CI 10.38 µs–12.58 µs, n=6) |
| 64 KiB | 42.28 µs (IQR 607.00 ns, 95% CI 41.43 µs–43.28 µs, n=6) | 13.90 µs (IQR 1.93 µs, 95% CI 13.38 µs–16.59 µs, n=6) | 20.07 µs (IQR 642.00 ns, 95% CI 18.75 µs–20.65 µs, n=6) |
| 1 MiB | 724.47 µs (IQR 85.52 µs, 95% CI 664.53 µs–821.67 µs, n=6) | 241.51 µs (IQR 15.69 µs, 95% CI 231.41 µs–252.78 µs, n=6) | 150.72 µs (IQR 7.85 µs, 95% CI 148.57 µs–158.60 µs, n=6) |
<!-- BENCHPLOT-SIMD:END -->

- **For vectorizable kernels, try Go SIMD first.** It ran about 3× faster than
  scalar Go at every size. Below roughly `round trip × 4 GB/s` of input, about
  100 KB here, it wins outright, because there is no boundary to cross.
- **Rust still wins on throughput once the kernel vectorizes.** In
  `bench/results/linux-amd64-vm/simd.txt`, the chunked Rust kernel ran at about
  7 GB/s against Go SIMD's 4 GB/s (1 MiB over the medians above, 150.7 µs and
  241.5 µs), winning at 1 MiB. That required moving `ctx.check()` out of the
  inner loop to once per 4 KiB chunk so LLVM can vectorize the loop; see
  [adoption](adoption.md#4-use-the-handle) for the chunked pattern.

The table above was measured before the completion ring and before the Rust
kernel picked its vector width at run time. Both changed the answer. On a
later 4-vCPU container (Xeon with AVX-512BW and VBMI), the round trip is
about 4 µs, and the kernel compiles to AVX-512 at run time
(`bench/results/linux-amd64-vm/simd-ring-multiversion.txt`, median of 6):

<!-- BENCHPLOT-SIMD-MV:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot) from bench/results/linux-amd64-vm/simd-ring-multiversion.txt. Do not edit by hand. -->

| Input | Go scalar | Go SIMD | Gusset → Rust (multiversioned) |
| --- | ---: | ---: | ---: |
| 256 B | 128.45 ns (IQR 5.30 ns, 95% CI 127.30 ns–136.40 ns, n=6) | 25.03 ns (IQR 1.46 ns, 95% CI 23.84 ns–28.96 ns, n=6) | 4.51 µs (IQR 210.00 ns, 95% CI 4.16 µs–4.54 µs, n=6) |
| 4 KB | 2.78 µs (IQR 126.00 ns, 95% CI 2.69 µs–3.02 µs, n=6) | 287.70 ns (IQR 18.30 ns, 95% CI 275.70 ns–305.30 ns, n=6) | 6.61 µs (IQR 395.00 ns, 95% CI 6.23 µs–7.34 µs, n=6) |
| 64 KiB | 43.22 µs (IQR 2.67 µs, 95% CI 40.78 µs–46.02 µs, n=6) | 4.36 µs (IQR 224.00 ns, 95% CI 4.28 µs–4.84 µs, n=6) | 7.90 µs (IQR 140.00 ns, 95% CI 7.70 µs–8.07 µs, n=6) |
| 1 MiB | 755.84 µs (IQR 41.36 µs, 95% CI 736.99 µs–791.22 µs, n=6) | 69.44 µs (IQR 2.59 µs, 95% CI 68.05 µs–71.23 µs, n=6) | 45.97 µs (IQR 2.32 µs, 95% CI 44.83 µs–55.56 µs, n=6) |
<!-- BENCHPLOT-SIMD-MV:END -->

In `bench/results/linux-amd64-vm/simd-ring-multiversion.txt`, Go SIMD ran about
15 GB/s on that host, and the multiversioned Rust kernel about 23 GB/s. Go SIMD
wins up to roughly `round trip / (1/15 − 1/23 GB/s)`, about 170 KB here, and
Rust wins above it. Runtime target-feature dispatch is what lets a portable
binary reach AVX-512BW throughput on this host; if your kernels matter at this
level, see [adoption](adoption.md#4-use-the-handle) for the dispatch pattern.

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
| You want a sandbox for untrusted code | WebAssembly (an in-process fault domain, at a cost in native speed that depends on the runtime and workload) |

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
