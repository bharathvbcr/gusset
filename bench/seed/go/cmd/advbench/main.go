// Command advbench is a standalone adversarial benchmark and soak CLI harness
// linking libffibench and github.com/bharathvbcr/gusset.
//
// Subcommands:
//
//	advbench storm   Open-loop deadline storm (coordinated-omission-free)
//	advbench stream  Multi-MiB single-shot and chunked streaming pipelines
//	advbench panic   Panic injection rates and handle-reopen loops
//	advbench gc      GC pause profiling under concurrent FFI load
//	advbench soak    Long-horizon mixed load with streaming JSONL telemetry
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "storm":
		err = runStorm(args)
	case "stream":
		err = runStream(args)
	case "panic":
		err = runPanic(args)
	case "gc":
		err = runGC(args)
	case "soak":
		err = runSoak(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "advbench: unknown subcommand %q\n", sub)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "advbench %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: advbench <subcommand> [flags]

Subcommands:
  storm   Open-loop deadline storm with fixed arrival rates (Gusset vs raw cgo)
  stream  Multi-MiB single-shot and chunked streaming (WaitBuffer vs Wait vs raw cgo)
  panic   Configurable panic injection and handle-reopen loops (Gusset vs guarded cgo)
  gc      Live runtime/metrics GC pause profiling under FFI load
  soak    Long-horizon mixed workload with bounded-memory JSONL time-series telemetry

Run "advbench <subcommand> -h" for subcommand flags.
`)
}

// runIsolatedTransports spawns a fresh child process for each transport so
// raw-cgo OS threads never contaminate Gusset measurements (Go never destroys
// an M once created).
func runIsolatedTransports(subcmd string, transports []string, baseArgs []string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	for _, tr := range transports {
		childArgs := make([]string, 0, len(baseArgs)+2)
		childArgs = append(childArgs, subcmd)
		// Strip any existing --transport / -transport flag from baseArgs.
		for i := 0; i < len(baseArgs); i++ {
			a := baseArgs[i]
			if a == "--transport" || a == "-transport" {
				i++ // skip value
				continue
			}
			if strings.HasPrefix(a, "--transport=") || strings.HasPrefix(a, "-transport=") {
				continue
			}
			childArgs = append(childArgs, a)
		}
		childArgs = append(childArgs, "--transport="+tr)
		cmd := exec.Command(exe, childArgs...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("child %s --transport=%s failed: %w", subcmd, tr, err)
		}
	}
	return nil
}
