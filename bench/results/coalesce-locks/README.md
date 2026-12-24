# Coalesce hot-path locks and proc-aware spin gating (PR #233)

Interleaved A/B benchmark recording comparing `main` (`5248c0e`) against the PR #233 branch (`5605270`) using `bench/record.sh` in alternating variant mode (`base cand` on odd rounds, `cand base` on even rounds; 10 rounds, `-benchtime=1s`, exclusive, 99.26% -> 99.26% CPU idle).

Host: `Intel(R) Xeon(R) CPU @ 2.30GHz` (4 vCPUs), Linux 6.18.65 x86_64, Go 1.27.5, Rust 1.100.1, release profile.

## Command

```sh
RECORD_PKG=./bench/... \
RECORD_VARIANTS="base=/tmp/gusset-main cand=/app/gusset" \
  bench/record.sh bench/results/coalesce-locks/ab-linux-amd64-go1.27.5-rust1.100.1.txt 1s 10 \
    'GussetCallNoop$' 'GussetCallParallel$' 'GussetSubmitWait$'
```

## Results (`benchstat`)

```text
$ benchstat -col 'variant@(base cand)' bench/results/coalesce-locks/ab-linux-amd64-go1.27.5-rust1.100.1.txt
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz
                     │     base     │                cand                 │
                     │    sec/op    │    sec/op     vs base               │
GussetCallNoop-4       3.997µ ± 13%   3.624µ ±  3%       ~ (p=0.481 n=10)
GussetCallParallel-4   2.759µ ± 15%   2.754µ ±  3%       ~ (p=0.896 n=10)
GussetSubmitWait-4     3.753µ ± 10%   3.583µ ± 11%       ~ (p=0.218 n=10)
geomean                3.459µ         3.294µ        -4.76%

                     │    base    │                cand                 │
                     │    B/op    │    B/op     vs base                 │
GussetCallNoop-4       1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetCallParallel-4   1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetSubmitWait-4     1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
geomean                1.000        1.000       +0.00%
¹ all samples are equal

                     │    base    │                cand                 │
                     │ allocs/op  │ allocs/op   vs base                 │
GussetCallNoop-4       1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetCallParallel-4   1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
GussetSubmitWait-4     1.000 ± 0%   1.000 ± 0%       ~ (p=1.000 n=10) ¹
geomean                1.000        1.000       +0.00%
¹ all samples are equal
```
