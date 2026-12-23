# Supported platforms

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md)

Gusset supports **linux-gnu, linux-musl, macOS, and Windows (amd64)**. `crates/gusset/src/lib.rs`
fails the build with a named error on any other target, including WebAssembly/WASI
and other unix systems (such as FreeBSD, OpenBSD, or illumos), rather than letting
it fail deep inside `pool::sys` with a pile of missing `libc` symbols. cgo is
required: a Go build with `CGO_ENABLED=0` or any `GOOS` other than `linux`,
`darwin`, and `windows` (including `wasip1` and other unix targets such as
`freebsd`) fails with `gusset requires cgo on a supported target (linux, darwin, windows)`.

## The supported set

| Target | Status | Verified by |
| :--- | :--- | :--- |
| `aarch64-apple-darwin` | supported | `unit`, `soak`, `allocator-api`, `r14`, `adopter` (runtime); `cross` (compile) |
| `x86_64-apple-darwin` | supported | `r14` under Rosetta on the arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-gnu` | supported | `unit`, `race`, `soak`, `cgocheck2`, `memlimit`, `lint`, `bench`, `fuzz`, `r14`, `adopter`, the two floor jobs; nightly `sanitizer` (ASan), `miri`, `hammer`, `hammer-heap` (runtime) |
| `aarch64-unknown-linux-gnu` | supported | `unit` and `r14` on a native arm64 runner (runtime); `cross` (compile) |
| `x86_64-unknown-linux-musl` | supported for what CI checks: a release build, the deep-recursion and thread-cap soak tests, the worker stack-size read-back, and the R14 sealed-staticlib harness. The rest of the Go and Rust suites does not run on musl | `musl` (`TestPitfall_DeepRecursionOnWorkerStack`, `TestPitfall_ThreadCapBoundedSoak`, `worker_stack_is_explicitly_sized_not_inherited`), `r14-musl` (`./tools/gussetseal`, `bench/r14/run.sh`) (runtime); `cross` (compile) |
| `windows/amd64` (`x86_64-pc-windows-gnu`, `x86_64-pc-windows-msvc`) | supported | `unit`, `soak`, `r14`, `cross` |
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

ABI v3 replaces `int32_t pipe_write_fd` in `gusset_handle_open` with
`uintptr_t wake_handle`, keeping the C ABI export surface at 17 symbols while
supporting both Unix file descriptors and Windows `HANDLE` values:

```mermaid
flowchart TD
    subgraph UnixContract ["Unix Architectural Contract (Supported)"]
        UPipe["Completion ring + POSIX pipe doorbell\nReader parks on os.Pipe; worker writes a wake token"]
        USig["sigaltstack (at least 64 KiB per worker)\nGo's handler can run; a stack overflow is still fatal"]
        UStack["pthread_attr_setstacksize\nExplicit 8 MiB worker stack; pthread_getattr_np check"]
        UFd["uintptr_t wake_handle (POSIX fd)\nPassed to gusset_handle_open (ABI v3)"]
    end

    subgraph WindowsContract ["Windows Architectural Contract (Supported)"]
        WPipe["Overlapped Named Pipe + IOCP\nCreateNamedPipeW/CreateFileW with FILE_FLAG_OVERLAPPED; Go netpoller parks without pinning an M"]
        WSig["VEH + SetThreadStackGuarantee\n64 KiB stack guarantee per worker + Vectored Exception Handler"]
        WStack["GetCurrentThreadStackLimits\nExplicit 8 MiB worker stack read-back"]
        WFd["uintptr_t wake_handle (Win32 HANDLE)\nValidated via GetFileType == FILE_TYPE_PIPE (ABI v3)"]
    end

    UPipe --> WPipe
    USig --> WSig
    UStack --> WStack
    UFd --> WFd
```

- **Completion signalling.** Steady-state completions are published into a
  Rust-owned ring that Go polls. On Windows, `wake_windows.go` creates a
  single-instance, non-inheritable overlapped named pipe (`CreateNamedPipeW`
  with `FILE_FLAG_OVERLAPPED | FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS`)
  and wraps the server read end in `os.NewFile` so Go registers it with the
  IOCP netpoller without pinning an OS thread (I4). Rust writes wake tokens and
  spill records with overlapped `WriteFile` in `pool/sys/windows.rs`.
- **Signal and stack-overflow protection.** On Windows, each worker reserves a
  64 KiB stack guarantee via `SetThreadStackGuarantee` and installs a
  process-wide Vectored Exception Handler (`AddVectoredExceptionHandler`) that
  logs `STATUS_STACK_OVERFLOW` before delegating to the host's handler.
  `SIGPIPE` suppression is a no-op because Windows uses `ERROR_BROKEN_PIPE` /
  `ERROR_NO_DATA` return codes.
- **Stack accounting.** `current_thread_stack_size` queries
  `GetCurrentThreadStackLimits` on Windows (`high - low`), reporting the
  explicit 8 MiB worker stack end-to-end.
- **Descriptor ownership.** `gusset_handle_open` takes `uintptr_t wake_handle`
  (ABI v3). On Windows, Rust validates the handle with
  `GetFileType == FILE_TYPE_PIPE` and closes it once via `CloseHandle`.
- **PE/COFF LTO stripping and R14 sealing.** `internal/ltostrip` inspects
  PE/COFF archive members with `debug/pe` and strips `.llvmbc`/`.llvmcmd`
  sections; `tools/gussetseal` implements a `windows` sealing recipe that
  partially links COFF archives, localizes non-prefix globals, renames COMDAT
  and common symbols per engine prefix, and verifies the sealed object with
  `debug/pe`.
