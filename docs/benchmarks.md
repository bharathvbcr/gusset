# Benchmarks, plotted

[Documentation Hub](README.md) · [Should You Adopt Gusset?](choosing.md) · [Adoption Guide](adoption.md)

Every chart here is drawn by [`tools/benchplot`](../tools/benchplot) from raw
`go test -bench` output committed under [`bench/results/`](../bench/results), and
`make docs-check` fails if a chart and its data disagree. The values are printed
on the charts, so this page carries none of its own.

A file is only charted if it carries the provenance header [`tools/benchrecord`](../tools/benchrecord)
writes: a lock held across the run, one process per arm, CPU idle checked before
and after. `benchplot` refuses a file without one, and refuses a recording whose
arms disagree about how long the same Rust loop takes. This page lists what that
leaves out at the end.

Charts from different hosts are not comparable:

- **darwin/arm64** — Apple M5 Pro, 18 cores. The suite and the crossover and
  thread-pressure files are Go 1.27.2, Rust 1.99.0; the concurrency sweep is
  Go 1.27.1, Rust 1.98.0.
- **linux/amd64 VM** — 4 vCPU Xeon. Its "before" files are the original `main`;
  its "after" files cover the spin-then-park completion path and the certified
  ABI v3 crossover, thread-pressure, micro, and SIMD recordings. Compare a before
  bar with its after bar, never a VM bar with a darwin one.
- **windows/amd64** — `tools/benchrecord` and `tools/benchplot` support a third
  platform directory (`bench/results/windows-amd64/`). Windows charts are drawn
  automatically once recordings from a dedicated Windows host are committed
  there.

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
certified via `tools/benchrecord` and passing the 10% arm calibration tolerance):

![Serial and parallel cost against work size on the Linux VM](img/vm-crossover.svg)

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
transport in its own process. Because Go never destroys an M, a thread count is
only attributable to the first transport sampled in a process; `tools/benchrecord -fresh-process`
runs each sample in a fresh OS process (the certified Linux VM `after` and `rawcgo`
recordings take six independent processes per bar with 95% confidence intervals,
while pre-existing single-run recordings are labelled `(n=1)` on the chart until
re-recorded). Read the chart as "bounded against unbounded": blocking cgo's count
is several times Gusset's regardless of host. The scaling sweep above, with six
samples per level, is the better evidence for the before/after comparison.

![Peak threads at 512 in flight](img/thread-pressure.svg)

## Every benchmark in the tree

| Benchmark | Where it is defined | Chart |
| --- | --- | --- |
| `GussetCallNoop`, `GussetCallParallel`, `GussetSubmitWait`, `GussetBufferLarge`, `GussetBufferLargeZeroCopy`, `ChannelHop` | `bench/bench_test.go` | darwin suite, VM suite. `GussetCallNoop` at GOMAXPROCS 2-8 across three builds: tables only, see below |
| `CrossoverSerial`, `CrossoverParallel` | `bench/seed/go/crossover_test.go` | crossover (darwin), VM crossover (`vm-crossover.svg`) |
| `ThreadScaling` | `bench/seed/go/crossover_test.go` | threads, memory (darwin); threads, memory, wall time (VM) |
| `ThreadPressure` | `bench/seed/go/crossover_test.go` | peak threads at 512 |
| `CgoRustNoop`, `CgoCNoop`, `CgoNoopParallel`, `Batch16/256/4096`, `ChannelHop`, `UnbufferedRoundTrip`, `PureGoLoopItem` | `bench/seed/go/ffi_test.go` | none: certified VM file (`seed-micro.txt`) exists, not plotted in the main gallery |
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

**Archived historical snapshots.** Earlier hand-recorded optimisation-round files
(`inline-*`, `ring-*`, `waitchan-*`, and pre-ring `simd.txt`) were superseded by
the certified recordings and moved to `bench/results/linux-amd64-vm/archive/`.
`simd-sse2.txt`, `simd-native.txt`, `simd-ring-multiversion.txt`, and
`completion-transport.txt` are certified and rendered as generated tables with
95% confidence intervals in [`docs/choosing.md`](choosing.md) and
[`bench/results/linux-amd64-vm/README.md`](../bench/results/linux-amd64-vm/README.md).

**Windows recordings.** `tools/benchrecord` runs natively on Windows (using
`GetSystemTimes` for CPU idle and Win32 file locking) and `tools/benchplot`
automatically generates `windows-crossover.svg`, `windows-threads.svg`,
`windows-memory.svg`, and a Windows bar in `thread-pressure.svg` when certified
recordings are placed in `bench/results/windows-amd64/`. No synthetic or
emulated Windows numbers are committed; record on a dedicated Windows host with:

```powershell
go run ./tools/benchrecord -out bench/results/windows-amd64/transport.txt -count 6 -- ./bench/seed/go "^BenchmarkCrossover"
go run ./tools/benchrecord -out bench/results/windows-amd64/threads-rawcgo.txt -count 6 -fresh-process -- ./bench/seed/go "^BenchmarkThreadPressure/RawCgo$"
go run ./tools/benchrecord -out bench/results/windows-amd64/threads-gusset.txt -count 6 -fresh-process -- ./bench/seed/go "^BenchmarkThreadPressure/Gusset$"
go run ./tools/benchrecord -out bench/results/windows-amd64/scaling-rawcgo.txt -count 6 -- ./bench/seed/go "^BenchmarkThreadScaling/RawCgo$"
go run ./tools/benchrecord -out bench/results/windows-amd64/scaling-gusset.txt -count 6 -- ./bench/seed/go "^BenchmarkThreadScaling/Gusset$"
```

**Never recorded.** `CallNoopBare`/`CallNoopTraced`, the `esc` pair and the r14
host have no committed output at all.

**Candidate and baseline recordings in subdirectories.** Baseline recordings for dispatch, deadlines, Discard and Stats sit under [`bench/results/dispatch/`](../bench/results/dispatch/README.md). Coordination overhead profiling and A/B evaluations for candidates R6, R8, R10, R11 and G6–G8 (with R9 profiles) sit under [`bench/results/gp-feat-001/`](../bench/results/gp-feat-001/README.md); R7's records stay on its archived tip, as that README says. Each directory documents its own methodology and is not part of the main comparison gallery.

To get any of these charted, re-record them through `go run ./tools/benchrecord`
on the host that matters, commit the file, and add the chart to
[`tools/benchplot/gallery.go`](../tools/benchplot/gallery.go).
