// Package gussetcheck provides a portable runtime verification and CLI runner
// for binaries embedding Gusset.
//
// Unlike package gusset, gussetcheck compiles on every Go target, including
// CGO_ENABLED=0 and Windows builds. On unix && cgo builds it invokes Gusset's
// isolated native self-test (gusset_self_test) and any adopter-supplied engine
// check. On !unix || !cgo builds it reports Linked: false and returns
// ErrNotLinked so release gates can distinguish "not linked" (exit code 2) from
// a runtime or engine failure (exit code 1).
package gussetcheck

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// Standardized exit codes returned by RunCLI.
const (
	// ExitOK indicates the native self-test (and optional engine check) passed.
	ExitOK = 0
	// ExitFailed indicates a runtime self-test failure, engine check failure,
	// invalid CLI flags, or cancelled context.
	ExitFailed = 1
	// ExitNotLinked indicates the binary was built without cgo or on a non-Unix
	// target where Gusset's native runtime is not linked.
	ExitNotLinked = 2
)

// ErrNotLinked is returned by Run on !unix || !cgo builds where Gusset's native
// runtime is not linked into the binary.
var ErrNotLinked = errors.New("gussetcheck: native gusset runtime is not linked (requires unix and cgo)")

// Report holds the structured result of a Gusset runtime self-test.
type Report struct {
	Linked           bool   `json:"linked"`
	ABIVersion       uint32 `json:"abi_version"`
	PanicContained   bool   `json:"panic_contained"`
	PoisonEnforced   bool   `json:"poison_enforced"`
	WorkerStackBytes uint64 `json:"worker_stack_bytes"`
	LiveRustBytes    uint64 `json:"live_rust_bytes"`
	EngineCheckOK    *bool  `json:"engine_check_ok,omitempty"`
}

type config struct {
	engineCheck func(context.Context) error
	args        []string
	argsSet     bool
	jsonOutput  bool
	jsonSet     bool
}

// Option configures Run and RunCLI.
type Option func(*config)

// WithEngineCheck attaches an adopter-specific domain check to execute after
// Gusset's native self-test passes. The outcome populates Report.EngineCheckOK.
func WithEngineCheck(fn func(context.Context) error) Option {
	return func(c *config) {
		c.engineCheck = fn
	}
}

// WithArgs sets the CLI arguments parsed by RunCLI (for example os.Args[2:]
// when invoked as a subcommand). Supported flags: --json.
func WithArgs(args []string) Option {
	return func(c *config) {
		c.args = args
		c.argsSet = true
	}
}

// WithJSON controls whether RunCLI formats its output as JSON.
func WithJSON(enabled bool) Option {
	return func(c *config) {
		c.jsonOutput = enabled
		c.jsonSet = true
	}
}

// Run executes Gusset's isolated runtime self-test and any configured engine
// check, returning a populated Report.
//
// On !unix || !cgo builds, Run returns Report{Linked: false} and ErrNotLinked.
func Run(ctx context.Context, opts ...Option) (Report, error) {
	if ctx == nil {
		return Report{}, errors.New("gussetcheck: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return runNative(ctx, &cfg)
}

// RunCLI runs the gusset-check CLI workflow, writing human-readable or JSON
// output to stdout and errors to stderr, and returning a standardized exit
// code:
//
//   - 0 (ExitOK): all checks passed
//   - 1 (ExitFailed): runtime check, engine check, or flag parsing failed
//   - 2 (ExitNotLinked): binary was built without cgo or on a non-Unix target
//
// Passing --json via WithArgs (or in os.Args when WithArgs is not used) or
// WithJSON(true) emits the JSON-encoded Report to stdout.
func RunCLI(ctx context.Context, stdout, stderr io.Writer, opts ...Option) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	jsonOut := cfg.jsonOutput
	if cfg.argsSet {
		fs := flag.NewFlagSet("gusset-check", flag.ContinueOnError)
		fs.SetOutput(stderr)
		jsonFlag := fs.Bool("json", jsonOut, "emit JSON report to stdout")
		if err := fs.Parse(cfg.args); err != nil {
			return ExitFailed
		}
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "gusset-check: unexpected arguments: %v\n", fs.Args())
			return ExitFailed
		}
		jsonOut = *jsonFlag
	} else if !cfg.jsonSet {
		for _, arg := range os.Args[1:] {
			if arg == "--json" || arg == "-json" {
				jsonOut = true
				break
			}
		}
	}

	if ctx == nil {
		fmt.Fprintln(stderr, "gussetcheck: nil context")
		return ExitFailed
	}

	report, err := runNative(ctx, &cfg)

	if jsonOut {
		enc := json.NewEncoder(stdout)
		if encErr := enc.Encode(report); encErr != nil {
			fmt.Fprintf(stderr, "gusset-check: failed to encode report: %v\n", encErr)
			return ExitFailed
		}
	} else if err == nil {
		fmt.Fprintf(
			stdout,
			"ok (abi=%d panic_contained=%t poison_enforced=%t worker_stack_bytes=%d live_rust_bytes=%d)\n",
			report.ABIVersion,
			report.PanicContained,
			report.PoisonEnforced,
			report.WorkerStackBytes,
			report.LiveRustBytes,
		)
	}

	if err == nil {
		return ExitOK
	}

	fmt.Fprintf(stderr, "gusset-check: %v\n", err)
	if errors.Is(err, ErrNotLinked) {
		return ExitNotLinked
	}
	return ExitFailed
}
