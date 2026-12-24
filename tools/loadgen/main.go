// Command loadgen is Gusset's unified open-loop adversarial load generator and
// soak-testing CLI.
//
// Usage:
//
//	loadgen run     --scenario=<name> [flags]
//	loadgen compare [flags] [baseline.json] candidate.json
//	loadgen list
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "run":
		if err := runSubcommand(args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "loadgen run: %v\n", err)
			return 1
		}
		return 0
	case "compare":
		code, err := compareSubcommand(args[1:], stdout, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "loadgen compare: %v\n", err)
		}
		return code
	case "list":
		for _, s := range builtinScenarios {
			fmt.Fprintf(stdout, "%-16s  mode=%-6s rate=%-6.0f pool=%-2d  %s\n",
				s.Name, s.DefaultMode, s.DefaultRate, s.DefaultPool, s.Description)
		}
		return 0
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "loadgen: unknown subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  loadgen run     --scenario=<name> [flags]")
	fmt.Fprintln(w, "  loadgen compare [flags] [baseline.json] candidate.json")
	fmt.Fprintln(w, "  loadgen list")
}

func runSubcommand(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		scenario      string
		mode          string
		schedule      string
		rate          float64
		burstSize     int
		duration      time.Duration
		interval      time.Duration
		poolSize      int
		concurrency   int
		maxInflight   int
		seed          uint64
		spinIters     uint
		maxPayloadMiB int
		memBudgetMiB  int
		outPath       string
	)

	fs.StringVar(&scenario, "scenario", "oversubscribed", "built-in scenario preset (use 'loadgen list')")
	fs.StringVar(&mode, "mode", "", "pacing mode: open or closed (default: scenario preset)")
	fs.StringVar(&schedule, "schedule", "constant", "open-loop arrival schedule: constant or burst")
	fs.Float64Var(&rate, "rate", 0, "target arrival rate in requests/sec for open-loop mode (default: scenario preset)")
	fs.IntVar(&burstSize, "burst-size", 0, "simultaneous arrivals per burst when schedule=burst")
	fs.DurationVar(&duration, "duration", 10*time.Second, "total load generation duration")
	fs.DurationVar(&interval, "interval", time.Second, "telemetry sampling interval")
	fs.IntVar(&poolSize, "pool-size", 0, "Gusset worker pool size (default: scenario preset)")
	fs.IntVar(&concurrency, "concurrency", 0, "worker goroutines for closed-loop mode (default: scenario preset)")
	fs.IntVar(&maxInflight, "max-inflight", 0, "max concurrent in-flight requests for open-loop mode")
	fs.Uint64Var(&seed, "seed", 42, "deterministic RNG seed")
	fs.UintVar(&spinIters, "spin-iters", 0, "mode 11 spin iterations (oversubscribed / soak-mixed)")
	fs.IntVar(&maxPayloadMiB, "max-payload-mib", 0, "max payload size in MiB (large-transfer / memlimit / soak-mixed)")
	fs.IntVar(&memBudgetMiB, "mem-budget-mib", 0, "total memory budget in MiB for gusset.AdviseMemoryLimit")
	fs.StringVar(&outPath, "out", "", "write JSON report to file path (default: stdout)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	spec, ok := lookupScenario(scenario)
	if !ok {
		return fmt.Errorf("unknown scenario %q (run 'loadgen list' to see built-in scenarios)", scenario)
	}
	if mode == "" {
		mode = spec.DefaultMode
	}
	if mode != "open" && mode != "closed" {
		return fmt.Errorf("invalid --mode %q: want open or closed", mode)
	}
	if schedule != string(ScheduleConstant) && schedule != string(ScheduleBurst) {
		return fmt.Errorf("invalid --schedule %q: want constant or burst", schedule)
	}
	if rate <= 0 {
		rate = spec.DefaultRate
	}
	if burstSize <= 0 {
		if schedule == string(ScheduleBurst) {
			burstSize = 16
		} else {
			burstSize = spec.DefaultBurst
		}
	}
	if poolSize <= 0 {
		poolSize = spec.DefaultPool
	}
	if concurrency <= 0 {
		concurrency = spec.DefaultConc
	}
	if maxInflight <= 0 {
		maxInflight = spec.DefaultMaxInf
	}
	if spinIters == 0 {
		spinIters = uint(spec.DefaultSpin)
	}
	if maxPayloadMiB <= 0 {
		maxPayloadMiB = spec.DefaultMaxMiB
	}
	if memBudgetMiB <= 0 {
		memBudgetMiB = spec.DefaultMemMiB
	}
	if duration <= 0 {
		return errors.New("--duration must be positive")
	}
	if interval <= 0 {
		return errors.New("--interval must be positive")
	}

	runCfg := RunConfig{
		Scenario:      spec.Name,
		Mode:          mode,
		Schedule:      schedule,
		RateRPS:       rate,
		BurstSize:     burstSize,
		Duration:      duration.String(),
		Interval:      interval.String(),
		PoolSize:      poolSize,
		Concurrency:   concurrency,
		MaxInflight:   maxInflight,
		Seed:          seed,
		SpinIters:     uint32(spinIters),
		MaxPayloadMiB: maxPayloadMiB,
		MemBudgetMiB:  memBudgetMiB,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := ExecuteRun(ctx, runCfg, duration, interval)
	if err != nil {
		return err
	}

	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	encoded = append(encoded, '\n')

	if outPath != "" {
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create output directory: %w", err)
			}
		}
		if err := os.WriteFile(outPath, encoded, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", outPath, err)
		}
		fmt.Fprintf(stderr, "loadgen: wrote %s (scenario=%s reqs=%d p99=%.3fms p99.9=%.3fms errors=%d)\n",
			outPath, report.Config.Scenario, report.Summary.TotalRequests,
			nsToMS(report.Summary.LatencyNS.P99), nsToMS(report.Summary.LatencyNS.P999),
			report.Summary.Errors)
		return nil
	}

	_, err = stdout.Write(encoded)
	return err
}

// ExecuteRun executes a complete loadgen scenario and returns the structured
// JSON Report with provenance and periodic time-series telemetry.
func ExecuteRun(ctx context.Context, cfg RunConfig, duration, interval time.Duration) (Report, error) {
	prov := CollectProvenanceBefore()
	rt, err := buildScenario(cfg)
	if err != nil {
		return Report{}, err
	}

	tel := NewTelemetry()
	var inflight atomic.Int64
	var peakDepth atomic.Int64

	sampleDone := make(chan struct{})
	var sampleWG sync.WaitGroup
	sampleWG.Add(1)
	go func() {
		defer sampleWG.Done()
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				tel.Sample(inflight.Load())
			case <-sampleDone:
				return
			}
		}
	}()

	pacerCfg := PacerConfig{
		Mode:        cfg.Mode,
		Schedule:    ArrivalSchedule(cfg.Schedule),
		RateRPS:     cfg.RateRPS,
		BurstSize:   cfg.BurstSize,
		Concurrency: cfg.Concurrency,
		MaxInflight: cfg.MaxInflight,
		Duration:    duration,
	}

	RunPacer(ctx, pacerCfg, rt.work, PacerHooks{
		OnOutcome: tel.RecordOutcome,
		OnDrop:    tel.RecordDrop,
		Inflight:  &inflight,
		PeakDepth: &peakDepth,
	})

	close(sampleDone)
	sampleWG.Wait()
	// Capture a final trailing interval if there are unrecorded requests.
	tel.Sample(inflight.Load())

	rt.cleanup()

	sum, samples := tel.Finalize(peakDepth.Load())
	CompleteProvenanceAfter(&prov)

	return Report{
		SchemaVersion: reportSchemaVersion,
		Provenance:    prov,
		Config:        cfg,
		Summary:       sum,
		Samples:       samples,
	}, nil
}

func compareSubcommand(args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	fs.SetOutput(stderr)

	policy := DefaultComparePolicy()
	var asJSON bool

	fs.Float64Var(&policy.MaxP99RegressionPct, "max-p99-regression-pct", policy.MaxP99RegressionPct, "max allowed p99 latency regression % vs baseline")
	fs.Float64Var(&policy.MaxP999RegressionPct, "max-p999-regression-pct", policy.MaxP999RegressionPct, "max allowed p99.9 latency regression % vs baseline")
	fs.Float64Var(&policy.MaxP99MS, "max-p99-ms", policy.MaxP99MS, "max allowed absolute p99 latency in ms (0 disables)")
	fs.Float64Var(&policy.MaxP999MS, "max-p999-ms", policy.MaxP999MS, "max allowed absolute p99.9 latency in ms (0 disables)")
	fs.Float64Var(&policy.MaxRSSSlopeMiBPerMin, "max-rss-slope-mib-per-min", policy.MaxRSSSlopeMiBPerMin, "max allowed positive RSS slope in MiB/min (0 disables)")
	fs.IntVar(&policy.MaxFDDelta, "max-fd-delta", policy.MaxFDDelta, "max allowed net open FD increase")
	fs.IntVar(&policy.MaxRingStalls, "max-ring-stalls", policy.MaxRingStalls, "max allowed ring stall intervals")
	fs.Uint64Var(&policy.MaxUnexpectedErrors, "max-unexpected-errors", policy.MaxUnexpectedErrors, "max allowed unexpected errors")
	fs.Float64Var(&policy.MinCPUIdlePct, "min-cpu-idle", policy.MinCPUIdlePct, "minimum host CPU idle % before/after run (0 disables)")
	fs.BoolVar(&asJSON, "json", false, "emit comparison verdict as JSON")

	if err := fs.Parse(args); err != nil {
		return 2, err
	}

	var baseline *Report
	var candPath string
	switch fs.NArg() {
	case 1:
		candPath = fs.Arg(0)
	case 2:
		b, err := LoadReport(fs.Arg(0))
		if err != nil {
			return 2, err
		}
		baseline = &b
		candPath = fs.Arg(1)
	default:
		return 2, errors.New("usage: loadgen compare [flags] [baseline.json] candidate.json")
	}

	candidate, err := LoadReport(candPath)
	if err != nil {
		return 2, err
	}

	res := EvaluateReport(baseline, candidate, policy)
	if asJSON {
		enc, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return 2, err
		}
		_, _ = stdout.Write(append(enc, '\n'))
	} else {
		WriteCompareSummary(stdout, res)
	}

	if !res.Passed {
		return 1, nil
	}
	return 0, nil
}
