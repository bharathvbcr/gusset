# Migration Guide: Moving from `bharathvbcr/gusset` to `bharathvbcr/DevCouncil`

`bharathvbcr/gusset` has been consolidated into the unified [`bharathvbcr/DevCouncil`](https://github.com/bharathvbcr/DevCouncil) monorepo under `gusset/`. Full Git commit history was preserved during consolidation.

## Why?

Previously, `DevCouncil`, `Manvi`, and `GitPulse` all required local `go.mod` `replace` directives (`../../../gusset`) and relative Cargo path dependencies (`../../../gusset/crates/gusset`), which forced raw commit pins in CI and broke `go install`. Consolidating `gusset` into the `DevCouncil` monorepo eliminates sibling checkouts, symlinks, and cross-repo version drift while retaining Gusset's Unix-only build constraints.

## How to Migrate

### 1. Go Imports
Replace:
```go
// Old
import "github.com/bharathvbcr/gusset"

// New
import "github.com/bharathvbcr/DevCouncil/gusset"
```

Update your `go.mod` to require a tagged release of `github.com/bharathvbcr/DevCouncil` and remove any local `replace github.com/bharathvbcr/gusset => ...` directives.

### 2. Rust Dependencies
The `gusset` crate now lives at `gusset/crates/gusset` inside the root Cargo workspace of `bharathvbcr/DevCouncil`:
```toml
gusset = { git = "https://github.com/bharathvbcr/DevCouncil.git", tag = "v0.2.5" }
```
Within the `DevCouncil` monorepo itself, `rust/gusset-engine` depends on `gusset` via standard intra-workspace path `../../gusset/crates/gusset`.
