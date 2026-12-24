# Adopting Gusset

[Documentation Hub](README.md) · [Should You Adopt Gusset?](choosing.md) · [Archive Sealing (R14)](rfc-r14.md) · [Supported Platforms](platforms.md)

Everything here was derived by adopting Gusset in a real Go service that drives a
real third-party Rust crate, not by writing down what ought to work. The worked
example is DevCouncil's `go_orchestrator` and its `dc-glob` crate; the numbers at
the bottom are from that run.

Each step exists because skipping it produces a specific failure, named inline.

---

## 1. Build one staticlib, from an umbrella crate

R14 allows exactly one *unsealed* Rust `staticlib` per Go binary. Two of them put
std in the binary twice: under fat LTO the link fails with `rust_eh_personality`
defined twice, and without LTO it can link cleanly and quietly share one std
between engines, which is worse. An engine that cannot be built into the umbrella
is sealed instead; see [1b](#1b-an-engine-that-cannot-join-the-umbrella).

So an adopter does not link Gusset's archive *and* their engine's archive. They
build a single umbrella crate that depends on both.

```mermaid
flowchart TD
    subgraph UmbrellaCrate ["Umbrella Crate (myservice-gusset-engine)"]
        CargoToml["Cargo.toml\n[lib] name = 'gusset'\ncrate-type = ['staticlib']\npanic = 'unwind'"]
        GussetCore["gusset_core (crates/gusset)\nFFI guard, worker pool, status protocol"]
        AdopterCore["my-engine\nDomain logic & algorithms"]
        CargoToml --> GussetCore
        CargoToml --> AdopterCore
    end

    UmbrellaCrate -->|"cargo build --release"| LibArchive["libgusset.a\n(Single static archive enforcing R14)"]

    subgraph GoApp ["Go Application (myservice)"]
        GoSource["Go Source Code\nimport 'github.com/bharathvbcr/gusset'"]
        CgoDirectives["cgo Preambles\n#cgo LDFLAGS: -lgusset"]
        GoSource --> CgoDirectives
    end

    LibArchive -->|"Linker -lgusset"| Binary["Single Unified Binary\n(No duplicate std symbols or eh_personality)"]
    CgoDirectives --> Binary
```

**The part that is easy to get wrong:** cgo links `-lgusset`, so the umbrella's
output file must be `libgusset.a` no matter what the package is called. That is
`[lib] name`, not `[package] name`:

```toml
[package]
name = "myservice-gusset-engine"   # any name you like
version = "0.1.0"
edition = "2024"

[lib]
name = "gusset"                    # <- the output must be libgusset.a
crate-type = ["staticlib"]

[dependencies]
# Renamed, because this crate cannot also be called `gusset`. Pin the matching
# crates.io release version (or use `git = "https://github.com/bharathvbcr/gusset",
# tag = "v0.1.0"` / `path = ".../gusset/crates/gusset"` for a local checkout).
# `Handle.Discard` (step 4) needs v0.0.3 or later.
gusset_core = { package = "gusset", version = "0.1.0" } # x-release-please-version
my-engine  = { path = "../my-engine" }

[profile.release]
codegen-units = 1
panic = "unwind"                   # R2: catch_unwind cannot catch an abort
```

### Automating shims and archive staging with `gusset-build`

Instead of hand-writing the Rust `#[unsafe(no_mangle)] pub extern "C"` init/reset exports,
the Go cgo shim with R5 directives, `exports.txt`, and cache-busting `cgo-env.sh`
scripts, adopters can add `gusset-build` (published on crates.io in lockstep with
`gusset`) under `[build-dependencies]`:

```rust
// build.rs
fn main() {
    if let Err(err) = gusset_build::Builder::new("acme")
        .global_engine("crate::make_engine()")
        .go_package("engine")
        .go_out("../app/zz_gusset_shim.go")
        .exports_out("../app/exports.txt")
        .generate()
    {
        eprintln!("{err}");
        std::process::exit(1);
    }
}
```

In `src/lib.rs`, include the generated exports:

```rust
include!(concat!(env!("OUT_DIR"), "/gusset_exports.rs"));
```

`gusset-build` validates `panic = "unwind"` (R2) and `[lib] name = "gusset"` with
`staticlib` (R14), and generates:
- `acme_engine_init` and `acme_engine_reset` wrapped in `catch_unwind` (R2),
- `zz_gusset_shim.go` with `#cgo noescape` and `#cgo nocallback` (R5) that passes
  `gussetvet` with zero manual edits, and
- `exports.txt` for `gussetvet`.

Because Cargo runs `build.rs` *before* `staticlib` linking completes, run the
companion `cargo-gusset-build` CLI (`cargo install gusset-build`) to build, strip
LLVM bitcode, stage `libgusset.a`, and update `zz_gusset_archive_hash.go`:

```bash
cargo gusset-build \
  --manifest-path ./engine/Cargo.toml \
  --stage-dir ./internal/native \
  --go-package engine \
  --hash-out ./internal/engine/zz_gusset_archive_hash.go
```

`cargo-gusset-build` wraps `cargo build --release`, removes disallowed LTO
bitcode sections (verifying every member and defined global symbol), stages a
clean `libgusset.a`, and updates `zz_gusset_archive_hash.go` so `go build`
relinks automatically after any Rust edit without `go build -a` or custom
`cgo-env.sh` scripts. `gusset-build` is strictly scoped to engine init/reset
shims and cache-busting metadata: it does not generate general type marshalling
or RPC bindings, and never bypasses `gussetseal` for secondary staticlibs (R14).

`panic = "unwind"` is required — `crates/gusset` enforces it with a crate-level
`#[cfg(not(panic = "unwind"))] compile_error!` gate (alongside `build.rs` for
`RUSTFLAGS="-C panic=abort"`), so profile-level `panic = "abort"` settings and
`CARGO_PROFILE_RELEASE_PANIC=abort` both fail at compile time instead of silently
turning the panic firewall into a no-op. LTO is **your** choice: `lto = "thin"`
and `lto = "fat"` are both fine, and no Gusset invariant depends on either. Note
that a `fat`-LTO archive holds LLVM bitcode, which a system `nm` from an older LLVM
cannot read; use the toolchain's `llvm-nm` if you inspect symbols.

## 1b. An engine that cannot join the umbrella

Use the umbrella whenever you can: it costs nothing, and `register_engine(opcode, …)`
already gives each engine its own crate and owner. Seal an archive only when the
umbrella cannot hold it — a vendor staticlib with no source, an engine pinned to a
different Rust toolchain, or one whose releases must not rebuild the umbrella.

```sh
go run github.com/bharathvbcr/gusset/tools/gussetseal \
  -prefix vendor_ -o lib/libvendor.a path/to/libvendor.a
```

`gussetseal` links the archive into one object and leaves only `vendor_*`
global; the engine keeps a private std, allocator and panic runtime. COMDAT
groups and common symbols get names only this engine has (a shared personality
group crashes the second engine on its first panic). It refuses to write the
archive when anything else is still global, when nothing matches the prefix,
when the prefix claims Gusset's or Rust's names, or when the archive it wrote
does not hold exactly the object it verified. It runs on darwin (either
architecture, one per archive) and Linux (glibc and musl), which is all of
Gusset's supported set.

What changes for you once an engine is sealed:

- **Only its C ABI crosses the seal.** Never hand a `String`, `Vec`, `Box`, trait
  object or panic payload from one sealed copy to another, or to the umbrella.
  Memory goes back through the engine's own `*_free` (R4).
- **Its heap is invisible to Gusset.** `gusset.Stats()` and `AdviseMemoryLimit`
  count `libgusset.a`'s allocator only. Export the engine's own live-bytes counter
  and add it in before setting `GOMEMLIMIT`.
- **Its panics are its own.** A sealed engine must catch its own panics at its C
  ABI; it does not get Gusset's firewall, poisoned handles or deadlines unless its
  work is submitted through Gusset by an umbrella engine.
- **About 300 KB more text**, its private std (darwin/arm64, fat LTO).
- **The binary still needs external linking**, as it already does for
  `libgusset.a` alone.

`bench/r14/run.sh` is the proof and the regression test: it links two sealed
engines beside `libgusset.a` and checks panics, panic hooks, allocators and
thread-locals stay per engine (`docs/rfc-r14.md`).

## 2. Register your engine, and call the registration

Gusset exports exactly 17 C symbols and **none of them registers an engine**.
Registration is a Rust API, so the umbrella crate has to export its own entry point
for Go to call:

```rust
use gusset_core::{guard_ffi_void, set_engine_handler, JobContext};

/// # Safety
/// Call once, before the first submission. Safe to call across FFI.
#[unsafe(no_mangle)]
pub extern "C" fn myservice_engine_init() {
    guard_ffi_void(|| {
        set_engine_handler(|ctx: &JobContext, input: &[u8]| -> Result<Vec<u8>, String> {
            // Cooperative cancellation between work units (I3, R9). `?` converts
            // the CancelReason into the message Go maps to context.Canceled /
            // context.DeadlineExceeded. An Err returned after a failed check is
            // reported as the cancel whatever its text, so your own wording works too.
            ctx.check()?;

            // Validate at the boundary. Return Err for bad input; never panic and
            // never `from_utf8_unchecked`.
            let text = std::str::from_utf8(input)
                .map_err(|e| format!("input is not valid UTF-8: {}", e))?;

            Ok(my_engine::run(text).into_bytes())
        });
    });
}
```

and a small cgo shim on the Go side:

```go
package main

/*
#cgo noescape myservice_engine_init
#cgo nocallback myservice_engine_init
void myservice_engine_init(void);
*/
import "C"

func registerEngine() { C.myservice_engine_init() }
```

Call `registerEngine()` before the first `Call`, `Submit`, or `NewBuffer`.

**If you forget, every submission is refused** with

```
gusset: no engine handler registered; call gusset::set_engine_handler() before
submitting work (submission refused rather than run against a built-in engine)
```

That refusal is deliberate. Gusset ships a built-in diagnostic engine that selects
its behaviour from the first input byte — byte 1 is `panic!`, byte 2 panics with an
embedded NUL, byte 3 panics with a non-string payload. It used to run by default
whenever no engine was registered, which meant the first byte of an untrusted
payload could choose a Rust panic and poison the handle. It is now reachable only
through `gusset.WithDiagnosticEngine()`, which is for Gusset's own test suites.
Production code must never pass it.

```mermaid
sequenceDiagram
    autonumber
    participant Go as Go Application
    participant Shim as cgo Shim (registerEngine)
    participant CInit as C Export (myservice_engine_init)
    participant RustGusset as Gusset Core Runtime
    participant Engine as Adopter Engine Closure

    Note over Go,RustGusset: Step 1: Startup Registration
    Go->>Shim: registerEngine()
    Shim->>CInit: myservice_engine_init()
    CInit->>RustGusset: set_engine_handler(closure)
    RustGusset-->>CInit: Registered in global state
    CInit-->>Shim: Complete
    Shim-->>Go: Complete

    Note over Go,RustGusset: Step 2: Safe Closed-by-Default Dispatch
    alt No Engine Registered
        Go->>RustGusset: gusset_submit(...)
        RustGusset-->>Go: Refused: 'no engine handler registered' (Fail-Closed)
    else Engine Registered
        Go->>RustGusset: gusset_submit(...)
        RustGusset->>Engine: Run with (&JobContext, &[u8])
        Engine->>RustGusset: ctx.check() (cooperative cancel & relative deadline)
        Engine->>Engine: Process domain logic
        Engine-->>RustGusset: Ok(Vec<u8>)
        RustGusset-->>Go: Completion record in the ring (pipe wakes a parked reader)
    end
```

### Which engine answers: one global slot, and one entry per opcode

The registry is **process-global**, shared by every handle in the process. It has
two parts, and an opcode picks between them (`WithOpcode` on `Open`, or
`ContextWithOpcode` for one call):

| Opcode | Served by | Installed with | A second install |
| --- | --- | --- | --- |
| `0` (the default) | the one global engine | `set_engine_handler` | **replaces** the first, with no error: the last init wins |
| nonzero `N` | the engine registered for exactly `N` | `register_engine(N, f)` | **refused** with `Err`; the first handler stays |

- **`set_engine_handler` replaces the slot.** The call is the install, and the slot
  has one occupant. Two crates in one umbrella that each call it from their own
  init do not coexist: whichever init ran last serves opcode 0 and the other
  engine is unreachable, silently. Give each engine its own nonzero opcode and
  register it with `register_engine`. The call is deliberately infallible
  (`DECISIONS.md`, 2026-09-30).
- **`register_engine` refuses a duplicate opcode, and opcode 0.** Check the
  `Result` at startup. To swap a handler, call `clear_engine_handlers` first.
- **The global engine serves opcode 0 only.** A handle opened with
  `WithOpcode(100)` never reaches it. Opcode 100 with no `register_engine(100, _)`
  is refused with `gusset: no engine handler registered for opcode 100 (submission
  refused)`, and the handle is not poisoned. The diagnostic engine is opcode 0
  only as well, so `WithDiagnosticEngine` does not change this. Every opcode your
  handles use needs its own registration.

### After a poisoned handle: clear, reinstall, reopen

Poison is per handle. A caught panic poisons the handle that ran the job and
nothing else, and it **leaves the process-global registry exactly as the panic
left it**. Gusset's recovery is `Close` the poisoned handle and `Open` a new one:
there is no supervisor in the library and no Go entry point for one
(`DECISIONS.md`, 2026-10-24).

What the new handle runs is the same engine closure. Whether that is enough
depends on what the panic left in the closure's captured state:

- **Stateless engine, or state the panic cannot corrupt.** `Close` and `Open` is
  all you need.
- **State behind a `std::sync::Mutex`, or anything torn halfway through an
  update.** A panic while the guard is held poisons the mutex, and
  `lock().unwrap()` (or any other use of the poisoned guard) then panics on every
  later job, on every handle. The recovered handle runs the torn engine and is
  poisoned by its first job.
  Reopening cannot fix that. The adopter must **clear the registry and install
  fresh engines.**

`clear_engine_handlers` is a Rust function, so the umbrella exports the reset, as
it exports its init (step 2 above). Have the init and the reset share one
function that installs every engine:

```rust
use gusset_core::{clear_engine_handlers, guard_ffi_init, register_engine, set_engine_handler};

fn install_engines() -> Result<(), String> {
    // Fresh state for every engine, built here and not shared across calls.
    set_engine_handler(global_engine(State::new()));            // opcode 0
    register_engine(OP_SEARCH, search_engine(State::new()))     // refused if already registered
}

/// Call after Close on a poisoned handle and before the next Open.
#[unsafe(no_mangle)]
pub extern "C" fn myservice_reset_engines() -> i32 {
    guard_ffi_init(|| {
        clear_engine_handlers(); // the global engine AND every opcode entry
        if install_engines().is_ok() { 0 } else { 1 }
    })
}
```

```go
package main

/*
#cgo noescape myservice_reset_engines
#cgo nocallback myservice_reset_engines
int myservice_reset_engines(void);
*/
import "C"

import (
	"errors"
	"fmt"

	"github.com/bharathvbcr/gusset"
)

// recoverHandle replaces a handle that returned gusset.ErrPoisoned.
func recoverHandle(bad *gusset.Handle, opts ...gusset.Option) (*gusset.Handle, error) {
	if err := bad.Close(); err != nil {
		// A worker never returned within Close's 30s budget, so the Rust pool is
		// still allocated until it exits. The engine's memory is not freed: stop
		// here, and retry the recovery later rather than resetting around it.
		return nil, fmt.Errorf("close poisoned handle: %w", err)
	}
	if C.myservice_reset_engines() != 0 {
		return nil, errors.New("engine reset failed")
	}
	return gusset.Open(opts...)
}
```

Like every Rust export your shim imports, the reset carries `#cgo noescape` and
`#cgo nocallback` (R5, checked by `gussetvet`, below). `Close` can fail, and a
failed `Close` is not a released pool (see step 4, "`Handle.Close` waits at most
30 seconds"), so the recipe reports the error and does not go on to reset or reopen.

Four things about the reset:

- **Reinstalling without clearing does not work for an opcode.** `register_engine`
  refuses the duplicate and the torn handler keeps running. Clear first. (Only
  opcode 0, whose `set_engine_handler` replaces, would take the new engine.)
- **It clears every opcode, not the one that panicked.** Reinstall all of them,
  as `install_engines` does.
- **It is not atomic.** A job another handle submits between the clear and the
  reinstall is refused with `no engine handler registered`: an error result, not a
  crash. Run the reset from one goroutine at a time, and when several handles
  poison together, reset once. A second reset would clear the fresh engines too.
- **The order against `Open` does not matter.** The engine is looked up for each
  job, not when the handle opens, so a handle opened before the reinstall runs the
  new engines. What matters is that the reinstall finishes before work resumes.

`TestChurn_PoisonedHandlesRecreateLeavingNothingBehind` shows that recovering by
`Close` and `Open` leaks nothing, over 200 poisoned handles (the default cycle count). The Rust test
`a_recovered_handle_runs_the_torn_engine_until_the_adopter_clears_and_reinstalls`
shows the case above end to end: the recovered handle runs the torn engine until
the registry is cleared and reinstalled.

### Foreign exceptions, `C-unwind`, and Go-facing exports

Gusset's panic firewall wraps engine execution in `std::panic::catch_unwind`.
Under [RFC 2945](https://rust-lang.github.io/rfcs/2945-c-unwind-abi.html),
`catch_unwind` catches unwinding Rust panics — including Rust panics that unwind
across internal `extern "C-unwind"` frames inside a worker (verified by
`tests/rust/rust_c_unwind_boundary.rs`) — but leaves **foreign exceptions**
(such as uncaught C++ exceptions) unwinding into `catch_unwind` as **undefined
behavior**.

Adopters linking C++ or `extern "C-unwind"` code into an engine must follow two
rules:

- **Catch C++ exceptions on the C++ side.** Wrap every C++ entry point called
  from Rust in `try { ... } catch (...)` and translate failures into error codes
  or status structs before returning into Rust. Never rely on Gusset's worker
  `catch_unwind` to catch a C++ exception.
- **Keep `extern "C"` on Go-facing symbols.** Every Go-facing export in your
  umbrella crate (such as `myservice_engine_init` and `myservice_reset_engines`,
  alongside Gusset's 17 `extern "C"` exports) must stay `extern "C"`, never
  `extern "C-unwind"`. Go and cgo cannot unwind Rust frames; since Rust 1.81,
  any uncaught Rust panic that reaches `extern "C"` aborts cleanly rather than
  corrupting the Go stack.

Toolchain notes relevant to adopters on recent Rust releases:

- **[Rust 1.99.0](https://blog.rust-lang.org/2026/10/01/Rust-1.99.0/)**
  stabilized defining C-variadic `extern "C-unwind"` functions. Those remain
  internal to Rust/C interoperability inside workers and must not be used for
  Go-facing cgo exports.
- **[Rust 1.102.0](https://releases.rs/docs/1.102.0/)** lowered `#[no_mangle]`
  to `#[symbol_name]` and `#[link_name]`. `tests/rust/exports_match.rs` guards
  Gusset's 17 `extern "C"` symbols against any symbol-lowering regression;
  adopters checking their own umbrella archive should inspect it with the
  toolchain's `llvm-nm` as noted in step 1.

## 3. Link the archive

The default `#cgo LDFLAGS` point into `target/gusset` **inside a Gusset source
checkout**. That directory is gitignored, so it is not in the published module and
does not exist in the module cache. Building against the module with no further
configuration gives you:

```
ld: warning: search path '.../internal/ffi/../../target/gusset' not found
ld: library 'gusset' not found
```

> **Go 1.26.11 and 1.27.4 and later refuse a Rust staticlib that sits in a
> directory a `#cgo LDFLAGS -L…` line names.** The go command now walks every
> *local* `-L` directory and rejects any library in it that carries LLVM bitcode
> sections ([GO-2026-6853](https://pkg.go.dev/vuln/GO-2026-6853), no opt-out). Local
> means a relative path, or an absolute one under the directory you run `go` from,
> `GOMODCACHE` or `$TMPDIR`. Every Rust staticlib carries those sections whether or
> not LTO is on, because it bundles the prebuilt std. Both `make install` (via
> `internal/ltostrip`) and `cargo-gusset-build` strip LLVM bitcode before writing
> `libgusset.a`, so local prefixes and local staged directories link cleanly on Go
> 1.26.11 and 1.27.4+. If you stage an archive by hand into a local `#cgo -L`
> directory, strip it with `gussetseal -strip-lto`:
>
> ```sh
> go run github.com/bharathvbcr/gusset/tools/gussetseal -strip-lto \
>     -o internal/native/libgusset.a engine/target/release/libgusset.a
> ```
>
> Stripping needs an `objcopy` that accepts `--remove-section`: `llvm-objcopy`, the
> `llvm-tools` rustup component (`rustup component add llvm-tools`), or `objcopy`
> from binutils on Linux. Every member and every global symbol is kept, and the
> output is written only after it re-reads clean.

```mermaid
flowchart LR
    subgraph OptionA ["Option A: pkg-config (installed umbrella archive)"]
        Build["cargo build --release\n(in umbrella crate)"] --> Install["make install ARCHIVE=umbrella/target/release/libgusset.a\nPREFIX=/opt/myservice (in a Gusset checkout)"]
        Install --> Artifacts["libgusset.a (yours)\ngusset.h\ngusset.pc"]
        Artifacts --> GoPkgConfig["PKG_CONFIG_PATH=/opt/myservice/lib/pkgconfig\ngo build -tags gusset_pkgconfig ./..."]
    end

    subgraph OptionB ["Option B: Direct Linker Flags"]
        CargoBuild["cargo build --release\n(in umbrella crate)"] --> OutputArchive["target/release/libgusset.a"]
        OutputArchive --> GoDirectLink["CGO_LDFLAGS='-L$PWD/engine/target/release'\ngo build ./..."]
    end
```

Pick one of the two supported ways out.

### Option A — pkg-config, for the umbrella archive you install

A Go binary links exactly one archive: the umbrella's (step 1). `-tags
gusset_pkgconfig` makes cgo ask `pkg-config gusset` for its flags, so the
`gusset.pc` it finds must describe *your* `libgusset.a`. Installing Gusset's own
archive does not work. It holds none of your engine's symbols, and the link fails
with `Undefined symbols ... _myservice_engine_init`.

So hand `make install` your archive. Run it in a Gusset checkout (the one your
`path` dependency points at, or a clone at the tag you depend on):

```bash
cargo build --release --manifest-path ./engine/Cargo.toml
make -C /path/to/gusset install \
  ARCHIVE="$PWD/engine/target/release/libgusset.a" PREFIX=/opt/myservice
PKG_CONFIG_PATH=/opt/myservice/lib/pkgconfig go build -tags gusset_pkgconfig ./...
```

`make install` strips LLVM bitcode from `ARCHIVE` via `internal/ltostrip` and
writes `libgusset.a` (your archive, not rebuilt), `gusset.h`, `gusset.pc` and
`gussetvet` under `PREFIX`; `LIBDIR`, `INCLUDEDIR`, `BINDIR` and `DESTDIR`
override where, and the `.pc` names the directories the files finally live in.
The version in it is Gusset's, read from `Cargo.toml`. Run it again after every
umbrella rebuild: the installed archive is a stripped copy. Paths with whitespace
are refused, because pkg-config cannot split them.

Go caches the link flags it got from `pkg-config` with the compiled cgo
package, and the cache key does not include them. Changing the prefix, or
installing a different archive into a prefix after a build that used another,
keeps linking the old `-L` directory (observed on Go 1.27.2: `library 'gusset'
not found` for a prefix that no longer exists, or `Undefined symbols` for the
wrong archive). Add `-a` to the first build after such a change:

```bash
PKG_CONFIG_PATH=/opt/myservice/lib/pkgconfig go build -a -tags gusset_pkgconfig ./...
```

`install.sh` (and `make install` without `ARCHIVE`) installs Gusset's own
archive. That is what you want for a C host or for Gusset's own diagnostic
engine, not for an adopter's Go binary.

### Option B — point the linker at the archive

Best when your umbrella crate's `target/release` is a build output of your own
repository:

```bash
cargo build --release --manifest-path ./engine/Cargo.toml
CGO_LDFLAGS="-L$PWD/engine/target/release" go build ./...
```

Both options are exercised by `tests/adopter/walkthrough.sh`, which extracts the
code blocks from this page, builds a toy adopter against a read-only copy of the
module that has no `target/` (the module-cache layout), and runs it. CI runs it
on Linux and macOS (`.github/workflows/adopter.yml`).

#### Invalidating Go's build cache when the static archive changes

Go's build cache hashes `.go` and `.c`/`.h` source files, not static `.a`
archives referenced via `#cgo LDFLAGS` or `CGO_LDFLAGS`. If you rebuild
`libgusset.a` without editing any Go file in your cgo shim package, `go build`
can serve the previously linked package from cache and keep running old Rust
code.

Mirror Gusset's own `internal/ffi/gen.go` pattern in your cgo shim package: run
a small `go:generate` helper after `cargo build` that hashes the linked
`libgusset.a` and writes a gitignored Go file containing that digest. When the
archive changes, the generated constant changes, and Go recompiles and relinks
the package without `go build -a`.

Add the directive to your cgo shim package (for example `internal/engine/archive_hash.go`):

```go
package engine

//go:generate go run gen_archive_hash.go
```

And a tiny `//go:build ignore` generator (`internal/engine/gen_archive_hash.go`):

```go
//go:build ignore

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	archive := filepath.Join("..", "..", "engine", "target", "release", "libgusset.a")
	data, err := os.ReadFile(archive)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", archive, err)
		os.Exit(1)
	}
	out := fmt.Sprintf("// Code generated by go generate; DO NOT EDIT.\n\npackage engine\n\nconst archiveHash = %q\n",
		fmt.Sprintf("%x", sha256.Sum256(data)))
	if err := os.WriteFile("zz_archive_hash.go", []byte(out), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write zz_archive_hash.go: %v\n", err)
		os.Exit(1)
	}
}
```

Add `zz_archive_hash.go` to `.gitignore` and run `go generate ./internal/engine`
after every `cargo build`.

#### Preventing Go–Rust commit skew in CI (and local sibling checkouts)

Gusset's startup ABI check (I6, ABI v2) verifies struct layouts, sizes,
alignments, and field offsets, not behavioral or semantic changes between two
commits that share ABI v2. If your repository tracks Gusset in both `go.mod`
and a Rust checkout (for example a `third_party/gusset` submodule or sibling
checkout), add a CI check that compares the 12-character commit prefix in
`go.mod` against `git rev-parse HEAD` of the Rust checkout:

```bash
go_rev="$(awk '/github\.com\/bharathvbcr\/gusset / { print $2; exit }' go.mod | awk -F- '{ print $NF }')"
rs_rev="$(git -C third_party/gusset rev-parse --short=12 HEAD)"
if [ "$go_rev" != "$rs_rev" ]; then
  echo "gusset commit skew: go.mod has ${go_rev}, third_party/gusset is at ${rs_rev}" >&2
  exit 1
fi
```

(If `go.mod` pins a release tag such as `v0.0.3` instead of a pseudo-version,
compare `git -C third_party/gusset describe --tags --exact-match` against that
tag.)

**Local sibling checkout caveat:** when developing against a local sibling
checkout via `go.mod` `replace` or Cargo `path = "../gusset/crates/gusset"`,
matching `HEAD` is not enough if the sibling worktree has uncommitted edits.
Check `git -C ../gusset status --porcelain` before cutting a reproducible build
or benchmark so dirty local state does not silently undermine a pinned build.

### Checking your shim with `gussetvet`

`make install` puts `gussetvet` in `BINDIR`. Run it across your module:

```bash
gussetvet ./...
```

`gussetvet` walks every package in your module, discovers C function declarations
from `import "C"` preambles automatically, and checks that each symbol carries
`#cgo noescape` and `#cgo nocallback` (R5), has a Go wrapper (R1), that nothing
in your module calls `C.free` (R4) or exports a Go callback (`//export`), and
that local `NewBuffer`/`CallBuffer`/`Submit` calls follow buffer lifetime and
ticket rules. Pass `-exports engine-exports.txt` if you want to override symbol
discovery with an explicit list (one symbol per line, `#` comments allowed).

## 4. Use the handle

```go
h, err := gusset.Open(gusset.WithPoolSize(4))   // <= gusset.MaxPoolSize
defer h.Close()

ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
defer cancel()

out, err := h.Call(ctx, payload)
```

Things worth knowing before you hit them:

- **Completions travel through a shared-memory ring.** `Open` calls
  `gusset_handle_ring`. Workers publish each record into a 128-byte slot and
  the reader polls it with atomic loads. The pipe wakes a reader that has
  parked (one 8-byte token of zeros) and carries a record only when the ring
  is full. A success of at most 48 bytes is inside that record, so a small
  `Call` does not call `gusset_take`. A C host that never attaches the ring
  keeps the pipe protocol. The ring stays valid until `gusset_ring_release`,
  which the Go reader calls after `Close`.
- **Pool size is bounded** at `gusset.MaxPoolSize` (1024). Each worker is an OS
  thread with an 8 MiB stack, so the request is refused rather than clamped: a
  caller who asked for 10,000 workers and silently got 1024 keeps the wrong
  capacity model.
- **A caught panic poisons the handle**, permanently. Every later call returns
  `ErrPoisoned`. `Close` and reopen is the only way out; that is the bulkhead, not
  a bug. The process-global engine registry is not reset by a poison; step 2,
  "After a poisoned handle", says when the adopter must clear and reinstall.
- **A deadline bounds the caller, not the work.** `Call` and `Wait` return
  `ctx.Err()` when your context expires, whatever the engine is doing. The pool
  permit stays with the still-running job until it actually stops, so a caller
  walking away never lets in-flight work exceed the pool size — which also means
  a pool whose jobs all outlive their deadlines is a pool with no free permits,
  and the next `Submit` will block until one comes back. That is backpressure
  working, not a stall.
- **Cancellation itself is cooperative**, and that is a separate thing. The flag
  is only read where your engine calls `ctx.check()`, so an engine that never
  checks runs to completion regardless — nothing is interrupted, the caller is
  simply no longer blocked on it. Call `ctx.check()` inside long loops if you
  want the work to stop early rather than merely be abandoned. Check once per
  chunk (for example `for chunk in data.chunks(4096) { ctx.check()?; … }`), not
  on every iteration: a branch in the hot loop stops LLVM from vectorizing it.
  Moving the check made the example engine's sum of squares faster, but the
  size of the speedup is not backed by a committed benchmark: only the chunked
  kernel is recorded (`bench/results/linux-amd64-vm/simd.txt`), and no run
  with the check inside the loop is committed (see
  [choosing](choosing.md)). Note that `gusset.Shutdown` will report an
  engine that never checks as still in flight when its drain budget expires.
- **Pick the vector width at run time for hot kernels.** A Rust library is
  built for the baseline target unless you say otherwise: on x86-64 that is
  SSE2, 128-bit vectors, while Go's `simd` package uses AVX2 or AVX-512 when
  the CPU has them. `-C target-cpu=native` fixes that only for the machine
  that built it. Compile the same loop several times under
  `#[target_feature]` and dispatch once per call instead:

  ```rust
  pub fn kernel(chunk: &[u8]) -> u32 {
      #[cfg(target_arch = "x86_64")]
      {
          if std::is_x86_feature_detected!("avx512bw") {
              // SAFETY: the CPU reports AVX-512BW.
              return unsafe { kernel_avx512(chunk) };
          }
          if std::is_x86_feature_detected!("avx2") {
              // SAFETY: the CPU reports AVX2.
              return unsafe { kernel_avx2(chunk) };
          }
      }
      kernel_portable(chunk)
  }

  #[inline(always)]
  fn kernel_portable(chunk: &[u8]) -> u32 {
      chunk.iter().map(|&b| (b as u32) * (b as u32)).sum()
  }

  #[cfg(target_arch = "x86_64")]
  #[target_feature(enable = "avx2")]
  fn kernel_avx2(chunk: &[u8]) -> u32 { kernel_portable(chunk) }

  #[cfg(target_arch = "x86_64")]
  #[target_feature(enable = "avx512f,avx512bw")]
  fn kernel_avx512(chunk: &[u8]) -> u32 { kernel_portable(chunk) }
  ```

  The detection is one cached load. On an AVX-512 host this took Gusset's
  diagnostic kernel well below its baseline-SSE2 build; the measured figures are
  in [choosing](choosing.md) (from `bench/results/linux-amd64-vm/`), and the
  kernel is `pool::sys::sum_squares_chunk`.
- **`Handle.Close` waits at most 30 seconds.** It cancels, then *joins* its
  worker threads. An engine that checks `JobContext::check` exits promptly and
  `Close` returns `nil`. If a worker is still inside an engine call at the
  deadline, `Close` returns an error rather than wedging the caller, and a
  background thread holds the Rust pool until that worker exits. The error does
  not mean the engine's memory is freed; do not unmap or reuse anything the
  engine still references. For a tighter bound, call `gusset.Shutdown(budget)`
  first and then `Close`: the cancel has already landed, so the join is short.
  `Shutdown` is process-wide and one-way.
- **Registering an engine can fail.** `gusset_core::register_engine` returns an
  error when the opcode is already registered (the first handler stays) and
  refuses opcode 0, which dispatch never looks up. Check the result at startup.
  `set_engine_handler` is the opposite: it replaces the global engine, so the last
  init wins. Handlers are process-global: a panic poisons the handle but leaves the
  hook, and `clear_engine_handlers` removes it (the recipe is in step 2).
- **A `Submit` nobody waits on does not hold a permit.** The permit returns when
  the reader stores the result; the result stays until `Wait`, `Discard` or
  `Close`. Nothing bounds how many pile up, and one over 4 KiB is Rust memory
  the Go GC cannot see, so a fire-and-forget caller must `Discard` each ticket
  it will not `Wait` on. `Discard` drops the result only; the work still runs.
- **A ticket has exactly one waiter.** `Wait` on an unknown ticket returns
  `ErrUnknownTicket`; a second concurrent `Wait` on the same ticket returns
  `ErrTicketBusy`. Both used to park the caller forever, ignoring its context.
- **`Buffer.Bytes()` returns Rust memory.** The Go garbage collector does not trace
  it, and holding the slice does not keep the `Buffer` alive. Keep the `*Buffer`
  reachable for as long as you use its bytes, and do not use a slice after `Free`
  or `Handle.Close`. A `*Buffer` keeps its `*Handle` reachable, so a
  handle cannot be collected, and closed, while one of its buffers is still in use.
- **Buffers are 64-byte aligned on every path.** That includes a `WaitBuffer`
  result of 4 KiB or less that the engine returned as bytes, which is carried in
  aligned Go memory (`ID() == 0`): it owns nothing in Rust, so
  `Stats().LiveBytes` does not count it, it needs no cleanup beyond `Free`, and
  it also survives a poisoned handle rather than being lost. A result over
  4 KiB, or one the engine returned in a Rust buffer of its own
  (`JobOutput::Buffer` or `JobOutput::Allocated`) at any size, is Rust memory
  (`ID() != 0`) and counts.
- **Choose inline vs. `Buffer` transport with `gusset.MaxInlineBytes`.** Inline
  inputs up to `gusset.MaxInlineBytes` (4096 bytes) are copied during `Call` /
  `Submit`; larger inputs return `ErrInputTooLarge` and must travel in a
  Rust-owned `*Buffer`. Branch on `gusset.MaxInlineBytes` instead of duplicating
  `4096` in your caller:

  ```go
  func invoke(ctx context.Context, h *gusset.Handle, frame []byte) ([]byte, error) {
      if len(frame) <= gusset.MaxInlineBytes {
          return h.Call(ctx, frame)
      }
      in, err := h.NewBuffer(len(frame))
      if err != nil {
          return nil, err
      }
      defer in.Free()
      copy(in.Bytes(), frame)

      out, err := h.CallBuffer(ctx, in)
      if err != nil {
          return nil, err
      }
      defer out.Free()
      return append([]byte(nil), out.Bytes()...), nil
  }
  ```

- **Trace propagation is explicit.** Attach a value implementing
  `TraceID() [16]byte` / `SpanID() [8]byte` under `gusset.SpanContextKey`.

### Production integration recipes

#### Structured error prefixes over `Result<R, String>`

`gusset_core::set_engine_handler` and `gusset_core::register_engine` return
`Result<R, String>`, so engine errors cross the C ABI as `*gusset.Error` with
`Code == gusset.ErrGeneric.Code` and the string in `Msg`. To recover typed
domain errors in Go without changing the C ABI, prefix every domain error in
Rust with a stable `CODE: ` tag and split it back out in Go:

```rust
fn run_domain(input: &[u8]) -> Result<Vec<u8>, String> {
    if input.is_empty() {
        return Err("INVALID_INPUT: payload must not be empty".to_string());
    }
    if input.len() > 64 * 1024 {
        return Err("PAYLOAD_TOO_LARGE: exceeds 64 KiB domain cap".to_string());
    }
    Ok(input.to_vec())
}
```

```go
var (
	ErrInvalidInput    = errors.New("invalid input")
	ErrPayloadTooLarge = errors.New("payload too large")
)

func classifyEngineError(err error) error {
	var ge *gusset.Error
	if !errors.As(err, &ge) || ge.Code != gusset.ErrGeneric.Code {
		return err
	}
	code, detail, ok := strings.Cut(ge.Msg, ": ")
	if !ok {
		return err
	}
	switch code {
	case "INVALID_INPUT":
		return fmt.Errorf("%w: %s", ErrInvalidInput, detail)
	case "PAYLOAD_TOO_LARGE":
		return fmt.Errorf("%w: %s", ErrPayloadTooLarge, detail)
	default:
		return err
	}
}
```

#### `!cgo` wire-parity fallbacks

If your service also builds with `CGO_ENABLED=0` (`!cgo`) using a pure-Go
fallback engine, run the **same** wire encode, frame-limit validation, and
decode path around the fallback rather than passing Go structs directly. That
way malformed payloads, size caps, and round-trip invariants behave identically
in `cgo` and `!cgo` builds:

```go
//go:build !cgo

package engine

import "context"

func (e *Engine) Execute(ctx context.Context, req Request) (Response, error) {
	frame, err := encodeRequest(req)
	if err != nil {
		return Response{}, err
	}
	if err := validateWireLimits(frame); err != nil {
		return Response{}, err
	}
	rawResp, err := runPureGoFallback(ctx, frame)
	if err != nil {
		return Response{}, err
	}
	return decodeResponse(rawResp)
}
```

#### Dedicated-opcode `SelfTest` panic containment probe

To verify at startup or in deployment smoke tests that the Rust panic firewall
(I1/I2/R10) is active in the linked binary, register a dedicated nonzero opcode
that panics on demand, and invoke it on a **throwaway handle** (never a
production handle, because a caught panic permanently poisons that handle):

```rust
const OP_SELFTEST: u32 = 0xFFFF;

fn register_selftest() -> Result<(), String> {
    gusset_core::register_engine(OP_SELFTEST, |_ctx, _input| -> Result<Vec<u8>, String> {
        panic!("gusset selftest panic probe");
    })
}
```

```go
const opSelfTest uint32 = 0xFFFF

// SelfTest proves the linked archive catches Rust panics and poisons only the
// throwaway probe handle.
func SelfTest(ctx context.Context) error {
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithOpcode(opSelfTest))
	if err != nil {
		return fmt.Errorf("selftest open: %w", err)
	}
	defer h.Close()

	if _, err := h.Call(ctx, []byte("probe")); !errors.Is(err, gusset.ErrPanic) {
		return fmt.Errorf("selftest expected ErrPanic, got %v", err)
	}
	if _, err := h.Call(ctx, []byte("after-panic")); !errors.Is(err, gusset.ErrPoisoned) {
		return fmt.Errorf("selftest expected ErrPoisoned after panic, got %v", err)
	}
	return nil
}
```

## 5. Zero-copy output with the stable `Allocator` trait (Rust 1.100+)

When your umbrella crate builds with Rust 1.100 or newer, `gusset_core::BufferAlloc`
implements `std::alloc::Allocator`. Build a large output directly in buffer memory
and return it. Gusset hands that allocation to Go as the result buffer. There is
no copy on the worker and none on the cgo thread, and the memory is 64-byte
aligned:

```rust
use gusset_core::{BufferAlloc, JobOutput};

gusset_core::register_engine(7, |ctx, input| {
    let mut out: Vec<u8, BufferAlloc> = Vec::new_in(BufferAlloc);
    out.try_reserve(estimate(input)).map_err(|e| e.to_string())?; // fallible
    render_into(&mut out, input, ctx)?;
    Ok(JobOutput::from(out))
});
```

- **Grow fallibly.** Use `try_reserve`. If an infallible `push` or `extend`
  cannot allocate, it aborts the whole process, Go included, and no panic
  firewall can catch an abort. The 1 GiB buffer ceiling is checked when Gusset
  adopts the output, not inside the allocator, for the same reason.
- **Accounting stays exact.** `BufferAlloc` bytes are counted once in
  `gusset.Stats()`, whether or not you install `Counting` as the global
  allocator. `Counting<A>` also works as a per-collection allocator. Wrap
  `System` or an arena with it, not a proxy for `Global`:
  `Vec::new_in(Counting::new(System))`.
- **Spare capacity is kept, not reallocated away.** Go sees `len`, and
  `Stats()` counts `capacity`. Call `shrink_to_fit` yourself if the slack
  matters. Capacity above 1 GiB is not adopted: the bytes are copied out and
  the oversized allocation freed.
- **No gate is needed.** Gusset's `rust-version` is 1.100, so the stable
  `Allocator` trait is always there: `gusset_core::ALLOCATOR_API` is `true`, and
  `BufferAlloc`, `Counting<A>` as an `Allocator` and `JobOutput::Allocated` are
  always compiled in. There is no build probe, no `cfg(gusset_allocator_api)` and
  no `GUSSET_ALLOCATOR_API` switch. `gusset` still declares `links = "gusset"` and
  publishes `DEP_GUSSET_ALLOCATOR_API=1` to direct dependents, so a `build.rs`
  written for the older gate keeps working; a new engine crate needs none.
  `crates/gusset-example` is an rlib example engine in this workspace, not a
  second staticlib to link beside `libgusset.a`; its opcode 13 is the pattern above.
- **`JobOutput` is `#[non_exhaustive]`.** A new variant is not a
  breaking change, so an exhaustive `match` needs a `_ =>` arm.
- **Do not write to an input `Buffer` while its job runs.** The engine reads
  it as a Rust `&[u8]`; a concurrent Go write is a data race. Reading is fine.
- **Gusset's workers block SIGPIPE.** A completion write to a closed pipe
  returns EPIPE, and the handle then refuses new work, instead of the signal
  terminating your process. A C host should still close its read end only
  after `gusset_handle_close`.

---

## What the DevCouncil run measured

DevCouncil's `go_orchestrator` reaches its Rust kernel by spawning a subprocess per
call; its own `proc.go` documents the cost, including that a `Start` blocked in the
kernel falls outside both the context bound and `Cmd.WaitDelay`.

Adopting Gusset for `dc-glob` (`pub fn matches(pattern, name) -> bool`), on
darwin/arm64, Go 1.27.1, Rust 1.98.0:

| Check | Result |
| :--- | :--- |
| 13 glob cases through the FFI boundary | identical to Python `fnmatch.fnmatchcase`, 0 mismatches |
| 4 malformed payloads (short, truncated, over-long length, invalid UTF-8) | all returned as engine errors, none panicked, handle not poisoned |
| 12,800 calls from 64 concurrent goroutines, pool size 4 | 0 failures. Cold start 224 ms (~57k calls/sec); steady state 64–74 ms across four runs (~173k–199k calls/sec) |
| OS threads during that load | 8–10, against 64 concurrent callers (I4: callers park on the Go semaphore) |
| Expired context | refused before reaching the engine |

The thread count is the invariant worth watching: 64 concurrent Go callers produced
8–10 OS threads, because callers queue on Gusset's semaphore rather than each
pinning an M inside a cgo call.

These are historical throughput numbers for this workload on this machine,
recorded once with the toolchain named above and with no raw output committed,
not a benchmark result under R15 (nothing regenerates or checks them) — `dc-glob` is microseconds of work, so the figure is dominated by
boundary overhead, which is exactly what makes it a useful check on the boundary and
a poor proxy for a real engine. The point of comparison is not the absolute rate but
that the same work previously cost one process spawn per call.
