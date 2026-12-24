.PHONY: all linked-target-dir build test acceptance test-uniffi-link bench bench-crossover bench-scaling bench-baselines bench-wasm bench-dispatch bench-alloc-counters bench-adversarial soak loadgen-stress loadgen-soak lint alloc-gate check-specs ci-local docs docs-check cross fuzz clean install install-build uninstall

GOBIN := $(shell go env GOBIN)
ifeq ($(GOBIN),)
GOBIN := $(shell go env GOPATH)/bin
endif
export PATH := $(GOBIN):$(PATH)

PREFIX ?= $(shell if [ -w /usr/local ]; then echo /usr/local; else echo $(HOME)/.local; fi)
LIBDIR ?= $(PREFIX)/lib
INCLUDEDIR ?= $(PREFIX)/include
BINDIR ?= $(PREFIX)/bin
PKGCONFIGDIR ?= $(LIBDIR)/pkgconfig
# Staging root for packagers. Every file lands under $(DESTDIR)<dir>; the
# generated gusset.pc names the final <dir>, never DESTDIR.
DESTDIR ?=

# Cargo's output directory, as cargo itself resolves it from the environment.
TARGET_DIR ?= $(if $(CARGO_TARGET_DIR),$(CARGO_TARGET_DIR),target)

# The archive `install` puts at $(LIBDIR)/libgusset.a. By default Gusset's own,
# built here. Pass ARCHIVE=<umbrella>/target/release/libgusset.a to install the
# adopter's umbrella archive instead (docs/adoption.md, Option A): that is the
# only archive a Go binary can link, so it is the one gusset.pc must describe.
# An explicit ARCHIVE is not rebuilt.
INSTALL_BUILD := $(if $(filter undefined,$(origin ARCHIVE)),install-build)
ARCHIVE ?= $(TARGET_DIR)/release/libgusset.a

# The one place the version is typed is [workspace.package] in Cargo.toml.
# `cargo pkgid` prints path+file:///.../crates/gusset#0.0.2 (or #gusset@0.0.2).
# HASH, not a literal '#': GNU Make 3.81 (macOS's make) reads '#' inside
# $(shell …) as a comment and stops with "unterminated call to function".
HASH := \#
GUSSET_VERSION = $(shell cargo pkgid -p gusset 2>/dev/null | sed 's/.*[$(HASH)@]//')

all: build

# The directory cargo must write into. internal/ffi/gen.go reads the first
# libgusset.a it finds in ./target/release, then ./target/debug, and stages a
# copy with its LLVM bitcode removed in ./target/gusset, the only directory
# internal/ffi/ffi.go links from (the go command refuses the bitcode in a local
# -L directory, GO-2026-6853). A target that runs `cargo build` and then links Go
# against the result is only honest when cargo wrote into ./target: with
# CARGO_TARGET_DIR=/x, cargo builds /x/release/libgusset.a, gen.go stages
# whatever ./target still holds (an old archive, or nothing), and the hash
# describes that old archive. Those targets refuse instead, naming both archives.
# `install` honours CARGO_TARGET_DIR (ARCHIVE above) and does not link Go
# against the archive, so it does not take this check.
LINKED_TARGET_DIR := $(CURDIR)/target
TARGET_DIR_REFUSAL = cargo builds $(abspath $(TARGET_DIR))/release/libgusset.a \
	but gen.go reads $(LINKED_TARGET_DIR)/release/libgusset.a (then debug) and stages it for internal/ffi to link \
	(CARGO_TARGET_DIR=$(CARGO_TARGET_DIR)). Unset CARGO_TARGET_DIR for this target \
	or set it to $(LINKED_TARGET_DIR)

# $(error) rather than a shell test, so `make -n build` refuses too: a dry run
# that prints a plan which would link the wrong archive is the same lie.
linked-target-dir:
	$(if $(filter-out $(LINKED_TARGET_DIR),$(abspath $(TARGET_DIR))),$(error $(TARGET_DIR_REFUSAL)))

build: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	go build ./...

# Installing builds the archive and gussetvet only. `build` is not a
# dependency: an install needs the archive, not a Go tree linked against it,
# and it honours a CARGO_TARGET_DIR that `build` refuses. It also runs no
# `go generate`, so it writes nothing into the source tree.
install-build:
	cargo build --locked --release

# Shell-quote a make value: 'it'\''s'.
shq = '$(subst ','\'',$(1))'

# gusset.pc is rendered and installed atomically by tools/ci/cigate install-pc
# (temp file in $(DESTDIR)$(PKGCONFIGDIR), literal substitution so `|`, `&`,
# and `\` are preserved byte for byte, checked chmod 0644, fsync, and rename).
# pkg-config splits Libs and Cflags on whitespace, so a directory with
# whitespace in it is refused rather than installed as a file that cannot be used.
install: $(INSTALL_BUILD)
	@version=$(call shq,$(GUSSET_VERSION)); \
	case "$$version" in [0-9]*.[0-9]*.[0-9]*) ;; \
		*) echo "install: cannot read the version from Cargo.toml (cargo pkgid gave '$$version')" >&2; exit 1;; esac; \
	for d in $(call shq,$(LIBDIR)) $(call shq,$(INCLUDEDIR)); do \
		case "$$d" in *[[:space:]]*) echo "install: '$$d' contains whitespace; pkg-config cannot use it" >&2; exit 1;; esac; \
	done; \
	[ -f $(call shq,$(ARCHIVE)) ] || { echo "install: archive $(call shq,$(ARCHIVE)) does not exist" >&2; exit 1; }; \
	go -C tools/gussetvet build -o $(call shq,$(abspath $(TARGET_DIR)))/gussetvet . || exit 1; \
	install -d $(call shq,$(DESTDIR)$(LIBDIR)) $(call shq,$(DESTDIR)$(INCLUDEDIR)) \
		$(call shq,$(DESTDIR)$(BINDIR)) $(call shq,$(DESTDIR)$(PKGCONFIGDIR)) || exit 1; \
	stage_dir=$$(mktemp -d) || exit 1; \
	trap 'rm -rf "$$stage_dir"' EXIT; \
	go run ./tools/gussetseal -stage -o "$$stage_dir/libgusset.a" $(call shq,$(ARCHIVE)) >/dev/null || exit 1; \
	install -m 644 "$$stage_dir/libgusset.a" $(call shq,$(DESTDIR)$(LIBDIR))/libgusset.a || exit 1; \
	install -m 644 internal/ffi/gusset.h $(call shq,$(DESTDIR)$(INCLUDEDIR))/gusset.h || exit 1; \
	install -m 755 $(call shq,$(TARGET_DIR))/gussetvet $(call shq,$(DESTDIR)$(BINDIR))/gussetvet || exit 1; \
	go run ./tools/ci/cigate install-pc \
		-in gusset.pc.in \
		-out $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc \
		-libdir $(call shq,$(LIBDIR)) \
		-includedir $(call shq,$(INCLUDEDIR)) \
		-version "$$version" || exit 1; \
	echo "Gusset $$version installed to" $(call shq,$(DESTDIR)$(PREFIX))

uninstall:
	@rm -f $(call shq,$(DESTDIR)$(LIBDIR))/libgusset.a
	@rm -f $(call shq,$(DESTDIR)$(INCLUDEDIR))/gusset.h
	@rm -f $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc
	@rm -f $(call shq,$(DESTDIR)$(BINDIR))/gussetvet
	@echo Gusset uninstalled from $(call shq,$(DESTDIR)$(PREFIX))

test: linked-target-dir
	cargo test --locked --workspace
	cargo test --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target
	go generate ./internal/ffi
	go test -v ./...
	go -C tools/gussetvet test -v ./...

# Fail-closed tiered E2E acceptance suite (tests/e2e, tiers 1-5).
acceptance:
	go run ./tools/ci/acceptance -tier all

# The typed Go client of examples/uniffi_bindgen_go against its compiled Rust
# engine, through a real handle. The example crate is the umbrella of
# docs/adoption.md step 1: its libgusset.a holds Gusset and the engine, the one
# unsealed staticlib R14 allows. CGO_LDFLAGS comes before internal/ffi's own -L,
# so -lgusset resolves to the umbrella and target/'s archive is never opened;
# if it were, the shim's init_uniffi_engine would be undefined and the link
# would fail. --target-dir pins the umbrella's output, so a global
# CARGO_TARGET_DIR cannot land it on top of Gusset's own libgusset.a. Nothing
# here builds target/ or regenerates internal/ffi's archive hash. -count=1: the
# test registers the engine and replays the golden counters, both process-wide.
#
# The Go build cache does not hash the archive the linker reads (internal/ffi/
# gen.go exists for that reason, and it hashes only target/{release,debug}/
# libgusset.a, never this umbrella). This recipe's own form, a plain
# `go test -count=1`, relinks every time (measured on go1.27.3: two identical
# runs both ran the linker), so it never links a stale archive. A cached link
# does exist for `go test -c -o <file>` when that output file already exists,
# and then it skipped the linker after a byte of the archive changed. The
# recipe therefore also hashes the umbrella and passes the digest in -ldflags,
# which the link's cache key includes: it costs nothing here and keeps the
# recipe safe if it is ever changed to a form that caches the link. The -X
# names no real variable, which the linker ignores; the value is only a cache
# key. tests/ci/uniffi_link_cache_test.go holds the recipe to this.
#
# The recipe's -ldflags replaces any -ldflags in GOFLAGS for this one command:
# go applies GOFLAGS first and an explicit flag after it, and the later
# -ldflags wins whole (they are not merged). A developer's -ldflags in
# GOFLAGS therefore does not reach this link. Everything else in GOFLAGS
# (-race, -tags, ...) still applies. Pass extra linker flags through the
# recipe, not GOFLAGS, if this link needs them.
UNIFFI_UMBRELLA := examples/uniffi_bindgen_go/rust/target/debug/libgusset.a
UNIFFI_STAGED_DIR := examples/uniffi_bindgen_go/rust/target/gusset
UNIFFI_STAGED := $(UNIFFI_STAGED_DIR)/libgusset.a

test-uniffi-link:
	cargo build --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target
	go -C tools/gussetvet run . -tags gusset_uniffi_engine "$(CURDIR)/examples/uniffi_bindgen_go"
	umbrella_sha=$$(go run ./tools/gussetseal -stage -o $(UNIFFI_STAGED) $(UNIFFI_UMBRELLA)); \
	test $${#umbrella_sha} -eq 64 || { echo "cannot stage $(UNIFFI_UMBRELLA); run: cargo build --locked --manifest-path examples/uniffi_bindgen_go/rust/Cargo.toml --target-dir examples/uniffi_bindgen_go/rust/target" >&2; exit 1; }; \
	CGO_LDFLAGS="-L$(CURDIR)/$(UNIFFI_STAGED_DIR)" go test -count=1 -tags gusset_uniffi_engine -ldflags "-X github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go.umbrellaSHA256=$$umbrella_sha" -v ./examples/uniffi_bindgen_go/...

# -count=10: benchstat refuses to quote a confidence interval below 6 samples, and
# the committed data used to have 5 — so every README figure was a point estimate
# with no dispersion behind it.
BENCH_COUNT ?= 10

# The sweep's own repetition count, lower than BENCH_COUNT because each of its
# repetitions is four concurrency levels up to 2048 callers rather than a 1s
# time budget — but never below 6, for the reason above.
SCALING_COUNT ?= 6

# Isolated single-count processes per transport for BenchmarkThreadPressure.
# Never below 6 so benchstat and benchplot can compute 95% confidence intervals
# without thread-count inheritance across repetitions.
PRESSURE_COUNT ?= 6

# Every recording goes through bench/record.sh. It holds a lock so a second run
# refuses instead of interleaving, checks that no other Go benchmark is running,
# measures CPU idle before and after, runs each arm in its own process into its
# own temporary file, and only then assembles the published file with a
# provenance header naming what it checked. A run that fails any of those writes
# nothing at all, leaving the previous honest measurement in place.
#
# A script rather than recipe lines because Make runs each line in its own
# shell, so a lock held across several commands and a trap that survives an
# interrupt cannot be written here. The lock is the part that mattered: two
# working sessions on this checkout each ran a recording target, both appended
# to one results file, and a third benchmark process competed for the same
# cores. Nothing about that requires a mistake — it is what a shared checkout
# does — which is why the fix has to be mechanical rather than a rule about
# being careful.
BENCH_RESULTS ?= bench/results/$(shell go env GOOS)-$(shell go env GOARCH)-go$(shell go env GOVERSION | sed 's/^go//')-rust$(shell rustc --version | cut -d' ' -f2).txt

bench: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	RECORD_DIR=. RECORD_PKG=./bench bench/record.sh $(BENCH_RESULTS) 1s $(BENCH_COUNT) .

# Raw blocking cgo versus Gusset on byte-identical work.
#
# A separate target, a separate module and a separate results directory.
# Separate module because Go forbids cgo in _test.go files and neither
# libffibench nor a benchmark-only Gusset dependency belongs in the main
# module's build graph. Separate directory because tools/benchdoc refuses to run
# when bench/results holds more than one .txt — it will not guess which platform
# the README is describing — and these are a different measurement, not another
# platform's copy of the same one.
#
# The thread-pressure half runs a fixed iteration count rather than a time
# budget: each iteration dispatches 512 concurrent calls, so a 1s budget would
# take minutes to no extra effect.
BENCHTIME ?= 1s
CROSS_SUFFIX ?= $(shell go env GOOS)-$(shell go env GOARCH)-go$(shell go env GOVERSION | sed 's/^go//')-rust$(shell rustc --version | cut -d' ' -f2).txt
# One directory per platform: benchplot charts exactly one recording from each and
# refuses two in one place. darwin/arm64 is the top level; anything else gets its
# own folder, of which benchplot reads linux-amd64.
CROSS_PLATFORM := $(shell go env GOOS)-$(shell go env GOARCH)
CROSS_DIR ?= bench/results/crossover$(if $(filter-out darwin-arm64,$(CROSS_PLATFORM)),/$(CROSS_PLATFORM))
bench-crossover: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	@# Each (shape, transport) arm in its own process.
	@#
	@# Not tidiness: a parallel blocking-cgo arm leaves a few hundred Ms behind,
	@# Go never destroys an M, and every arm that runs afterwards in that process
	@# pays for them. Whether that effect is large enough to matter here has not
	@# been measured — the file that was cited as proof of it turned out to have
	@# been written by two concurrent recordings, so its "degradation" was
	@# unattributable. The isolation stays because the cost is one process per
	@# arm and the alternative is unfalsifiable.
	@#
	@# One output file for the in-process arms in bench/seed/go, and one for the
	@# out-of-process IsolateIPC arm in internal/isolate (keeping internal/isolate
	@# behind Go's internal package boundary); record.sh assembles each file's
	@# arms after they all pass.
	bench/record.sh $(CROSS_DIR)/transport-$(CROSS_SUFFIX) $(BENCHTIME) $(BENCH_COUNT) \
		CrossoverSerial/PureGo CrossoverSerial/RawCgo CrossoverSerial/SemCgo CrossoverSerial/Gusset \
		CrossoverParallel/PureGo CrossoverParallel/RawCgo CrossoverParallel/SemCgo CrossoverParallel/Gusset
	RECORD_DIR=. RECORD_PKG=./internal/isolate bench/record.sh $(CROSS_DIR)/isolate-$(CROSS_SUFFIX) $(BENCHTIME) $(BENCH_COUNT) \
		CrossoverSerial/IsolateIPC CrossoverParallel/IsolateIPC
	@# One transport per file, and one isolated -count=1 process per repetition.
	@#
	@# This measures threads, not time, and Go never destroys an M — so every
	@# thread a run creates is still there for the next one. Both transports in
	@# one file would make the Gusset figure inherit the ~200 threads blocking
	@# cgo just created, and -count>1 in a single process would make every
	@# repetition after the first read a delta of zero against threads its own
	@# predecessor made. RECORD_ISOLATE_REPS=1 spawns PRESSURE_COUNT separate
	@# single-count processes per transport and assembles them into one certified
	@# recording with repeat-run spread.
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-rawcgo-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/RawCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-semcgo-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/SemCgo'
	RECORD_ISOLATE_REPS=1 bench/record.sh $(CROSS_DIR)/threads-gusset-$(CROSS_SUFFIX) 5x $(PRESSURE_COUNT) \
		'ThreadPressure/10000000it/Gusset'

# The concurrency sweep the thread-cost chart is drawn from.
#
# bench-crossover answers "does blocking cgo grow the thread pool" at one
# concurrency level. The curve is what tells the shapes apart: blocking cgo
# tracking concurrency against SemCgo and Gusset tracking the pool. `tools/benchplot`
# reads these files.
#
# Isolation matters more here than anywhere else. Multiple transports in one
# process make every row report the same inherited high-water mark, and the
# chart then draws identical flat lines, which reads as "cgo is fine". The
# benchmark withholds its absolute peak once it sees a second transport in the
# process, so a contaminated run now fails benchplot rather than charting a
# false result.
bench-scaling: linked-target-dir
	cargo build --locked --release -p gusset
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	go generate ./internal/ffi
	@# Repeated, unlike the thread-pressure target's -count=1.
	@#
	@# Repetitions of the *same* transport in one process are safe here in a way
	@# a second transport is not: the peak they inherit is one this transport
	@# caused, and benchplot takes a median. Without repetitions there is nothing
	@# to take a median of, and a single unlucky run goes straight into a chart —
	@# the first recorded sweep had a 2048-concurrency outlier at 4.5s against a
	@# true value near 0.97s, which would have drawn Gusset as 4.5x slower than
	@# blocking cgo at high concurrency. It is not.
	@#
	@# SCALING_COUNT, not 5. This target was written with -count=5, which is one
	@# below the threshold named forty lines up: benchstat will not quote a
	@# confidence interval under 6 samples, and it duly answered
	@# "need >= 6 samples" for every row of this sweep. A median with no
	@# dispersion behind it is the defect BENCH_COUNT already exists to prevent,
	@# reintroduced in the target that was added later.
	bench/record.sh $(CROSS_DIR)/scaling-rawcgo-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/RawCgo'
	bench/record.sh $(CROSS_DIR)/scaling-semcgo-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/SemCgo'
	bench/record.sh $(CROSS_DIR)/scaling-gusset-$(CROSS_SUFFIX) 3x $(SCALING_COUNT) \
		'ThreadScaling/Gusset'

# Ecosystem transport baselines: PureGo, RawCgo, SemCgo, Gusset, IsolateIPC,
# WasmWazero, and GrpcSidecar on the identical rs_spin workload.
#
# Lives in an isolated module (bench/baselines/go.mod) and Rust workspace
# (bench/baselines/rs/Cargo.toml) so wazero and gRPC never enter the root
# module or bench/seed/go. Every transport arm runs in its own process through
# bench/record.sh, and thread-pressure arms write one file per transport so Go
# OS threads created by one runtime never contaminate another.
BASELINES_BENCHTIME ?= 500ms
BASELINES_COUNT ?= 6
BASELINES_TRANSPORTS := PureGo RawCgo SemCgo Gusset IsolateIPC WasmWazero GrpcSidecar
bench-baselines: linked-target-dir
	cargo build --locked --release
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	rustup target add wasm32-unknown-unknown
	cargo build --locked --release --manifest-path bench/baselines/rs/Cargo.toml -p spin-cdylib --target wasm32-unknown-unknown
	cargo build --locked --release --manifest-path bench/baselines/rs/Cargo.toml -p grpc-spin-server
	go generate ./internal/ffi
	mkdir -p bench/results/baselines
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh \
		bench/results/baselines/transport-$(CROSS_SUFFIX) $(BASELINES_BENCHTIME) $(BASELINES_COUNT) \
		BaselinesSerial/PureGo BaselinesSerial/RawCgo BaselinesSerial/SemCgo BaselinesSerial/Gusset \
		BaselinesSerial/IsolateIPC BaselinesSerial/WasmWazero BaselinesSerial/GrpcSidecar \
		BaselinesParallel/PureGo BaselinesParallel/RawCgo BaselinesParallel/SemCgo BaselinesParallel/Gusset \
		BaselinesParallel/IsolateIPC BaselinesParallel/WasmWazero BaselinesParallel/GrpcSidecar
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-purego-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/PureGo'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-rawcgo-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/RawCgo'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-semcgo-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/SemCgo'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-gusset-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/Gusset'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-isolateipc-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/IsolateIPC'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-wasmwazero-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/WasmWazero'
	RECORD_DIR=bench/baselines RECORD_PKG=. bench/record.sh bench/results/baselines/threads-grpcsidecar-$(CROSS_SUFFIX) 3x 1 'BaselinesThreadPressure/GrpcSidecar'

# Raw blocking cgo, native Gusset, and pure-Go Wasm (wazero) on byte-identical
# rs_spin work. Lives in its own module (bench/wasm/go.mod) so wazero never
# enters the main module's build graph, and writes into bench/results/wasm/ so
# tools/benchdoc still sees a single top-level results file in bench/results/.
bench-wasm: linked-target-dir
	cargo build --locked --release
	CARGO_PROFILE_RELEASE_LTO=false cargo build --locked --release -p ffibench --target-dir bench/seed/rs/target
	rustup target add wasm32-unknown-unknown
	cargo build --locked --release --target wasm32-unknown-unknown --manifest-path bench/wasm/rs/Cargo.toml
	go generate ./internal/ffi
	RECORD_DIR=bench/wasm RECORD_PKG=. bench/record.sh bench/results/wasm/spin-$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		WasmSpin/RawCgo WasmSpin/Gusset WasmSpin/Wazero

# The in-process dispatch comparison, crates/gusset/benches/dispatch.rs: the
# diagnostic engine against registered engines, opcode 0 and nonzero. A cargo
# arm of record.sh, so it takes the same lock, idle checks and provenance header
# as the Go arms. COUNT is the bench's --rounds (its floor is 10); BENCHTIME does
# not apply. cargo bench builds its own binary and links no Go, so this target
# needs neither the linked archive nor `cargo build --release`. A subdirectory
# for the reason bench-crossover has one: benchdoc reads bench/results/*.txt as
# one platform's copy of one measurement.
bench-dispatch:
	RECORD_DIR=. bench/record.sh bench/results/dispatch/$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		cargo:gusset/dispatch

# The allocator accounting counters under parallel load,
# crates/gusset/benches/alloc_counters.rs: count_buffer_alloc and
# count_buffer_dealloc from 1, 2, 4 and 8 threads. The same kind of cargo arm as
# bench-dispatch, so the same notes apply. The Go side of this measurement is
# BenchmarkBufferAllocParallel, recorded by `make bench`; to A/B a change to the
# counters, record that one with RECORD_VARIANTS instead (a cargo arm cannot be a
# variant arm).
bench-alloc-counters:
	RECORD_DIR=. bench/record.sh bench/results/alloc-counters/$(CROSS_SUFFIX) 1s $(BENCH_COUNT) \
		cargo:gusset/alloc_counters

# Tier 1 adversarial benchmarks: oversubscribed tail latency, concurrent
# deadline storms, panic-firewall overhead under contention, 1-64 MiB payload
# transfers, and GOMEMLIMIT/GC pacing. Each arm runs in its own process via
# bench/record.sh and writes into bench/results/adversarial/ so tools/benchdoc
# never sees extra top-level .txt files. ADVERSARIAL_COUNT defaults to 6 so
# benchstat quotes confidence intervals.
ADVERSARIAL_COUNT ?= 6
ADVERSARIAL_BENCHTIME ?= 500ms
bench-adversarial: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	RECORD_DIR=. RECORD_PKG=./bench/adversarial bench/record.sh \
		bench/results/adversarial/adversarial-$(CROSS_SUFFIX) \
		$(ADVERSARIAL_BENCHTIME) $(ADVERSARIAL_COUNT) \
		BenchmarkAdversarialTailLatency \
		BenchmarkAdversarialDeadlineStorm \
		BenchmarkAdversarialPanicFirewall \
		BenchmarkAdversarialLargePayload \
		BenchmarkAdversarialMemLimitGC

# Tier 2 standalone soak harness: sustained mixed-workload traffic checking RSS
# growth, open FD leaks, Rust LiveBytes growth, ring stalls, and rolling p99
# latency drift.
SOAK_DURATION ?= 30s
soak: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	go run ./tools/soak -duration $(SOAK_DURATION)

# Open-loop adversarial stress and soak harness (tools/loadgen).
# Writes JSON time-series reports into target/loadgen/ so bench/results/*.txt
# and tools/benchdoc / tools/benchplot stay untouched.
LOADGEN_DIR ?= target/loadgen
LOADGEN_STRESS_DURATION ?= 5s

loadgen-stress: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	@mkdir -p $(LOADGEN_DIR)
	@for s in oversubscribed deadline-storm panic-storm large-transfer memlimit; do \
		echo "== loadgen stress: $$s ($(LOADGEN_STRESS_DURATION))"; \
		go run ./tools/loadgen run --scenario=$$s --duration=$(LOADGEN_STRESS_DURATION) --out=$(LOADGEN_DIR)/$$s.json || exit 1; \
		go run ./tools/loadgen compare --max-rss-slope-mib-per-min=0 --max-fd-delta=16 --max-ring-stalls=0 --max-unexpected-errors=0 $(LOADGEN_DIR)/$$s.json || exit 1; \
	done

loadgen-soak: linked-target-dir
	cargo build --locked --release
	go generate ./internal/ffi
	@mkdir -p $(LOADGEN_DIR)
	go run ./tools/loadgen run --scenario=soak-mixed --duration=$(SOAK_DURATION) --out=$(LOADGEN_DIR)/soak.json
	go run ./tools/loadgen compare --max-rss-slope-mib-per-min=32 --max-fd-delta=16 --max-ring-stalls=0 --max-unexpected-errors=0 $(LOADGEN_DIR)/soak.json

# Supported platform set, compile-verified. Gusset is unix-only by construction
# (POSIX pipe, sigaltstack, pthread stack accounting); lib.rs fails the build on a
# non-unix target rather than letting it fail deep inside pool::sys.
#
# x86_64-apple-darwin is in the set because docs/platforms.md and CONTRIBUTING.md
# call it supported; it was the one claim `make cross` never compiled. Adding a
# target that cannot be installed is an error, not a skip: a platform that was
# not compiled must not read as one that was.
CROSS_TARGETS ?= x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu x86_64-unknown-linux-musl x86_64-apple-darwin aarch64-apple-darwin
cross:
	@for t in $(CROSS_TARGETS); do \
		echo "== cargo check --target $$t"; \
		rustup target add $$t || { echo "cross: could not install target $$t"; exit 1; }; \
		cargo check --locked -p gusset --target $$t --all-targets || exit 1; \
	done
	@echo "cross: all supported targets compile"

# Native Go fuzzing over the FFI boundary. FUZZTIME is short by default so this is
# usable locally; CI runs it longer.
FUZZTIME ?= 30s
FUZZ_TARGETS ?= FuzzCallRefusesWithoutEngine FuzzDiagnosticEngineNeverAborts FuzzBufferLifecycle
# The completion-record parsers (pipe bytes and ring slots) are internal to the
# root package, so they fuzz there.
FUZZ_TARGETS_ROOT ?= FuzzTicketReaderPipeBytes FuzzRingSlotDecode \
	FuzzTicketReaderPipeSplitReads FuzzTicketReaderPipeRecords FuzzTicketReaderFakeRing \
	FuzzTicketReaderRustRing FuzzOpcodeFromContext FuzzReadTraceCarrier \
	FuzzExtractCallHeaderDeadline FuzzHandleOpSequence
fuzz:
	go generate ./internal/ffi
	@for t in $(FUZZ_TARGETS); do \
		echo "== fuzzing $$t for $(FUZZTIME)"; \
		go test -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZTIME) ./tests/pitfalls/ || exit 1; \
	done
	@for t in $(FUZZ_TARGETS_ROOT); do \
		echo "== fuzzing $$t for $(FUZZTIME)"; \
		go test -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZTIME) -fuzzminimizetime 10x . || exit 1; \
	done

# One pipeline, shared with the CI "Lint & Boundary Audits" job: gofmt, go vet,
# gussetvet, staticcheck, govulncheck, the forbidden-pattern audit, version parity, clippy
# (--all-targets, so the R3 disallowed-method rules reach test code), cargo fmt
# and cargo-deny across every Go module and Cargo workspace. A missing or wrongly
# versioned tool fails the step with the command that installs it; see
# tools/ci/lint.sh and tools/ci/versions.env.
lint:
	tools/ci/lint.sh

# The zero-allocation gate (R5), shared with the CI bench job. Reads raw
# `go test -bench -benchmem` output. ChannelHop is the pure-Go control and must
# stay at 0; the cgo call path measures 1 alloc/op (1 B/op) today, so
# CallNoop and SubmitWait are bounded at 1. The root package's CallNoopBare and
# CallNoopTraced are the same call path without the bench package's pool, and
# measure 1 as well (1-2 B/op); a registry or tracing change that allocates per
# call shows there. Their bound is tested in the root package, not ./bench, so
# both producers of ALLOC_FILE (the CI bench job and ci-local) run it too.
# CompletionTransport is not bounded: its parallel rows allocate 40-60 per op
# from RunParallel's goroutines and the count varies with scheduling. A
# benchmark missing from the file fails the gate rather than passing it.
ALLOC_FILE ?= bench/results/allocs.tmp
ALLOC_BOUNDS ?= -max ChannelHop=0 -max GussetCallNoop=1 -max GussetSubmitWait=1 -max CallNoopBare=1 -max CallNoopTraced=1
alloc-gate:
	go run ./tools/ci/benchgate allocs $(ALLOC_BOUNDS) $(ALLOC_FILE)

# Every specs/NNN-* directory must validate; fails when the devcouncil binary is missing.
check-specs:
	devcouncil spec validate --all --strict

ci-local: build test test-uniffi-link lint docs-check check-specs
	go test -run '^$$' -bench . -skip '^(BenchmarkHandleChurn)$$' -benchtime=100ms -benchmem ./bench > $(ALLOC_FILE) || { cat $(ALLOC_FILE); exit 1; }
	go test -run '^$$' -bench '^(BenchmarkCallNoopBare|BenchmarkCallNoopTraced)$$' -benchtime=100ms -benchmem . >> $(ALLOC_FILE) || { cat $(ALLOC_FILE); exit 1; }
	@cat $(ALLOC_FILE)
	$(MAKE) alloc-gate

# R15: every performance number in the docs is generated from committed raw data.
# This target used to print "Documentation up to date" and regenerate nothing,
# while the README's figures disagreed with benchstat over the file they cited.
docs:
	@command -v benchstat >/dev/null 2>&1 || { \
		echo "benchstat not found; install with:"; \
		echo "  . tools/ci/versions.env && go install golang.org/x/perf/cmd/benchstat@\$$BENCHSTAT_VERSION"; exit 1; }
	go run ./tools/benchdoc
	@# benchplot redraws docs/img/*.svg from the same committed raw data.
	@# It shipped with a -check flag that nothing ran and no target invoked, so
	@# the charts could disagree with the data they claim to plot — and did:
	@# crossover.svg was drawn from transport samples taken before the
	@# per-arm process isolation landed.
	go run ./tools/benchplot

docs-check:
	@command -v benchstat >/dev/null 2>&1 || { \
		echo "benchstat not found; install with:"; \
		echo "  . tools/ci/versions.env && go install golang.org/x/perf/cmd/benchstat@\$$BENCHSTAT_VERSION"; exit 1; }
	go run ./tools/benchdoc -check
	go run ./tools/benchplot -check

clean:
	cargo clean
	rm -rf examples/uniffi_bindgen_go/rust/target fuzz/target bench/seed/rs/target bench/baselines/rs/target
	rm -f bench/results/tmp* bench/results/*.tmp internal/ffi/zz_archive_hash.go

