# Supported platforms

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md)

Gusset supports **linux-gnu, linux-musl and macOS**. `crates/gusset/src/lib.rs`
fails the build with a named error on any other target, including Windows,
WebAssembly/WASI, and other unix systems, rather than letting it fail deep
inside `pool::sys` with a pile of missing `libc` symbols. cgo is required: a Go
build with `CGO_ENABLED=0` or any `GOOS` other than `linux` and `darwin`
(including `windows`, `wasip1`, and other unix targets such as `freebsd`) fails
with `gusset requires cgo on a unix target`.

This page exists because the CI matrix used to list a `cross` job covering
`windows/amd64-gnu`, and no such job existed. A documented Windows leg that never
ran is worse than an honest "not supported": it invites an adopter to assume the
completion path works there.

## The supported set

| Target | Status | Verified by |
| :--- | :--- | :--- |
| `aarch64-apple-darwin` | supported | `unit`, `soak`, `allocator-api`, `r14`, `adopter` (runtime); `cross` (compile) |
| `x86_64-apple-darwin` | supported | `r14` under Rosetta on the arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-gnu` | supported | `unit`, `race`, `soak`, `cgocheck2`, `memlimit`, `lint`, `bench`, `fuzz`, `r14`, `adopter`, the two floor jobs; nightly `sanitizer` (ASan), `miri`, `hammer`, `hammer-heap` (runtime) |
| `aarch64-unknown-linux-gnu` | supported | `unit` and `r14` on a native arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-musl` | supported | `musl` (`TestPitfall_DeepRecursionOnWorkerStack`, `TestPitfall_ThreadCapBoundedSoak`, `./tests/panic_zoo/...`, `TestPitfall_HandlePoisoning`, `worker_stack_is_explicitly_sized_not_inherited`, `rust_unwind_reclaim`), `r14-musl` (`./tools/gussetseal`, `bench/r14/run.sh`), `musl-beta` (Rust 1.102 `static-pie` default and `-C target-feature=-crt-static`) on `ubuntu-latest` (runtime); `cross` (compile) |
| `aarch64-unknown-linux-musl` | supported | `musl`, `r14-musl`, `musl-beta` (same suites as `x86_64-unknown-linux-musl`) on native `ubuntu-24.04-arm` (runtime); `cross` (compile) |
| `*-pc-windows-*` | **not supported** | Rust and Go builds fail with a named error (`cross`) |
| other unix (FreeBSD, OpenBSD, illumos, …) | **not supported** | Rust and Go builds fail with the named error (`cross`) |
| `wasm32-unknown-unknown`, `wasm32-wasip1` | **not supported** | Rust build fails with the named error (`cross`) |
| `GOOS=wasip1 GOARCH=wasm` | **not supported** | Go build fails with the named error (`cross`) |

WebAssembly and WASI targets are out of scope by construction: neither
`wasm32-unknown-unknown` nor WASI provides POSIX pipes, `sigaltstack`, or
pthread stack accounting. The [Go 1.28 release notes](https://go.dev/doc/go1.28)
and [Go issue #63131](https://github.com/golang/go/issues/63131) add 32-bit
`GOARCH=wasm32` on `GOOS=wasip1`; that target stays unsupported for the same
reason. See [Why Gusset is Needed](why.md) for the Wasm sandbox fault-domain
trade-off and measured `wazero` comparison.

A job runs only where this table says. In particular macOS does not run
`race`, `cgocheck2`, `memlimit`, `lint` or `bench` (the committed darwin
benchmark file is from a local run), so the full race-detector pass and the
`GOGC=1` pass have no macOS leg. The race detector runs on macOS only in the
`allocator-api` interop stress and the `r14` harness. Job names are those of `.github/workflows/`; the
runner list of each job is the authority if this table lags it.

`make cross` compile-checks the whole set in one command.

## Why musl has its own job

I5 and R8 say heavy Rust work runs on Rust-spawned threads with an explicit 8 MiB
stack, never on the caller's g0 stack. musl's default thread stack is 128 KiB,
against 512 KiB for secondary threads on darwin and, on glibc, whatever
`RLIMIT_STACK` says — commonly 8 MiB. A Rust thread spawned without an explicit
`stack_size` gets Rust's own std default of 2 MiB regardless of platform.

```mermaid
flowchart LR
    subgraph DangerZone ["The 128 KiB Hazard"]
        MuslDefault["musl Default Stack: 128 KiB\n(darwin 512 KiB; glibc per RLIMIT_STACK)"]
        Recursion["Deep Recursion / Native Frames"]
        Crash["Process SIGSEGV\n(musl pthread default exhausted)"]
        MuslDefault --> Recursion --> Crash
    end

    subgraph GussetDefense ["Gusset Stack Hardening (I5, R8)"]
        ExplicitStack["thread::Builder::stack_size(8 MiB)\nExplicit stack sizing on all platforms"]
        SigAlt["sigaltstack: 64 KiB\nAlternate signal stack per worker"]
        ExplicitStack --> SafeRun["Safe Deep Execution\n(musl, glibc, darwin)"]
        SigAlt --> SafeRun
    end

    subgraph DualVerification ["Dual Verification Gate"]
        Probe["pool::sys::current_thread_stack_size\n(Asserts allocated size on every platform)"]
        CIJob["musl Alpine CI Container Job\n(Runs the recursion, soak and read-back tests where OS default is 128 KiB)"]
        SafeRun --> Probe
        SafeRun --> CIJob
    end
```

That difference is the entire reason the rule exists, and it also means a
deep-recursion test on glibc or darwin proves nothing: it passes whether or not
Gusset set the stack size, because the platform default already covers it.

Two things close that gap:

1. **`pool::sys::current_thread_stack_size`** reads the size back off the running
   worker, so `worker_stack_is_explicitly_sized_not_inherited` distinguishes "Gusset
   sized this stack" from "the platform happened to agree" on *every* platform.
   Diagnostic engine mode 8 exposes the same value end to end through the real pool.
2. **The `musl` CI job** runs on both `ubuntu-latest` (`x86_64-unknown-linux-musl`) and `ubuntu-24.04-arm` (`aarch64-unknown-linux-musl`) in a digest-pinned `golang:1.27-alpine` container, executing the deep-recursion and thread-cap soak tests, `./tests/panic_zoo/...`, `TestPitfall_HandlePoisoning`, `worker_stack_is_explicitly_sized_not_inherited`, and `rust_unwind_reclaim` where the OS thread stack default really is 128 KiB.

### musl `static-pie` linkage contract

Rust 1.102 enables `static-pie` by default on all `*-linux-musl` targets while keeping `+crt-static` (so Rust's `std` bundles static `libunwind` inside `libgusset.a`). Because Go cgo binaries on Alpine link dynamically against system musl libraries (`-lpthread -lm -ldl`), `libgusset.a` must remain compatible with both:

- **Default musl linkage (`static-pie` / `+crt-static`)**: Rust emits PIC relocatable objects with bundled `libunwind`. `go generate ./internal/ffi` strips LTO bitcode sections and `tools/gussetseal` partially links and localizes symbols via `ld -r --whole-archive` + `objcopy`.
- **Dynamic musl linkage (`-C target-feature=-crt-static`)**: Rust links against the system dynamic musl libc/unwinder.

The `musl-beta` CI matrix job verifies both linkage modes on `ubuntu-latest` (`x86_64`) and `ubuntu-24.04-arm` (`aarch64`) using the Rust `beta` channel across panic zoo, handle poisoning, deep recursion, worker stack read-back, `rust_unwind_reclaim`, and `tools/gussetseal`.

A worker that ends up with less stack than requested logs it rather than degrading
silently, the same way a failed `sigaltstack` does.

## What a Windows port would have to add

Not a roadmap — a statement of scope, so the cost is visible rather than assumed:

```mermaid
flowchart TD
    subgraph UnixContract ["Unix Architectural Contract (Supported)"]
        UPipe["Completion ring + POSIX pipe doorbell\nReader parks on os.Pipe; worker writes a wake token"]
        USig["sigaltstack (at least 64 KiB per worker)\nGo's handler can run; a stack overflow is still fatal"]
        UStack["pthread_attr_setstacksize\nExplicit 8 MiB worker stack; pthread_getattr_np check"]
        UFd["int32 File Descriptor\nPassed directly to gusset_handle_open"]
    end

    subgraph WindowsGaps ["Windows Gaps & Port Prerequisites (Not Supported)"]
        WPipe["IOCP / Win32 Event Objects\nRequires non-blocking Go runtime poll integration"]
        WSig["Vectored Exception Handling (VEH)\nRequires guard-page stack expansion shims"]
        WStack["GetCurrentThreadStackLimits\nWin32 thread attribute management"]
        WFd["Pointer-Sized HANDLE\nABI breaking change (requires ABI v3 layout)"]
    end

    UPipe -. "Requires rewrite" .-> WPipe
    USig -. "Requires rewrite" .-> WSig
    UStack -. "Requires rewrite" .-> WStack
    UFd -. "Requires rewrite" .-> WFd
```

- **Completion signalling.** Steady-state completions are published into a
  Rust-owned ring that Go polls. Parking still uses a POSIX pipe: the reader
  blocks in the netpoller, and a worker writes one wake token. Windows needs an
  IOCP or event-object equivalent that Go's runtime can wait on without pinning
  an OS thread, which is the property I4 depends on. The ring does not remove
  that wait.
- **Signal protection.** I5 installs a guard-paged `sigaltstack` of at least
  64 KiB per worker, larger when `AT_MINSIGSTKSZ` requires it, so Go's handler
  can run on a Rust thread. A stack overflow is still fatal. Windows has no
  `sigaltstack`; the equivalent is a vectored exception handler plus a guard
  page, with different semantics.
- **Stack accounting.** `current_thread_stack_size` uses
  `pthread_get_stacksize_np` on darwin and `pthread_getattr_np` on glibc/musl.
  Windows would need `GetCurrentThreadStackLimits`.
- **Descriptor ownership.** `gusset_handle_open` takes an `int32` fd. Windows
  handles are pointer-sized, so this would be an ABI break — a new ABI version,
  not an additive change.

Until those exist, the build failing with a named error is the correct behaviour.
