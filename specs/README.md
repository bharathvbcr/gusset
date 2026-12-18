# Gusset Specifications

7-layer specifications in the DevCouncil format (`devcouncil spec`), describing Gusset as it is plus the open work that `AGENTS.md`, `docs/PLAN.md` and `docs/ipc.md` record. Gusset has no repo-local constitution; each `plan.md` judges the spec against the applicable articles of DevCouncil's `constitution.md` and marks the rest N/A. The repository's own rules are `AGENTS.md` (R1-R16) and `docs/PLAN.md` (I1-I6).

## Active Specifications

| ID | Title | Scope | State | Entry |
|---|---|---|---|---|
| `001` | In-Process Go-Rust Runtime Contract | Panic firewall, poisoned handles, 17-export C ABI and its drift checks, bounded pool, deadlines and cancellation, allocator accounting, adoption and CI enforcement tooling | Shipped; three exit-criteria or publication tasks open | [`001-in-process-runtime-contract/spec.md`](001-in-process-runtime-contract/spec.md) |
| `002` | Out-of-Process Crash Isolation | `internal/isolate` worker protocol and supervisor (spike), plus the specified `gusset-ipc` daemon | Internal spike implemented; heartbeats, Buffer carrier, shared-memory transport and the Phase 4 exit demonstration open | [`002-out-of-process-isolation/spec.md`](002-out-of-process-isolation/spec.md) |

## Validation

Specification structure, contract parity, and executable lifecycle invariants are enforced in pure Go with zero external binaries on every pull request (across all OS legs in `.github/workflows/matrix.yml` via `go test ./...`) and locally via `make check-specs` (wired into `make ci-local`):

- `go test -run '^TestSpec' ./tests/ci/...` validates every `specs/NNN-*` directory for its 7-layer files (`spec.md`, `plan.md`, `data-model.md`, `tasks.md`, `quickstart.md`, `research.md`, `verification.md`, and `contracts/`), enforces exact parity between `specs/001-in-process-runtime-contract/contracts/abi-exports.md` and `internal/ffi/exports.txt` + `internal/ffi/gusset.h`, and enforces exact parity between `specs/002-out-of-process-isolation/contracts/service.yaml` and `internal/isolate/`.
- `go test ./internal/formal/...` executes the pure-Go contract reference model covering handle lifecycle states (`Open`, `Poisoned`, `Closed`), pool permit limits (I4), panic poisoning (I2), buffer allocation ownership (I1), and isolated worker generation retirement.

If the optional `devcouncil` binary is installed on `PATH`, `make check-specs` also runs `devcouncil spec validate --all --strict`. Pass `DEVCOUNCIL_REQUIRED=1 make check-specs` to fail when `devcouncil` is absent. To validate one spec directly with `devcouncil`:

```bash
devcouncil spec validate 001-in-process-runtime-contract --strict --json --project-root "$PWD"
devcouncil spec validate 002-out-of-process-isolation --strict --json --project-root "$PWD"
```
