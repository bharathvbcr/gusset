# Fast cancel & abandoned-inline discard (PR #211)

Interleaved A/B recordings collected with `bench/record.sh` (`RECORD_VARIANTS="base=... cand=..."`, 10 rounds, `-benchtime=1s`, alternating variant order per round) comparing `main` (`5248c0e`) against the Go-side cancel and abandoned-inline fast paths (`545cc86`).

Host: Linux x86_64 (`Intel(R) Xeon(R) CPU @ 2.30GHz`, 4 cores), Go 1.27.5, Rust 1.100.1, release profile, >99% CPU idle.

## Results (medians, n=10)

| Benchmark | File | Metric | `base` (`5248c0e`) | `cand` (`545cc86`) | Delta |
| --- | --- | --- | ---: | ---: | ---: |
| `BenchmarkDiscard` | `discard-linux-amd64-ab-2026-12-23.txt` | `allocs/op` | 1 | 0 | **-100.00%** |
| `BenchmarkDiscard` | `discard-linux-amd64-ab-2026-12-23.txt` | `B/op` | 1 | 0 | **-100.00%** |
| `BenchmarkDiscard` | `discard-linux-amd64-ab-2026-12-23.txt` | `ns/op` | 2916.5 | 2901.5 | -0.51% |
| `BenchmarkGussetCallNoop` | `callnoop-linux-amd64-ab-2026-12-23.txt` | `ns/op` | 3477.5 | 3279.0 | -5.71% |
| `BenchmarkGussetCallNoop` | `callnoop-linux-amd64-ab-2026-12-23.txt` | `allocs/op` | 1 | 1 | +0.00% |
| `BenchmarkGussetCallParallel` | `callparallel-linux-amd64-ab-2026-12-23.txt` | `ns/op` | 2725.5 | 2730.5 | +0.18% |
| `BenchmarkGussetCallParallel` | `callparallel-linux-amd64-ab-2026-12-23.txt` | `allocs/op` | 1 | 1 | +0.00% |

Compare with `benchstat`:

```sh
benchstat -col 'variant@(base cand)' bench/results/fast-cancel/discard-linux-amd64-ab-2026-12-23.txt
benchstat -col 'variant@(base cand)' bench/results/fast-cancel/callnoop-linux-amd64-ab-2026-12-23.txt
benchstat -col 'variant@(base cand)' bench/results/fast-cancel/callparallel-linux-amd64-ab-2026-12-23.txt
```
