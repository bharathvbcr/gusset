# Supported platforms

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md)

Gusset supports **linux-gnu, linux-musl, macOS, and Windows (`x86_64-pc-windows-gnu`)**.
`crates/gusset/src/lib.rs` fails the build with a named error (`gusset supports Linux, macOS, and Windows only`)
on any other target, such as FreeBSD, illumos, or WebAssembly/WASI, rather than letting it fail deep inside
`pool::sys` with missing OS symbols. cgo is required: a Go build with `CGO_ENABLED=0`
or an unsupported `GOOS` (such as `GOOS=freebsd` or `GOOS=wasip1`) fails with
`gusset requires cgo on linux, darwin, or windows; see docs/platforms.md`.

## The supported set

| Target | Status | Verified by |
| :--- | :--- | :--- |
| `aarch64-apple-darwin` | supported | `unit`, `soak`, `allocator-api`, `r14`, `adopter` (runtime); `cross` (compile) |
| `x86_64-apple-darwin` | supported | `r14` under Rosetta on the arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-gnu` | supported | `unit`, `race`, `soak`, `cgocheck2`, `memlimit`, `lint`, `bench`, `fuzz`, `r14`, `adopter`, the two floor jobs; nightly `sanitizer` (ASan), `miri`, `hammer`, `hammer-heap` (runtime) |
| `aarch64-unknown-linux-gnu` | supported | `unit` and `r14` on a native arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-musl` | supported for what CI checks: a release build, the deep-recursion and thread-cap soak tests, the worker stack-size read-back, and the R14 sealed-staticlib harness. The rest of the Go and Rust suites does not run on musl | `musl` (`TestPitfall_DeepRecursionOnWorkerStack`, `TestPitfall_ThreadCapBoundedSoak`, `worker_stack_is_explicitly_sized_not_inherited`), `r14-musl` (`./tools/gussetseal`, `bench/r14/run.sh`) (runtime); `cross` (compile) |
| `x86_64-pc-windows-gnu` | supported (MinGW-w64 toolchain matching Go cgo) | `windows-unit` (`cargo clippy`, `cargo test -p gusset`, `go generate ./internal/ffi`, `go test ./tools/benchrecord/...`, `go test . ./internal/ffi/...`) (runtime); `cross` (compile) |
| `*-pc-windows-msvc` | **not supported for Go cgo** | Go cgo on Windows links with MinGW-w64 GCC; linking a `-msvc` Rust staticlib fails with unresolved CRT/unwind symbols |
| other unix (FreeBSD, OpenBSD, illumos, …) | **not supported** | Rust and Go builds fail with the named error (`cross`) |
| `wasm32-unknown-unknown`, `wasm32-wasip1` | **not supported** | Rust build fails with the named error (`cross`) |
| `GOOS=wasip1 GOARCH=wasm` | **not supported** | Go build fails with the named error (`cross`) |

WebAssembly and WASI targets are out of scope by construction: neither
`wasm32-unknown-unknown` nor WASI provides OS pipes, `sigaltstack`/VEH, or
native worker-thread stack accounting. The [Go 1.28 release notes](https://go.dev/doc/go1.28)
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

## How the Windows port works

Windows (`x86_64-pc-windows-gnu`, ABI v3) implements the same invariants (I1–I6) using Win32 primitives:

```mermaid
flowchart TD
    subgraph UnixContract ["Unix Architectural Contract (Supported)"]
        UPipe["Completion ring + POSIX pipe doorbell\nReader parks on os.Pipe; worker writes a wake token"]
        USig["sigaltstack (at least 64 KiB per worker)\nGo's handler can run; a stack overflow is still fatal"]
        UStack["pthread_attr_setstacksize\nExplicit 8 MiB worker stack; pthread_getattr_np check"]
        UFd["intptr_t File Descriptor\nPassed to gusset_handle_open (ABI v3)"]
    end

    subgraph WindowsContract ["Windows Architectural Contract (Supported, x86_64-pc-windows-gnu)"]
        WPipe["Completion ring + Overlapped Named Pipe (IOCP)\nGo wraps read end via os.NewFile; Rust writes with PIPE_NOWAIT"]
        WSig["SetThreadStackGuarantee (64 KiB) + VEH\nVectored Exception Handler + guard-page reserve per worker"]
        WStack["GetCurrentThreadStackLimits\nExplicit 8 MiB worker stack + limit read-back"]
        WFd["intptr_t Win32 HANDLE\nPassed to gusset_handle_open (ABI v3)"]
    end

    UPipe <--> WPipe
    USig <--> WSig
    UStack <--> WStack
    UFd <--> WFd
```

- **Completion signalling.** Steady-state completions are published into the
  Rust-owned ring that Go polls. For parking, Go creates a unique Win32 named
  pipe with `FILE_FLAG_OVERLAPPED` on the read end and wraps it with
  `os.NewFile` so Go's runtime netpoller parks on IOCP without pinning an OS
  thread (I4). Rust validates the write `HANDLE` (`GetHandleInformation` and
  `GetFileType == FILE_TYPE_PIPE`), sets `PIPE_NOWAIT` via
  `SetNamedPipeHandleState`, and writes wake tokens/records with `WriteFile`.
- **Signal protection.** Each Windows worker thread reserves 64 KiB of stack
  guarantee via `SetThreadStackGuarantee` and installs a process-wide Vectored
  Exception Handler (`AddVectoredExceptionHandler`) for stack-overflow
  protection (I5).
- **Stack accounting.** `current_thread_stack_size` uses
  `GetCurrentThreadStackLimits` on Windows (matching `pthread_get_stacksize_np`
  on darwin and `pthread_getattr_np` on glibc/musl).
- **Descriptor ownership.** ABI v3 widens `gusset_handle_open`'s second
  parameter to `intptr_t completion_handle` (`isize` in Rust), carrying a POSIX
  fd on Unix and a Win32 `HANDLE` on Windows.
