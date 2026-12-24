# Allocator counter sharding (`bench/results/alloc-counters`)

Before/after recordings comparing `main` (`456cf8a`, the 2026-10-27 single-line
`Hot { live, count }` design) against the 64-stripe sharded `Counters` with
`SnapshotCache` (`57068ed`).

All files were recorded by `bench/record.sh` on 2026-12-24 on `linux/amd64`
(Go 1.27.5, Rust 1.100.1, release profile, 4 vCPU, 99%+ idle) from clean
worktrees (`0 tracked path(s) modified`). Each file carries a `# gusset-bench: v1`
provenance header with the commit SHAs, idle readings, and round order.

| File | Recorded by | What it holds |
| --- | --- | --- |
| `bufferallocparallel-linux-amd64-go1.27.5-rust1.100.1-ab.txt` | `bench/record.sh` (`RECORD_VARIANTS`, 10 ABBA rounds, `1s`) | Interleaved A/B of `BenchmarkBufferAllocParallel` (`base` = `456cf8a`, `cand` = `57068ed`) |
| `stats-linux-amd64-go1.27.5-rust1.100.1-ab.txt` | `bench/record.sh` (`RECORD_VARIANTS`, 10 ABBA rounds, `1s`) | Interleaved A/B of `BenchmarkStats` (`base` = `456cf8a`, `cand` = `57068ed`), verifying `SnapshotCache` eliminates the ~135% regression from uncached 64-stripe scanning |
| `gussetcallparallel-linux-amd64-go1.27.5-rust1.100.1-ab.txt` | `bench/record.sh` (`RECORD_VARIANTS`, 10 ABBA rounds, `1s`) | Interleaved A/B of `BenchmarkGussetCallParallel` (`base` = `456cf8a`, `cand` = `57068ed`) |
| `alloc-counters-base-linux-amd64-go1.27.5-rust1.100.1.txt` | `bench/record.sh` (`cargo:gusset/alloc_counters`, 10 rounds) | Rust counter microbenchmark (`count_buffer_alloc` + `count_buffer_dealloc` at 1, 2, 4, 8 threads) on `456cf8a` |
| `alloc-counters-cand-linux-amd64-go1.27.5-rust1.100.1.txt` | `bench/record.sh` (`cargo:gusset/alloc_counters`, 10 rounds) | Rust counter microbenchmark (`count_buffer_alloc` + `count_buffer_dealloc` at 1, 2, 4, 8 threads) on `57068ed` |

## Summarising with `benchstat`

Medians, intervals, and p-values are not copied into prose (R15). Run
`benchstat` over the committed files:

```sh
# Go interleaved A/B comparisons
for f in bench/results/alloc-counters/*-ab.txt; do
  benchstat -col 'variant@(base cand)' "$f"
done

# Rust alloc_counters (separate 10-round recordings; record.sh refuses cargo: arms under RECORD_VARIANTS)
benchstat \
  bench/results/alloc-counters/alloc-counters-base-linux-amd64-go1.27.5-rust1.100.1.txt \
  bench/results/alloc-counters/alloc-counters-cand-linux-amd64-go1.27.5-rust1.100.1.txt
```

Verdicts:

- **`alloc_counters` (Rust):** `threads_1` is `~`; `threads_2`, `threads_4`, and
  `threads_8` are significantly faster, removing the cross-core scaling collapse
  of the single-line counter.
- **`BenchmarkStats` (Go, interleaved):** `~` (0 B/op, 0 allocs/op), confirming
  `SnapshotCache` eliminates the regression seen with an uncached 64-stripe scan.
- **`BenchmarkBufferAllocParallel` and `BenchmarkGussetCallParallel` (Go, interleaved):**
  `~` (bytes and allocs/op unchanged) on this 4-vCPU host, where cgo transitions,
  `posix_memalign`/`free`, and `Handle::buffers` dominate end-to-end buffer
  allocation time.
