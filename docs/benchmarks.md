# Benchmarks, plotted

[Documentation Hub](README.md) · [Should You Adopt Gusset?](choosing.md) · [Adoption Guide](adoption.md)

Every chart here is drawn by [`tools/benchplot`](../tools/benchplot) from raw
`go test -bench` output committed under [`bench/results/`](../bench/results), and
`make docs-check` fails if a chart and its data disagree. The values are printed
on the charts, so this page carries none of its own.

A file is only charted if it carries the provenance header `bench/record.sh`
writes: a lock held across the run, one process per arm, CPU idle checked before
and after. `benchplot` refuses a file without one, and refuses a recording whose
arms disagree about how long the same Rust loop takes. This page lists what that
leaves out at the end.

Two hosts are recorded, and charts from different hosts are not comparable:

- **darwin/arm64** — Apple M5 Pro, 18 cores, Go 1.27.2, Rust 1.99.0 (`bench/results/darwin-arm64-*.txt`, Gusset's own suite).
- **linux/amd64** — 4 vCPU Intel Xeon, Go 1.27.0, Rust 1.100.1 (`bench/results/crossover/` and `bench/results/isolate/`: the crossover, concurrency scaling, thread-pressure, and out-of-process pipe IPC baselines, including `PureGo` and `BoundedCgo`).
- **linux/amd64 VM** — 4 vCPU Xeon, Go 1.27.1, Rust 1.98.1 (`bench/results/linux-amd64-vm/`). Its "before" files
  are the original `main`; its "after" files are the spin-then-park completion
  path. Compare a before bar with its after bar, never a VM bar with another host's.

## Gusset's own suite

Six benchmarks from [`bench/bench_test.go`](../bench/bench_test.go): a no-op
`Call`, a parallel `Call`, `Submit` + `Wait`, a 64 KiB result by copy and by
zero-copy, and a pure-Go channel hop as the floor.

![Gusset's suite on darwin](img/darwin-suite.svg)

The same suite on the Linux VM, before and after the completion-path work. On a
virtualized host the cost of the old path was thread wake-ups, which is why the
serial rows moved the most.

![Gusset's suite on the Linux VM, before and after](img/vm-suite.svg)

## Against one blocking cgo call per request

The crossover sweep: the same Rust loop behind both transports, so the only
difference is transport. See [Should you adopt Gusset?](choosing.md) for how to
read it.

![Serial and parallel cost against work size](img/crossover.svg)

The same crossover sweep on the 4-vCPU Linux VM (`bench/results/linux-amd64-vm/transport-after.txt`,
certified via `bench/record.sh` and passing the 10% arm calibration tolerance):

![Serial and parallel cost against work size on the Linux VM](img/vm-crossover.svg)

## Threads and memory under concurrency

The failure the library exists to prevent: unbounded blocking cgo's thread
count tracks concurrency, while semaphore-bounded cgo (`BoundedCgo`) and
Gusset track the pool.

![OS threads under concurrent calls](img/threads.svg)

![Peak resident memory under concurrent calls](img/memory.svg)

The same sweep on the Linux VM. The thread bound is there too, and its cost in
wall time is the next chart.

![OS threads on the Linux VM](img/vm-threads.svg)

![Peak resident memory on the Linux VM](img/vm-memory.svg)

Wall time for one batch, blocking cgo against Gusset before and after the
completion-path work. The two Gusset bars should match: that path changed
latency, not what the thread bound costs.

![Wall time for a batch on the Linux VM](img/vm-scaling-time.svg)

In that sweep the "before" Gusset run peaks one thread lower than "after", and
that difference is consistent across its six samples per level and does not move
with concurrency. The recordings do not say why, and this page does not guess.

`ThreadPressure` is the single-point version: 512 calls in flight at once, each
transport in its own process. `make bench-crossover` runs `PRESSURE_COUNT`
(default 6) isolated `-count=1` processes per transport via
`RECORD_ISOLATE_REPS=1` so Go's non-shrinking OS thread pool never leaks threads
between repetitions while still recording repeat-run spread. Pre-existing
single-run recordings are labelled `(n=1)` on the chart until re-recorded. On
the VM the committed "before" run peaks lower than the current code; one run per
bar (`n=1`) cannot say whether that is a regression or noise, and blocking cgo's
count is several times either, so read the chart as "bounded against unbounded",
not as a ranking of the two Gusset builds. The scaling sweep above, with six
samples per level, is the better evidence for the before/after comparison.

![Peak threads at 512 in flight](img/thread-pressure.svg)

## Out-of-process pipe IPC (`internal/isolate`)

Measured pipe round-trip and restart costs from
[`internal/isolate/bench_internal_test.go`](../internal/isolate/bench_internal_test.go),
recorded with `make bench-isolate` into [`bench/results/isolate/`](../bench/results/isolate/).
See [Gusset in the other apps](integrations.md) for the `benchstat` table and
how these figures apply to `CGO_ENABLED=0` services.

![Out-of-process pipe IPC latency](img/isolate-ipc.svg)

## Every benchmark in the tree

| Benchmark | Where it is defined | Chart |
| --- | --- | --- |
| `GussetCallNoop`, `GussetCallParallel`, `GussetSubmitWait`, `GussetBufferLarge`, `GussetBufferLargeZeroCopy`, `ChannelHop` | `bench/bench_test.go` | darwin suite, VM suite. `GussetCallNoop` at GOMAXPROCS 2-8 across three builds: tables only, see below |
| `CrossoverSerial`, `CrossoverParallel` (`PureGo`, `RawCgo`, `Gusset`) | `bench/seed/go/crossover_test.go` | crossover (`bench/results/crossover/`), crossover (VM) |
| `ThreadScaling` (`RawCgo`, `BoundedCgo`, `Gusset`) | `bench/seed/go/crossover_test.go` | threads, memory (`bench/results/crossover/`); threads, memory, wall time (VM) |
| `ThreadPressure` (`RawCgo`, `BoundedCgo`, `Gusset`) | `bench/seed/go/crossover_test.go` | peak threads at 512 |
| `ProcCallEcho`, `SupervisorCallEcho`, `SupervisorRestart` | `internal/isolate/bench_internal_test.go` | isolate IPC (`bench/results/isolate/`); `benchstat` table in `docs/integrations.md` |
| `CgoRustNoop`, `CgoCNoop`, `CgoNoopParallel`, `Batch16/256/4096`, `ChannelHop`, `UnbufferedRoundTrip`, `PureGoLoopItem` | `bench/seed/go/ffi_test.go` | none: not charted |
| `SumSquares` (Go scalar, Go SIMD, GussetCopy, GussetZeroCopy) | `bench/simd_crossover_test.go` | generated tables in `docs/choosing.md` and `bench/results/linux-amd64-vm/README.md` (`simd-sse2.txt`, `simd-native.txt`, `simd-ring-multiversion.txt`) |
| `CompletionTransport` (ring against pipe) | `ring_internal_test.go` | generated table in `bench/results/linux-amd64-vm/README.md` (`completion-transport.txt`) |
| `CallNoopBare`, `CallNoopTraced` | `handle_internal_test.go` | none: no committed results file |
| `Plain`, `NoEscape` | `bench/seed/esc/esc_test.go` | none: no committed results file |
| the r14 two-engine host | `bench/r14/` | none: no committed results file |
| `DeadlineExpiry`, `DeadlineInFlight`, `Discard`, `Stats` | `bench/dispatch_test.go` | none: baseline recorded under `bench/results/dispatch/` |
| `GussetCallResult`, `GussetSubmitWaitResult`, `GussetWaitBufferResultSize` | `bench/result_size_test.go` | none: the g7 and r8 A/B records under `bench/results/gp-feat-001/` cover these sizes |
| `GussetWaitBuffer` | `bench/waitbuffer_test.go` | none: the g7 A/B record under `bench/results/gp-feat-001/` |
| `BufferAllocParallel` | `bench/alloc_counters_test.go` | none: recorded under `bench/results/gp-feat-001/r10-*` |
| Cargo `dispatch` (`diagnostic_opcode0`, etc.) | `crates/gusset/benches/dispatch.rs` | none: cargo benchmark recorded under `bench/results/dispatch/` |
| Cargo `alloc_counters` | `crates/gusset/benches/alloc_counters.rs` | none: no committed cargo results file; the Go A/B is `bench/results/gp-feat-001/r10-*` |

## What is not charted, and why

**Refused by a check: `handoff-gomaxprocs/crossover-serial-*.txt`.** Serial
`CrossoverSerial/Gusset` at GOMAXPROCS 2, 3, 4 and 8 for three builds, recorded
in 30 interleaved processes. Each process calibrates its own job time into the
name, which wobbles by a microsecond between them (`10000it-6us`,
`10000it-7us`), so `tools/internal/benchfile` reads the arm as uneven. The rows
pair once that part of the name is stripped, and
[`bench/results/handoff-gomaxprocs/README.md`](../bench/results/handoff-gomaxprocs/README.md)
gives the command and the benchstat tables. Its sibling
`serial-call-*.txt` passes every check; neither is charted yet, because the
gallery has no chart for one benchmark across builds and GOMAXPROCS values.

**Not charted (tables only).** `inline-*`, `ring-*`, `waitchan-*`, and
`seed-micro.txt` in `bench/results/linux-amd64-vm/` carry historical VM round
tables rather than gallery SVGs. `simd-sse2.txt`, `simd-native.txt`,
`simd-ring-multiversion.txt`, and `completion-transport.txt` are certified via
`bench/record.sh` and rendered as generated tables with 95% confidence intervals
in [`docs/choosing.md`](choosing.md) and
[`bench/results/linux-amd64-vm/README.md`](../bench/results/linux-amd64-vm/README.md).

**Never recorded.** `CallNoopBare`/`CallNoopTraced`, the `esc` pair and the r14
host have no committed output at all.

**Candidate and baseline recordings in subdirectories.** Baseline recordings for dispatch, deadlines, Discard and Stats sit under [`bench/results/dispatch/`](../bench/results/dispatch/README.md). Coordination overhead profiling and A/B evaluations for candidates R6, R8, R10, R11 and G6–G8 (with R9 profiles) sit under [`bench/results/gp-feat-001/`](../bench/results/gp-feat-001/README.md); R7's records stay on its archived tip, as that README says. Each directory documents its own methodology and is not part of the main comparison gallery.

To get any of these charted, re-record them through `bench/record.sh` on the host
that matters, commit the file, and add the chart to
[`tools/benchplot/gallery.go`](../tools/benchplot/gallery.go). The commands are
under "Reproduce" in the VM README.
