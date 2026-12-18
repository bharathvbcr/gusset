# Supported platforms

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md)

Gusset supports **linux-gnu, linux-musl and macOS**. `crates/gusset/src/lib.rs`
fails the build with a named error on any other target, including Windows and
other unix systems, rather than letting it fail deep inside `pool::sys` with a
pile of missing `libc` symbols. cgo is required: a Go build with `CGO_ENABLED=0`
or `GOOS=windows` fails with `gusset requires cgo on a unix target`.

This page exists because the CI matrix used to list a `cross` job covering
`windows/amd64-gnu`, and no such job existed. A documented Windows leg that never
ran is worse than an honest "not supported": it invites an adopter to assume the
completion path works there.

## The supported set

| Target | Status | Verified by |
| :--- | :--- | :--- |
| `aarch64-apple-darwin` | supported | `unit`, `cgocheck2`, `memlimit`, `soak`, `allocator-api`, `r14`, `adopter` (PR runtime); nightly `race-macos` (`-race` and `GOGC=1`); `cross` (compile) |
| `x86_64-apple-darwin` | supported | `r14` under Rosetta on the arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-gnu` | supported | `unit`, `race`, `soak`, `cgocheck2`, `memlimit`, `lint`, `bench`, `fuzz`, `r14`, `adopter`, the two floor jobs; nightly `sanitizer` (ASan), `miri`, `hammer`, `hammer-heap`, `step5-snippet`, `cargo-fuzz`, `go-fuzz` (runtime) |
| `aarch64-unknown-linux-gnu` | supported | `unit` and `r14` on a native arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-musl` | supported | `musl` (full Rust workspace and Go suites on Go 1.27.5+ Alpine with `GUSSET_REQUIRE_LEAK_PROFILE=1`), `r14-musl` (`./tools/gussetseal`, `bench/r14/run.sh`) (PR runtime); `cross` (compile) |
| `aarch64-unknown-linux-musl` | supported | nightly `musl-arm64` (full Rust workspace and Go suites on native `ubuntu-24.04-arm` Go 1.27.5+ Alpine with `GUSSET_REQUIRE_LEAK_PROFILE=1`) (runtime); `cross` (compile) |
| `*-pc-windows-*` | **not supported** | Rust and Go builds fail with a named error |
| other unix (FreeBSD, OpenBSD, illumos, …) | **not supported** | Rust build fails with the same named error |

A job runs only where this table says. On macOS, PR CI runs `unit`, `cgocheck2`,
`memlimit`, `soak`, `allocator-api`, `r14`, and `adopter`, while the full
`-race` and `GOGC=1` passes run nightly in `race-macos` (macOS does not run
`lint` or PR `bench`; the committed darwin benchmark file is from a local run).
On Linux musl, PR CI runs the full Rust and Go suites on `x86_64-unknown-linux-musl`
(`musl` and `r14-musl`) and compile-checks `aarch64-unknown-linux-musl` (`cross`),
while nightly CI runs the full Rust and Go suites natively on `aarch64-unknown-linux-musl`
(`musl-arm64`). Job names are those of `.github/workflows/`; the runner list of
each job is the authority if this table lags it.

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
2. **The `musl` (PR x86_64) and `musl-arm64` (nightly arm64) CI jobs** run the full Rust workspace and Go test suites on Go 1.27.5+ Alpine where the default thread stack really is 128 KiB and Go's LTO-section rejection gate (`GO-2026-6853`) is active.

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
