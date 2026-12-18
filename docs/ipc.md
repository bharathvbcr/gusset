# Phase 4: Out-of-Process Crash Isolation Architecture (`gusset-ipc`)

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Architecture Plan (PLAN.md)](PLAN.md)

As of 2026-11-04. Written 2026-09-20; the Transport row was revised on 2026-10-24 and the Prototype section on 2026-11-04.

## Overview

In-process crash isolation (the Gusset runtime contract) protects against software panics, stack overflows, and concurrency faults. However, engines driving GPU hardware accelerators (such as Metal in `tessl` or CUDA kernels) can trigger hardware driver reset faults (e.g. GPU hang, memory fault in kernel space). When a driver fault occurs, the host operating system terminates the process with `SIGABRT` or `SIGKILL`, which no user-space signal handler or `catch_unwind` can survive.

For GPU workloads requiring zero-downtime serving from Go, Gusset defines the Phase 4 Out-of-Process module (`gusset-ipc`).

---

## Decision Record Summary (DECISIONS.md)

| Item | Choice | Rationale |
| :--- | :--- | :--- |
| **Transport** | `iceoryx2` Go binding (in no iceoryx2 release as of v0.10.0, 2026-09-18; Gusset is contributing it, agreed on iceoryx2 #225; the move to its own repository is tracked in iceoryx2 #2104) | Zero-copy shared memory IPC with formal distribution and maintenance from Eclipse Foundation. C/C++/C#/Python bindings exist. The Go binding lives in its own release-synced repository, as `iceoryx2-csharp` does. Agreed on iceoryx2 #225 (comment 6135155559): `eclipse-iceoryx/iceoryx2-go`, with iceoryx2 as a submodule pinned to a release tag. The repository exists: it was created on 2026-10-23 through otterdog `eclipse-iceoryx/.eclipsefdn#28` and, as of 2026-10-24, holds only its initial commit and no tag or release. Its first pull request (`iceoryx2-go` #1, scaffold, CI and a minimal `NodeBuilder`/`Node`) is open and awaiting review. `gusset-ipc` pins an iceoryx2 release tag, never `main`, and seals or dynamically links `libiceoryx2_ffi_c` under R14 (`DECISIONS.md` 2026-10-12). Phase 4 cannot ship until the binding covers request/response and waitset. |
| **Adapter Role** | Thin adapter over iceoryx2 | Gusset avoids maintaining a custom shm transport. `gusset-ipc` provides the identical `gusset.Handle` Go API over IPC. |

---

## Architectural Model

```mermaid
flowchart TD
    subgraph GoProcess ["Go Service Process"]
        App["Go Application Handler"]
        IpcHandle["gusset-ipc.Handle\n(Identical Go API to gusset.Handle)"]
        IceClient["iceoryx2 Shm Client\n(Zero-copy request publisher & response subscriber)"]
        App --> IpcHandle
        IpcHandle --> IceClient
    end

    subgraph ShmTransport ["Shared Memory Layer (POSIX shm / memfd)"]
        ReqRing["Request Ring Buffer\n(Lock-free Zero-Copy Payloads)"]
        RespRing["Response Ring Buffer\n(Lock-free Zero-Copy Results)"]
        IceClient --> ReqRing
        RespRing --> IceClient
    end

    subgraph Supervisor ["Supervisor Daemon (e.g. tessld)"]
        Monitor["Process Monitor & Fork/Exec/Restart Controller"]
        Heartbeat["Microsecond Heartbeat Watcher\n(Watchdog thread)"]
        RestartBudget["Restart Budget & Circuit Breaker\n(N restarts within window T)"]
        Monitor --- Heartbeat
        Monitor --- RestartBudget
    end

    subgraph WorkerProcess ["Isolated Worker Subprocess (Metal / GPU Context)"]
        Worker["Rust Engine Worker Process"]
        GpuCtx["Metal / CUDA Kernel Context"]
        FaultZone["Fault Zone\n(Hardware GPU Hang / Driver Reset -> SIGKILL / SIGABRT)"]
        Worker --> GpuCtx
        GpuCtx --> FaultZone
    end

    ReqRing --> Worker
    Worker --> RespRing
    Monitor -. "fork / exec / signal monitoring" .-> Worker
```

## Fault Containment & Recovery Lifecycle

When driving GPU hardware, driver resets or kernel panics issue uncatchable `SIGKILL` or `SIGABRT` signals. An in-process cgo boundary cannot survive these faults; out-of-process crash isolation ensures the Go service continues uninterrupted:

```mermaid
sequenceDiagram
    autonumber
    participant Go as Go Service (gusset-ipc)
    participant Shm as iceoryx2 Shared Memory
    participant Super as Supervisor Daemon (tessld)
    participant Worker as Worker Subprocess (Metal/GPU)
    participant OS as Host OS / Kernel Driver

    Go->>Shm: Write request payload (zero-copy)
    Shm->>Worker: Worker reads request from ring buffer
    Worker->>Worker: Dispatch kernel to GPU (Metal/CUDA)

    critical Hardware Driver Reset Fault
        Worker->>OS: GPU Hang / Invalid Kernel Address
        OS->>Worker: Kernel driver terminates process (SIGABRT / SIGKILL)
        Note over Worker: Worker process dies immediately (in-process cgo would destroy entire Go process)
    end

    Note over Go: Go Service remains healthy & serving
    Super->>OS: Detect child worker termination via waitpid / signal
    Super->>Super: Check restart budget (<= N restarts in window T)
    Super->>Worker: Spawn fresh worker subprocess & re-init GPU context
    Worker->>Shm: Re-attach to shared memory rings
    Super-->>Go: Notify worker restored
    Go->>Shm: Retry transiently failed request
    Shm->>Worker: New worker processes request
    Worker->>Shm: Write response payload
    Shm-->>Go: Return result to Go caller
```

---

## Daemon Supervisor Protocol

1. **Shared Memory Ring:** Requests and responses pass through bounded lock-free shared memory channels.
2. **Heartbeats:** The supervisor exchanges microsecond heartbeats with worker processes.
3. **Fault Containment:** If a Metal kernel aborts the worker, only the worker sub-process terminates. The Go service remains alive and healthy.
4. **Restart Budget:** The supervisor restarts workers up to N times within window T. If the budget is exhausted, circuit breaker opens.
5. **Transparency:** To the Go caller, `gusset-ipc.Handle` exposes the identical `Call(ctx, in)` and `Submit`/`Wait` semantics.

---

## Prototype (2026-10-08; updated for binary protocol v2 and POSIX SHM)

`internal/isolate` is the internal out-of-process carrier. It adds no Go entry point and no Rust export: the public surface stays 13 Go entry points and 17 Rust exports. `DECISIONS.md` 2026-10-08 records the first spike. `DECISIONS.md` 2026-11-04 records the supervisor. That row does not reopen the 2026-10-24 decision: an in-process handle still recovers by `Close` then `Open`, and package `gusset` has no supervisor.

- **Transport (protocol version 2):** fixed binary headers (64-byte request header, 32-byte response header) with `io.ReadFull` over the worker's stdin and the protocol pipe (`GUSSET_ISOLATE_PROTOCOL_FD`), plus a dedicated `AF_UNIX` `SOCK_STREAM` control socket (`GUSSET_ISOLATE_CONTROL_FD`) carrying `SCM_RIGHTS` shared-memory descriptors, out-of-band heartbeats, and worker `AllocStats` snapshots. Existing `GUSSET_ISOLATE_PROTOCOL_FD` and `GUSSET_ISOLATE_CONTROL_FD` entries in the command's environment are replaced. Protocol version is 2 so mismatched hosts and workers fail the handshake cleanly. The worker's stdout stays its own, so an engine's `println!` cannot corrupt framing (`DECISIONS.md` 2026-10-24).
- **POSIX shared-memory `Buffer` carrier:** `internal/shm` implements a third `gusset.Buffer` backing (`memfd_create` on Linux, unlinked `shm_open` on macOS) alongside Rust-owned and Go-heap buffers. `Proc` and `Supervisor` implement `NewBuffer`, `CallBuffer`, `Submit(*gusset.Buffer)`, and `WaitBuffer` with host-side `WithBufferBudget` / `Policy.BufferBudget` accounting. Shared-memory `Buffer.Bytes()` and `Buffer.Free()` are guarded by `Buffer.mu`, and segments are unmapped only after both host release and worker exit (or `Close()`), preventing any host slice from reading unmapped memory on crash.
- **Worker:** `isolate.Serve(os.Stdin, out, handle, poolSize)`, with `out` from `isolate.ProtocolOut()`, runs an ordinary `*gusset.Handle` and announces its pool size, which the host uses as its semaphore (R11). Each job is `Submit` then `Wait` / `WaitBuffer`.
- **Host:** `isolate.Start(ctx, cmd, opts...)` returns a `*Proc` with `Call`, `CallBuffer`, `NewBuffer`, `Submit`, `Wait`, `WaitBuffer`, `Discard`, and `Close`, matching `*gusset.Handle`. `*Proc` stays poison-on-death. `isolate.Supervise(ctx, factory, policy)` returns a `*Supervisor` with the same methods. `ctx` is the supervisor lifetime and is what `Start` uses; nothing starts until the first call.
- **Fault containment:** a worker that dies of SIGKILL or SIGABRT fails its in-flight tickets with an error matching `gusset.ErrPoisoned`. The host keeps running, unmaps orphaned idle segments, and releases buffer budgets deterministically. On a `*Supervisor`, that death retires the generation without resubmitting the in-flight payload.
- **Restart budget (point 4):** `DefaultPolicy` is 3 restarts in one minute. `MaxRestarts < 0` and a `Window` that is not positive are refused. A generation is retired when the child is reaped, on reader EOF/error, on `ErrPanic`/`ErrPoisoned`, on cut frame, or on heartbeat liveness failure.
- **Heartbeats & engine probe (point 2):** `Proc` exchanges proactive pings over the dedicated control socket independently of data-pipe writes. `Serve` probes the worker engine (checking stranded Rust permits via `Handle` in-flight count vs. active jobs, optional `EngineProber`, and a zero-byte probe call) so a wedged Rust thread fails liveness checks and triggers supervisor retirement within `StallTimeout` even while idle pool permits remain free.
- **Remote `AllocStats` reporting:** `Serve` reads `ffi.GetAllocStats()` locally inside the worker (0 new C ABI exports) and pushes snapshots over the control socket into `internal/remotestats`. Host `gusset.Stats()` and `gusset.AdviseMemoryLimit` aggregate both local and remote live Rust bytes.
- **`Pdeathsig` is not used.** Go's `SysProcAttr.Pdeathsig` fires when the creating thread dies, which can happen while this process is still alive (Go issue 27505), and macOS has no such attribute. Process-group killing via `Setpgid` is preserved.

Run it with `go test ./internal/isolate/`.
