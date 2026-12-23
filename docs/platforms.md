# Supported platforms

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md)

Gusset supports **linux-gnu, linux-musl, macOS, and Windows**. `crates/gusset/src/lib.rs`
fails the build with a named error on any other target (WebAssembly/WASI,
FreeBSD, OpenBSD, illumos, …) rather than letting it fail deep inside `pool::sys`
with a pile of missing `libc` symbols. cgo is required on every platform: a Go
build with `CGO_ENABLED=0` or any `GOOS` other than `linux`, `darwin`, and
`windows` (including `wasip1` and other unix targets such as `freebsd`) fails
with `gusset requires cgo on a supported target (linux, darwin, windows); see docs/platforms.md`.

## The supported set

| Target | Status | Verified by |
| :--- | :--- | :--- |
| `aarch64-apple-darwin` | supported | `unit`, `soak`, `allocator-api`, `r14`, `adopter` (runtime); `cross` (compile) |
| `x86_64-apple-darwin` | supported | `r14` under Rosetta on the arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-gnu` | supported | `unit`, `race`, `soak`, `cgocheck2`, `memlimit`, `lint`, `bench`, `fuzz`, `r14`, `adopter`, the two floor jobs; nightly `sanitizer` (ASan), `miri`, `hammer`, `hammer-heap` (runtime) |
| `aarch64-unknown-linux-gnu` | supported | `unit` and `r14` on a native arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-musl` | supported for what CI checks: a release build, the deep-recursion and thread-cap soak tests, the worker stack-size read-back, and the R14 sealed-staticlib harness. The rest of the Go and Rust suites does not run on musl | `musl` (`TestPitfall_DeepRecursionOnWorkerStack`, `TestPitfall_ThreadCapBoundedSoak`, `worker_stack_is_explicitly_sized_not_inherited`), `r14-musl` (`./tools/gussetseal`, `bench/r14/run.sh`) (runtime); `cross` (compile) |
| `x86_64-pc-windows-gnu`, `x86_64-pc-windows-msvc` | supported (ABI v3, loopback TCP wake socket; R14 multi-engine COFF archive sealing in `tools/gussetseal` is deferred) | `cross` (compile) |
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
2. **The `musl` CI job** runs two pitfall tests and the stack read-back where the default really is 128 KiB. It does not run the whole suite there.

A worker that ends up with less stack than requested logs it rather than degrading
silently, the same way a failed `sigaltstack` does.

## Windows architecture (ABI v3)

Windows (`x86_64-pc-windows-gnu` and `x86_64-pc-windows-msvc`) is supported on
ABI version 3 without adding any new C ABI exports (still strictly 17) or any
external Rust/Go dependencies:

```mermaid
flowchart TD
    subgraph UnixContract ["Unix Contract (Linux glibc/musl, macOS)"]
        UPipe["Completion ring + POSIX pipe doorbell\nReader parks on os.Pipe; worker writes a wake token"]
        USig["sigaltstack (at least 64 KiB per worker)\nGo's handler can run; stack overflow is still fatal"]
        UStack["pthread_attr_setstacksize\nExplicit 8 MiB worker stack; pthread_getattr_np / pthread_get_stacksize_np"]
        UFd["uintptr_t wake_handle\nCarries non-negative POSIX int32 fd"]
    end

    subgraph WindowsContract ["Windows Contract (ABI v3)"]
        WPipe["Completion ring + loopback TCP doorbell (127.0.0.1:0)\nReader parks on *net.TCPConn (IOCP); worker wakes with Winsock send"]
        WSig["SetThreadStackGuarantee(64 KiB) + VEH\nReserves guard space for stack-overflow reporting; overflow is still fatal"]
        WStack["GetCurrentThreadStackLimits\nExplicit 8 MiB worker stack verified on every worker"]
        WFd["uintptr_t wake_handle\nCarries duplicated non-inheritable Winsock SOCKET"]
    end
```

- **Completion signalling.** Steady-state completions are published into the
  Rust-owned ring that Go polls. When the reader parks, Windows uses a
  per-handle loopback TCP socket pair (`127.0.0.1:0`, `TCP_NODELAY`,
  `SO_LINGER(0)`): Go verifies the accepted peer address matches the dialer's
  local address, duplicates the write `SOCKET` with `WSADuplicateSocketW` /
  `WSASocketW` (`WSA_FLAG_NO_HANDLE_INHERIT`) for Rust ownership, and parks the
  dispatch goroutine on `*net.TCPConn` in Go's IOCP netpoller without pinning an
  OS thread (preserving I4 and R13). Rust workers wake the reader with
  non-blocking Winsock `send`.
- **Signal / stack-overflow protection.** Windows has no `sigaltstack`. Each
  worker reserves 64 KiB via `SetThreadStackGuarantee` and Gusset installs a
  process-wide Vectored Exception Handler (VEH) once so `EXCEPTION_STACK_OVERFLOW`
  has reserved stack space to run before terminating the process.
- **Stack accounting.** `current_thread_stack_size` uses
  `GetCurrentThreadStackLimits` on Windows (`pthread_get_stacksize_np` on
  darwin, `pthread_getattr_np` on glibc/musl).
- **Descriptor ownership.** ABI v3 widens `gusset_handle_open`'s wake handle
  parameter from `int32_t` to `uintptr_t` (`WakeHandle = usize` in Rust) so
  pointer-sized Windows `SOCKET` handles pass without truncation while Unix
  continues passing non-negative file descriptors on `os.Pipe`.
- **LTO bitcode stripping & R14 sealing.** `internal/ltostrip` parses PE/COFF
  archive members via `debug/pe` and strips `.llvmbc` / `.llvmcmd` sections
  while verifying that defined global symbols are unchanged. Multi-engine COFF
  staticlib sealing (`tools/gussetseal`, R14) on Windows is deferred.

> **Operator warning (restricted enterprise Windows hosts):** On Windows, each
> open `gusset.Handle` establishes a local TCP connection on `127.0.0.1`
> (ephemeral port `127.0.0.1:0`, peer-verified on accept) for IOCP completion
> wakeups. Host firewalls, endpoint detection and response (EDR) agents, or
> sandbox policies that block local loopback TCP sockets will cause `gusset.Open`
> to fail; ensure `127.0.0.1` loopback self-connections are permitted for the
> host process.
