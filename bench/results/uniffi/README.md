# UniFFI Gusset Backend Benchmarks

Recorded via `bench/record.sh` (`-count=10`, exclusive, 99.01% -> 99.50% CPU idle)
in `bench/results/uniffi/linux-amd64-go1.27.0-rust1.100.1.txt`.

Compares the generated `uniffi-bindgen-go-gusset` typed Go client
(`TransformText` over adaptive `GussetTransport` + `gusset-uniffi-bridge` with
`BufferAlloc` responses) against raw `Handle.Call` (64 B, 4 KiB) and manual
zero-copy `Handle.CallBuffer` (64 KiB, 1 MiB) on the same release umbrella
`libgusset.a`.

## `benchstat` Summary

```text
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go
cpu: Intel(R) Xeon(R) CPU @ 2.30GHz

Benchmark                  sec/op          B/s              B/op        allocs/op
RawCall_64B-4              5.135µ ±  8%    11.89Mi ±  8%    64.00 ± 0%  1.000 ± 0%
UniFFIGusset_64B-4         6.435µ ±  6%    9.489Mi ±  6%    248.0 ± 0%  4.000 ± 0%
RawCall_4KiB-4             12.54µ ±  7%    311.6Mi ±  7%    4.000Ki ±0% 1.000 ± 0%
UniFFIGusset_4KiB-4        26.81µ ±  7%    145.7Mi ±  8%    13.52Ki ±0% 4.000 ± 0%
ManualCallBuffer_64KiB-4   16.41µ ±  6%    3.721Gi ±  6%    136.0 ± 0%  3.000 ± 0%
UniFFIGusset_64KiB-4       198.6µ ±  3%    314.7Mi ±  3%    208.3Ki ±0% 10.00 ± 0%
ManualCallBuffer_1MiB-4    275.4µ ± 10%    3.546Gi ±  9%    136.0 ± 0%  3.000 ± 0%
UniFFIGusset_1MiB-4        6.649m ± 28%    150.5Mi ± 40%    3.016Mi ±0% 10.00 ± 0%
```

## Copy Overhead & Memory Accounting Notes

- **Inline path (`<= 4 KiB`)**: `UniFFIGusset_64B` adds ~1.3 µs and 3 Go
  allocations (request `RustBufferWriter`, response `[]byte`, Go `string`, and
  response struct) over raw `Handle.Call`.
- **Promoted buffer path (`> 4 KiB`)**: `GussetTransport.Call` transparently
  promotes payloads above 4096 bytes to `Handle.NewBuffer` + `Handle.CallBuffer`
  and frees both Rust buffers before returning (`Stats().LiveBytes == 0`). The
  extra `~3x` payload `B/op` (`208 KiB` for 64 KiB, `3.02 MiB` for 1 MiB) comes
  from UniFFI `RustBuffer` marshaling on the Go heap (`RustBufferWriter`,
  defensive copy out of `Buffer.Bytes()` before `Free()` per I1/R6, and
  converting the UTF-8 validated bytes into an immutable Go `string`), plus
  UTF-8 validation on Rust. Callers that need zero-copy throughput at 1 MiB
  without Go `string` immutability copies can invoke `Handle.CallBuffer`
  directly.
- **Reproduce**: `make bench-uniffi`
