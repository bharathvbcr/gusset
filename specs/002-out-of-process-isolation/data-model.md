# Data Model

## 1. Entities & Types

| Entity | Defined in | Notes |
| :--- | :--- | :--- |
| `request` | `internal/isolate/wire.go` | Operation (`submit`, `cancel`), ticket id, input bytes, relative timeout in nanoseconds, optional opcode, optional 24-byte trace carrier with a W3C trace-flags byte. |
| `response` | `internal/isolate/wire.go` | Either a hello (version and pool size) or a result (ticket id, output bytes, error). |
| `wireError` | `internal/isolate/wire.go` | A `*gusset.Error` crosses as code, FFI kind, domain code, message, file and line; other errors cross as a kind (`closed`, `shutdown`, `shutdown_incomplete`, `deadline`, `canceled`, `other`) plus text. Both carry the tags of every exported sentinel they matched, so `errors.Is` works on the host without reading the message. |
| `ctrlPing`, `ctrlPong` | `internal/isolate/wire.go` | Heartbeat pair on the control pipes. The pong echoes the sequence number and carries the worker's `AllocStats` and the age of the oldest job still running after a host cancel. |
| `Transport` | `internal/isolate/transport.go` | Frame I/O and pings behind an interface; `pipeTransport` is the only production implementation. |
| `Proc` | `internal/isolate/proc.go` | Host side of one worker. Methods `Call`, `Submit`, `Wait`, `Discard`, `Close`, `AllocStats`; poison-on-death. |
| `Supervisor`, `Policy` | `internal/isolate/supervisor.go` | `Policy` carries `MaxRestarts`, `Window`, `StartTimeout`, `StallTimeout`, `MaxInputBytes`, `InitialBackoff`, `MaxBackoff`. `DefaultPolicy` is 3 restarts in one minute. |
| `Caller` | `internal/isolate/` | The five-method interface shared by the in-process handle and `*Proc`, used by the parity tests. |

## 2. Invariants

- **Protocol version** is 2 and is checked in the worker's hello frame (`protocolVersion`).
- **Frame bounds**: a request frame and a response frame are each at most `gusset.MaxBufferBytes + 64 KiB`; a control frame is at most 4 KiB.
- **Inline input limit** is 4 MiB by default (`defaultMaxInlineInput`), configurable up to `gusset.MaxBufferBytes`. It is larger than the in-process copy limit of 4096 bytes (R16); the worker copies a larger input into a Rust `Buffer`.
- **Control channel**: pings never overlap, and only a ping that outlasts `StallTimeout`, a real end of stream or a protocol error ends it. A slow `AllocStats` query does not.
- **Wedge clock**: a job's cancel age starts at the host's cancel frame, never at a deadline expiring in the worker and never at `Discard`.
- **Time** crosses as a relative timeout in nanoseconds (0 none, 1 already expired); no absolute clock reading crosses (R9).
- **Ticket space**: ids are not wrapped onto a live id (`errTicketSpace`).
- **Poison**: a retired generation fails its in-flight tickets with an error matching `gusset.ErrPoisoned`; a result stored before death is still returned by `Wait`.

## 3. Serialisation

Frame: 4-byte big-endian body length, a one-byte frame type, fixed-width big-endian fields, then the raw payload. Optional fields are announced by a flags byte. The byte layout is in `specs/002-out-of-process-isolation/contracts/service.yaml`. The stand-in is internal and may change without a public contract change.
