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

- **darwin/arm64** — Apple M5 Pro, 18 cores. The suite, crossover, and
  thread-pressure files are post-ring recordings (2026-10-10, Go 1.27.2,
  Rust 1.99.0); the concurrency sweep (`scaling-*.txt`) is still from
  2026-09-21 (Go 1.27.1, Rust 1.98.0) and awaiting re-recording on darwin/arm64
  with `make bench-scaling`.
- **linux/amd64 VM** — 4 vCPU Xeon, Go 1.27.1, Rust 1.98.1. Its "before" files
  are the original `main`; its "after" files are the spin-then-park completion
  path. Compare a before bar with its after bar, never a VM bar with a darwin one.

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

The same crossover sweep on a 4-vCPU Linux VM (`linux-amd64-vm/transport-after.txt`),
certified under the same 10% calibration tolerance:

![Serial and parallel cost against work size on the Linux VM](img/vm-crossover.svg)

## Go SIMD against Gusset

`bench/simd_crossover_test.go` compares Go scalar, Go SIMD (`GOEXPERIMENT=simd`),
and Gusset → Rust (multiversioned AVX-512 kernel) on sum-of-squares over bytes.
See [Should you adopt Gusset?](choosing.md#go-simd-changes-the-is-it-worth-rust-question-not-gussets-overhead)
for the generated tables, dispersion ranges, and throughput crossover.

![Go scalar, Go SIMD, and Gusset on the Linux VM](img/vm-simd.svg)

## Threads and memory under concurrency

The failure the library exists to prevent: blocking cgo's thread count tracks
concurrency, Gusset's tracks the pool.

![OS threads on darwin](img/threads.svg)

![Peak resident memory on darwin](img/memory.svg)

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
transport in its own process. Each bar is **one run**, because a thread count is
only attributable to the first transport sampled in a process, so these files are
recorded at `-count=1`. On the VM the "before" run peaks lower than the current
code. One run per bar cannot say whether that is a regression or noise, and
blocking cgo's count is several times either, so read the chart as "bounded
against unbounded", not as a ranking of the two Gusset builds. The scaling sweep
above, with six samples per level, is the better evidence for the before/after
comparison.

![Peak threads at 512 in flight](img/thread-pressure.svg)

## Every benchmark in the tree

| Benchmark | Where it is defined | Chart |
| --- | --- | --- |
| `GussetCallNoop`, `GussetCallParallel`, `GussetSubmitWait`, `GussetBufferLarge`, `GussetBufferLargeZeroCopy`, `ChannelHop` | `bench/bench_test.go` | darwin suite, VM suite. `GussetCallNoop` at GOMAXPROCS 2-8 across three builds: tables only, see below |
| `CrossoverSerial`, `CrossoverParallel` | `bench/seed/go/crossover_test.go` | crossover (darwin), crossover (VM) |
| `ThreadScaling` | `bench/seed/go/crossover_test.go` | threads, memory (darwin); threads, memory, wall time (VM) |
| `ThreadPressure` | `bench/seed/go/crossover_test.go` | peak threads at 512 |
| `CgoRustNoop`, `CgoCNoop`, `CgoNoopParallel`, `Batch16/256/4096`, `ChannelHop`, `UnbufferedRoundTrip`, `PureGoLoopItem` | `bench/seed/go/ffi_test.go` | none: certified VM file (`seed-micro.txt`), reference floor only |
| `SumSquares` (Go scalar, Go SIMD, Gusset) | `bench/simd_crossover_test.go` | VM SIMD chart (`vm-simd.svg`) and generated tables in `docs/choosing.md` |
| `CompletionTransport` (ring against pipe) | `ring_internal_test.go` | none: non-published diagnostic micro-harness |
| `CallNoopBare`, `CallNoopTraced` | `handle_internal_test.go` | none: non-published CI R5 allocation-gate harness (`make alloc-gate`) |
| `Plain`, `NoEscape` | `bench/seed/esc/esc_test.go` | none: non-published diagnostic cgo-escape harness |
| the r14 two-engine host | `bench/r14/` | none: non-published CI R14 sealing correctness harness |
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

**Interleaved A/B files and micro-floor.** `inline-*`, `ring-*`, and
`waitchan-*` in `bench/results/linux-amd64-vm/` carry valid provenance headers
(verified by `tools/internal/benchfile/linux_amd64_vm_test.go`), but interleave
arms across alternating rounds so they are summarized with `benchstat` rather
than plotted by single-writer chart loaders. `seed-micro.txt` passes full
parse and provenance checks and serves as the VM cgo floor reference.

**Non-published diagnostic and CI harnesses.** `CompletionTransport` (internal
ring-vs-pipe diagnostic), `CallNoopBare`/`CallNoopTraced` (enforced on every
CI run by `make alloc-gate`), `bench/seed/esc` (`#cgo noescape` escape
verification), and `bench/r14` (enforced on every CI run by the `r14` job) are
correctness/regression harnesses rather than published performance benchmarks.

**Candidate and baseline recordings in subdirectories.** Baseline recordings for dispatch, deadlines, Discard and Stats sit under [`bench/results/dispatch/`](../bench/results/dispatch/README.md). Coordination overhead profiling and A/B evaluations for candidates R6, R8, R10, R11 and G6–G8 (with R9 profiles) sit under [`bench/results/gp-feat-001/`](../bench/results/gp-feat-001/README.md); R7's records stay on its archived tip, as that README says. Each directory documents its own methodology and is not part of the main comparison gallery.

To get any of these charted, re-record them through `bench/record.sh` on the host
that matters, commit the file, and add the chart to
[`tools/benchplot/gallery.go`](../tools/benchplot/gallery.go). The commands are
under "Reproduce" in the VM README.
