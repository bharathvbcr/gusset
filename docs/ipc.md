# Phase 4: Out-of-Process Crash Isolation Architecture (`gusset-ipc`)

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Architecture Plan (PLAN.md)](PLAN.md)

As of 2026-12-26. Written 2026-09-20; the Transport row was revised on 2026-10-24 and the Prototype section on 2026-12-26.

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

## Prototype (2026-10-08)

`internal/isolate` is the spike that tests point 5 before any transport work. It is internal. This section describes it alone; package `ipc` in this repository has its own frames and protocol version. It adds no Go entry point and no Rust export: the first spike left the public surface at 13 Go entry points and 17 Rust exports. `DECISIONS.md` 2026-10-08 records the first spike. `DECISIONS.md` 2026-11-04 records the supervisor. `DECISIONS.md` 2026-12-26 records the binary framing and the heartbeats. The 2026-11-04 row does not reopen the 2026-10-24 decision: an in-process handle still recovers by `Close` then `Open`, and package `gusset` has no supervisor.

- **Transport stand-in:** length-prefixed binary frames over POSIX pipes, protocol version 2 (version 1 was JSON with base64 payloads; a host refuses a worker whose hello carries another version). A frame is a 4-byte big-endian body length, a one-byte frame type, then fixed big-endian fields and the raw payload. Requests go on the worker's stdin, responses on a protocol pipe that `isolate.Start` appends to `cmd.ExtraFiles` (descriptor 3 when the caller passed no other extra files) and names in `GUSSET_ISOLATE_PROTOCOL_FD`. The worker's stdout stays its own, so an engine's `println!` cannot corrupt the framing (`DECISIONS.md` 2026-10-24). Every payload is copied through the kernel, so it says nothing about iceoryx2's cost; it exists so the API question can be answered without waiting on the binding. The field layout is in `specs/002-out-of-process-isolation/contracts/service.yaml`.
- **Bounds:** a request frame and a response frame are each at most `gusset.MaxBufferBytes` + 64 KiB, and a control frame at most 4 KiB. A `[]byte` input may be up to 4 MiB by default; `isolate.WithMaxInputBytes(n)` or `Policy.MaxInputBytes` sets another ceiling up to `gusset.MaxBufferBytes`, and `Start` passes it to the worker in `GUSSET_ISOLATE_MAX_INPUT_BYTES`. This is one way `*Proc` differs from `*gusset.Handle`: `Proc.Submit` takes a larger `[]byte` than `Handle.Submit`, which stops at 4 KiB, and `Proc.Call` stops at this ceiling where `Handle.Call` spills up to `gusset.MaxBufferBytes`. `Serve` copies an input over 4 KiB into a Rust `Buffer` before it submits it. An input over the limit is refused with `gusset.ErrInputTooLarge`.
- **Control pipes:** `Start` appends a second pair of pipes and names the worker's ends in `GUSSET_ISOLATE_CTRL_IN_FD` and `GUSSET_ISOLATE_CTRL_OUT_FD`. A ping carries a sequence number; the pong returns it with `gusset.Stats()` of the worker (live, peak and count, device and unified device bytes) and the age of the oldest job still running after the host cancelled it. `Proc.AllocStats` and `Supervisor.AllocStats` ask over the same pipes and wait at most 200 ms, then return the last figures received. `Start` replaces any of these variables already in the command's environment, so a copied environment cannot leave the child pointed at a dead descriptor.
- **Worker:** `isolate.Serve(os.Stdin, out, handle, poolSize)`, with `out` from `isolate.ProtocolOut()`, runs an ordinary `*gusset.Handle` and announces its pool size, which the host uses as its semaphore (R11). Each job is `Submit` then `Wait`.
- **Host:** `isolate.Start(ctx, cmd)` returns a `*Proc` with `Call`, `Submit`, `Wait`, `Discard` and `Close`, the same methods and errors as `*gusset.Handle`. `*Proc` stays poison-on-death. `isolate.Supervise(ctx, factory, policy)` returns a `*Supervisor` with the same five methods. `ctx` is the supervisor lifetime and is what `Start` uses; nothing starts until the first `Call` or `Submit`. `*Supervisor` is not a parity mode. `forEachMode` is still the in-process handle and `*Proc`, and the parity tests run every assertion against those two.
- **Fault containment:** a worker that dies of SIGKILL or SIGABRT fails its in-flight tickets with an error matching `gusset.ErrPoisoned`. The host keeps running. A `*Proc` refuses a later submission the same way; a result the reader already stored is still returned by `Wait`. On a `*Supervisor`, that death retires the generation. The in-flight payload is not submitted again. A `Submit` that a dying generation refused before anything was written is tried once on the replacement. The retry drawn in the lifecycle above is the specified `gusset-ipc` daemon, not this spike.
- **Restart budget (point 4) is prototyped** in `internal/isolate` only. `DefaultPolicy` is 3 restarts in one minute. `MaxRestarts < 0` and a `Window` that is not positive are refused. A zero `Policy` is refused, not treated as the default. `MaxRestarts` 0 is one process and no replacement. A generation is retired when the child is reaped (a signal included), when the reader hits EOF or a hard error, on one `ErrPanic` or `ErrPoisoned` response, or when `poisonStream` cuts the frame. One poison and the exit that follows are one restart. A panic or a cut frame can leave the child process alive; the supervisor kills that child from its own goroutine and does not call `Proc.Close`, so a stored result can still be waited. `Supervisor.Close` latches do-not-restart before it closes. A mode-9 sleep does not retire. One `Start` per replacement is shared by concurrent callers. A failed hello spends one restart and is returned while the supervisor is still running; that call does not loop. Ending the supervisor lifetime does not spend a restart. Once the budget is spent, calls fail with `ErrPoisoned`'s code and message `isolate: restart budget exhausted (%d restarts in %s)`. Caller ticket ids are the supervisor's and stop at `1<<63` without wrapping. `Proc.Wait`, `Proc.Discard` and the cancel frame use the child id.
- **Heartbeats (point 2) are prototyped** on the control pipes, for a supervised worker only, every quarter of `Policy.StallTimeout` (at least 15 ms and at most 1 s apart, and never longer than `StallTimeout`). A generation is retired as `unresponsive` when a ping goes unanswered for `StallTimeout` or the control pipe fails while the worker is alive; when a job is still running `StallTimeout` after the worker received the host's cancel frame, whatever the other permits are doing; or when every permit is held by a cancelled ticket and no response frame arrived for `StallTimeout`. The control pipes are separate from the data pipes, so a worker blocked writing a large response still answers. Only a `Wait` or `Call` whose context ended sends a cancel frame. A ticket given up with `Discard`, or one whose caller is still waiting, is never evidence of a wedge, so an engine thread stuck on such a job is not detected; `Close` is the bound there. A cancelled job that runs on for longer than `StallTimeout` without polling is taken for a wedge.
- **`Pdeathsig` is not used.** Go's `SysProcAttr.Pdeathsig` fires when the creating thread dies, which can happen while this process is still alive (Go issue 27505), and macOS has no such attribute. A host `SIGKILL` can still leave the child running.
- **Not carried:** `NewBuffer`, `CallBuffer` and `WaitBuffer`. A `*gusset.Buffer` from `NewBuffer`, or a `WaitBuffer` result over 4 KiB or in an engine's own buffer, is Rust memory in the calling process, so the out-of-process equivalent is the shared segment this document assigns to iceoryx2. `Proc.Submit` refuses a `*Buffer` with `isolate.ErrBufferUnsupported`. `TestParity_BufferInputDiverges` pins that difference. A public carrier needs three things the prototype does not decide: a third `Buffer` backing beside the Rust id and the Go-heap id 0 (`newHeapBuffer`); an ownership rule for a segment whose worker has died; and a buffer budget charged on the host side.

Run it with `go test ./internal/isolate/`.
