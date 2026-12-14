// Command benchrecord records Go and Cargo benchmark arms with machine-idle,
// exclusivity, and calibration provenance gating across Linux, macOS, and Windows.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

type config struct {
	out              string
	benchtime        string
	count            int
	dir              string
	pkg              string
	cpu              string
	variants         string
	minIdle          float64
	interleave       bool
	freshProcess     bool
	checkCalibration bool
	lockPath         string
	skipWarmup       bool
	arms             []string
}

type variantSpec struct {
	name string
	dir  string
}

// Hooks replaceable by tests.
var (
	sampleIdleFn     = readCPUIdle
	checkExclusiveFn = checkExclusive
	runCmdFn         = runCommand
)

var (
	reCargoArm    = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+$`)
	reVariantName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	reCPUList     = regexp.MustCompile(`^[1-9][0-9]*(,[1-9][0-9]*)*$`)
	reCalibSuffix = regexp.MustCompile(`(/[0-9]+it-)([0-9]+(?:ns|us))(\b)`)
)

func main() {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchrecord: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "benchrecord: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags(args []string) (config, error) {
	fs := flag.NewFlagSet("benchrecord", flag.ContinueOnError)
	var cfg config
	fs.StringVar(&cfg.out, "out", "", "published results path (required)")
	fs.StringVar(&cfg.benchtime, "benchtime", "1s", "passed to go test -benchtime")
	fs.IntVar(&cfg.count, "count", 10, "sample count (positive integer)")
	fs.StringVar(&cfg.dir, "dir", "bench/seed/go", "working directory for Go benchmarks")
	fs.StringVar(&cfg.pkg, "pkg", ".", "Go package pattern to benchmark")
	fs.StringVar(&cfg.cpu, "cpu", "", "comma-separated GOMAXPROCS list passed to -cpu")
	fs.StringVar(&cfg.variants, "variants", "", "space-separated NAME=DIR variant builds")
	fs.Float64Var(&cfg.minIdle, "min-idle", 60.0, "minimum CPU idle percentage required before and after")
	fs.BoolVar(&cfg.interleave, "interleave", false, "run ABBA interleaved rounds across arms (-count=1 per round)")
	fs.BoolVar(&cfg.freshProcess, "fresh-process", false, "run each sample in a fresh OS process (-count=1 per sample)")
	fs.BoolVar(&cfg.checkCalibration, "check-calibration", true, "enforce 10% calibration agreement before publishing")
	fs.StringVar(&cfg.lockPath, "lock", "bench/results/.record.lock", "lock directory path")
	fs.BoolVar(&cfg.skipWarmup, "skip-warmup", false, "skip initial CPU warmup pass")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	cfg.arms = fs.Args()
	if err := validateConfig(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func validateConfig(cfg config) error {
	if strings.TrimSpace(cfg.out) == "" {
		return fmt.Errorf("-out is required")
	}
	if cfg.count < 1 {
		return fmt.Errorf("-count must be a positive integer (got %d)", cfg.count)
	}
	if cfg.minIdle <= 0 || cfg.minIdle >= 100 {
		return fmt.Errorf("-min-idle must be in (0, 100) (got %.1f)", cfg.minIdle)
	}
	if len(cfg.arms) == 0 {
		return fmt.Errorf("at least one benchmark arm is required")
	}
	if cfg.cpu != "" && !reCPUList.MatchString(cfg.cpu) {
		return fmt.Errorf("-cpu %q is not a comma-separated list of positive integers", cfg.cpu)
	}
	if cfg.interleave && cfg.freshProcess {
		return fmt.Errorf("-interleave and -fresh-process cannot both be set (-interleave already spawns a fresh process per round)")
	}
	for _, a := range cfg.arms {
		if strings.HasPrefix(a, "cargo:") {
			spec := strings.TrimPrefix(a, "cargo:")
			if !reCargoArm.MatchString(spec) {
				return fmt.Errorf("arm %q is not cargo:PACKAGE/BENCH", a)
			}
			if cfg.variants != "" || cfg.interleave || cfg.freshProcess {
				return fmt.Errorf("cargo arm %q cannot be combined with -variants, -interleave, or -fresh-process", a)
			}
		}
	}
	if cfg.variants != "" {
		if _, err := parseVariants(cfg.variants); err != nil {
			return err
		}
	}
	return nil
}

func parseVariants(spec string) ([]variantSpec, error) {
	fields := strings.Fields(spec)
	seen := map[string]bool{}
	var out []variantSpec
	for _, f := range fields {
		name, dir, ok := strings.Cut(f, "=")
		if !ok || !reVariantName.MatchString(name) {
			return nil, fmt.Errorf("variant %q is not NAME=DIR with lower-case NAME", f)
		}
		if seen[name] {
			return nil, fmt.Errorf("variant %q listed twice", name)
		}
		seen[name] = true
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("variant %s: directory %q does not exist", name, dir)
		}
		out = append(out, variantSpec{name: name, dir: dir})
	}
	return out, nil
}

func run(ctx context.Context, cfg config) error {
	lock, err := acquireLock(cfg.lockPath)
	if err != nil {
		return err
	}
	defer lock.release()

	if err := checkExclusiveFn(); err != nil {
		return fmt.Errorf("preflight exclusivity check failed: %w", err)
	}

	idleBefore, err := sampleIdleFn()
	if err != nil {
		return fmt.Errorf("sample CPU idle before run: %w", err)
	}
	if idleBefore < cfg.minIdle {
		return fmt.Errorf("CPU idle before run is %.1f%%, below %.0f%% floor; refusing to record", idleBefore, cfg.minIdle)
	}

	var variants []variantSpec
	if cfg.variants != "" {
		variants, err = parseVariants(cfg.variants)
		if err != nil {
			return err
		}
	}

	// Warmup first Go arm briefly so CPU clocks settle before calibration.
	if !cfg.skipWarmup && !strings.HasPrefix(cfg.arms[0], "cargo:") {
		warmDir := cfg.dir
		if len(variants) > 0 {
			warmDir = variants[0].dir
		}
		_, _ = runGoBench(ctx, warmDir, cfg.pkg, cfg.arms[0], "500ms", 1, "")
	}

	var body strings.Builder
	var extraHeaders []string

	switch {
	case len(variants) > 0:
		orderHeader, text, err := runVariants(ctx, cfg, variants)
		if err != nil {
			return err
		}
		for _, v := range variants {
			extraHeaders = append(extraHeaders, fmt.Sprintf("# gusset-bench-variant-%s: %s", v.name, v.dir))
		}
		extraHeaders = append(extraHeaders, fmt.Sprintf("# gusset-bench-order: %s", orderHeader))
		body.WriteString(text)

	case cfg.interleave:
		orderHeader, text, err := runInterleaved(ctx, cfg)
		if err != nil {
			return err
		}
		extraHeaders = append(extraHeaders, "# gusset-bench-interleaved: yes")
		extraHeaders = append(extraHeaders, fmt.Sprintf("# gusset-bench-order: %s", orderHeader))
		body.WriteString(text)

	case cfg.freshProcess:
		text, err := runFreshProcess(ctx, cfg)
		if err != nil {
			return err
		}
		extraHeaders = append(extraHeaders, "# gusset-bench-fresh-process: yes")
		body.WriteString(text)

	default:
		text, err := runSequential(ctx, cfg)
		if err != nil {
			return err
		}
		body.WriteString(text)
	}

	if err := checkExclusiveFn(); err != nil {
		return fmt.Errorf("post-run exclusivity check failed: %w", err)
	}

	idleAfter, err := sampleIdleFn()
	if err != nil {
		return fmt.Errorf("sample CPU idle after run: %w", err)
	}
	if idleAfter < cfg.minIdle {
		return fmt.Errorf("CPU idle after run is %.1f%%, below %.0f%% floor; refusing to publish", idleAfter, cfg.minIdle)
	}

	header := buildProvenanceHeader(cfg, idleBefore, idleAfter, extraHeaders)
	fullContent := header + body.String()

	return validateAndPublish(cfg, fullContent)
}

func runSequential(ctx context.Context, cfg config) (string, error) {
	var out strings.Builder
	for i, arm := range cfg.arms {
		if i > 0 {
			if err := checkExclusiveFn(); err != nil {
				return "", fmt.Errorf("exclusivity check before arm %q failed: %w", arm, err)
			}
		}
		var text string
		var err error
		if strings.HasPrefix(arm, "cargo:") {
			text, err = runCargoBench(ctx, cfg.dir, strings.TrimPrefix(arm, "cargo:"), cfg.count)
		} else {
			text, err = runGoBench(ctx, cfg.dir, cfg.pkg, arm, cfg.benchtime, cfg.count, cfg.cpu)
		}
		if err != nil {
			return "", fmt.Errorf("arm %q: %w", arm, err)
		}
		if !hasBenchmarkRow(text) {
			return "", fmt.Errorf("arm %q produced zero Benchmark rows", arm)
		}
		out.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			out.WriteByte('\n')
		}
	}
	return out.String(), nil
}

func runFreshProcess(ctx context.Context, cfg config) (string, error) {
	var out strings.Builder
	for _, arm := range cfg.arms {
		var armChunks []string
		for sample := 1; sample <= cfg.count; sample++ {
			if err := checkExclusiveFn(); err != nil {
				return "", fmt.Errorf("exclusivity check before arm %q sample %d failed: %w", arm, sample, err)
			}
			text, err := runGoBench(ctx, cfg.dir, cfg.pkg, arm, cfg.benchtime, 1, cfg.cpu)
			if err != nil {
				return "", fmt.Errorf("arm %q sample %d: %w", arm, sample, err)
			}
			if !hasBenchmarkRow(text) {
				return "", fmt.Errorf("arm %q sample %d produced zero Benchmark rows", arm, sample)
			}
			armChunks = append(armChunks, text)
		}
		normalized, err := normalizeArmRounds(arm, armChunks, cfg.checkCalibration)
		if err != nil {
			return "", err
		}
		out.WriteString(normalized)
	}
	return out.String(), nil
}

func runInterleaved(ctx context.Context, cfg config) (string, string, error) {
	armRounds := make([][]string, len(cfg.arms))
	var orders []string

	for round := 1; round <= cfg.count; round++ {
		idxs := make([]int, len(cfg.arms))
		for i := range cfg.arms {
			idxs[i] = i
		}
		// ABBA interleaving: odd rounds forward, even rounds reversed.
		if round%2 == 0 {
			for i, j := 0, len(idxs)-1; i < j; i, j = i+1, j-1 {
				idxs[i], idxs[j] = idxs[j], idxs[i]
			}
			orders = append(orders, fmt.Sprintf("r%d:rev", round))
		} else {
			orders = append(orders, fmt.Sprintf("r%d:fwd", round))
		}

		for _, idx := range idxs {
			arm := cfg.arms[idx]
			if err := checkExclusiveFn(); err != nil {
				return "", "", fmt.Errorf("exclusivity check before round %d arm %q failed: %w", round, arm, err)
			}
			text, err := runGoBench(ctx, cfg.dir, cfg.pkg, arm, cfg.benchtime, 1, cfg.cpu)
			if err != nil {
				return "", "", fmt.Errorf("round %d arm %q: %w", round, arm, err)
			}
			if !hasBenchmarkRow(text) {
				return "", "", fmt.Errorf("round %d arm %q produced zero Benchmark rows", round, arm)
			}
			armRounds[idx] = append(armRounds[idx], text)
		}
	}

	var out strings.Builder
	for idx, arm := range cfg.arms {
		normalized, err := normalizeArmRounds(arm, armRounds[idx], cfg.checkCalibration)
		if err != nil {
			return "", "", err
		}
		out.WriteString(normalized)
	}
	return strings.Join(orders, ","), out.String(), nil
}

func runVariants(ctx context.Context, cfg config, variants []variantSpec) (string, string, error) {
	// results[armIdx][variantIdx] = slice of round outputs
	results := make([][][]string, len(cfg.arms))
	for i := range results {
		results[i] = make([][]string, len(variants))
	}
	var orders []string
	for round := 1; round <= cfg.count; round++ {
		vIdxs := make([]int, len(variants))
		for i := range variants {
			vIdxs[i] = i
		}
		if round%2 == 0 {
			for i, j := 0, len(vIdxs)-1; i < j; i, j = i+1, j-1 {
				vIdxs[i], vIdxs[j] = vIdxs[j], vIdxs[i]
			}
		}
		var roundNames []string
		for _, vi := range vIdxs {
			roundNames = append(roundNames, variants[vi].name)
		}
		orders = append(orders, fmt.Sprintf("r%d:%s", round, strings.Join(roundNames, ",")))

		for _, vi := range vIdxs {
			v := variants[vi]
			for ai, arm := range cfg.arms {
				if err := checkExclusiveFn(); err != nil {
					return "", "", fmt.Errorf("exclusivity check before round %d variant %s arm %q: %w", round, v.name, arm, err)
				}
				text, err := runGoBench(ctx, v.dir, cfg.pkg, arm, cfg.benchtime, 1, cfg.cpu)
				if err != nil {
					return "", "", fmt.Errorf("round %d variant %s arm %q: %w", round, v.name, arm, err)
				}
				if !hasBenchmarkRow(text) {
					return "", "", fmt.Errorf("round %d variant %s arm %q produced zero Benchmark rows", round, v.name, arm)
				}
				results[ai][vi] = append(results[ai][vi], text)
			}
		}
	}

	var out strings.Builder
	for ai, arm := range cfg.arms {
		for vi, v := range variants {
			out.WriteString(fmt.Sprintf("variant: %s\n", v.name))
			normalized, err := normalizeArmRounds(arm, results[ai][vi], cfg.checkCalibration)
			if err != nil {
				return "", "", err
			}
			out.WriteString(normalized)
		}
	}
	return strings.Join(orders, " "), out.String(), nil
}

// normalizeArmRounds verifies calibration agreement across every round of an
// arm (catching single-round contamination before normalization) and then
// aligns per-round calibrated duration suffixes to round 1's suffix so that
// benchfile.RequireProvenance and benchstat see exact count=N per sub-benchmark.
func normalizeArmRounds(arm string, rounds []string, checkCalib bool) (string, error) {
	if len(rounds) == 0 {
		return "", fmt.Errorf("arm %q has no round outputs", arm)
	}
	if checkCalib && len(rounds) > 1 {
		// Tag each round's benchmark rows with a synthetic arm suffix so
		// CheckCalibrationAgreement compares every round against every other round.
		perRound := map[string][]benchfile.Sample{}
		for rIdx, chunk := range rounds {
			for _, line := range strings.Split(chunk, "\n") {
				if !strings.HasPrefix(line, "Benchmark") {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) < 3 {
					continue
				}
				name := stripCPUSuffix(fields[0])
				// Insert round tag before the final /<iters>it-<dur> segment so
				// benchfile.Arm(tagged) is unique per round.
				lastSlash := strings.LastIndex(name, "/")
				if lastSlash <= 0 {
					continue
				}
				tagged := fmt.Sprintf("%s#r%d%s", name[:lastSlash], rIdx+1, name[lastSlash:])
				perRound[tagged] = append(perRound[tagged], benchfile.Sample{})
			}
		}
		if err := benchfile.CheckCalibrationAgreement(perRound); err != nil {
			return "", fmt.Errorf("arm %q failed cross-round calibration agreement: %w", arm, err)
		}
	}

	// Map canonical prefix (e.g. "BenchmarkCrossoverSerial/RawCgo/1000000it-") -> round 1 suffix (e.g. "709us").
	canonical := map[string]string{}
	for _, line := range strings.Split(rounds[0], "\n") {
		if !strings.HasPrefix(line, "Benchmark") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if loc := reCalibSuffix.FindStringSubmatchIndex(fields[0]); loc != nil {
			key := fields[0][:loc[3]] // up to and including "/<iters>it-"
			dur := fields[0][loc[4]:loc[5]]
			if _, exists := canonical[key]; !exists {
				canonical[key] = dur
			}
		}
	}

	var out strings.Builder
	for i, chunk := range rounds {
		for _, line := range strings.Split(chunk, "\n") {
			if i > 0 && isGoTestBoilerplate(line) {
				continue
			}
			if strings.HasPrefix(line, "Benchmark") && len(canonical) > 0 {
				fields := strings.Fields(line)
				if len(fields) > 0 {
					if loc := reCalibSuffix.FindStringSubmatchIndex(fields[0]); loc != nil {
						key := fields[0][:loc[3]]
						if wantDur, ok := canonical[key]; ok {
							oldName := fields[0]
							newName := oldName[:loc[4]] + wantDur + oldName[loc[5]:]
							line = strings.Replace(line, oldName, newName, 1)
						}
					}
				}
			}
			if line == "" && i > 0 {
				continue
			}
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String(), nil
}

func isGoTestBoilerplate(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "goos:") ||
		strings.HasPrefix(trimmed, "goarch:") ||
		strings.HasPrefix(trimmed, "pkg:") ||
		strings.HasPrefix(trimmed, "cpu:") ||
		trimmed == "PASS" ||
		strings.HasPrefix(trimmed, "ok\t") ||
		strings.HasPrefix(trimmed, "ok ")
}

func stripCPUSuffix(name string) string {
	idx := strings.LastIndex(name, "-")
	if idx <= 0 {
		return name
	}
	if _, err := strconv.Atoi(name[idx+1:]); err == nil {
		return name[:idx]
	}
	return name
}

func buildProvenanceHeader(cfg config, idleBefore, idleAfter float64, extra []string) string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	goVer := runtime.Version()
	rustVer := probeCmdVersion("rustc", "--version")
	uname := fmt.Sprintf("%s %s (%d CPUs)", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())

	var b strings.Builder
	b.WriteString("# gusset-bench: v1\n")
	b.WriteString(fmt.Sprintf("# gusset-bench-date: %s\n", time.Now().UTC().Format(time.RFC3339)))
	b.WriteString(fmt.Sprintf("# gusset-bench-host: %s\n", host))
	b.WriteString(fmt.Sprintf("# gusset-bench-uname: %s\n", uname))
	b.WriteString(fmt.Sprintf("# gusset-bench-go: %s\n", goVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-rust: %s\n", rustVer))
	b.WriteString(fmt.Sprintf("# gusset-bench-dir: %s\n", cfg.dir))
	b.WriteString(fmt.Sprintf("# gusset-bench-pkg: %s\n", cfg.pkg))
	b.WriteString(fmt.Sprintf("# gusset-bench-benchtime: %s\n", cfg.benchtime))
	b.WriteString(fmt.Sprintf("# gusset-bench-count: %d\n", cfg.count))
	b.WriteString(fmt.Sprintf("# gusset-bench-min-idle: %.0f\n", cfg.minIdle))
	b.WriteString(fmt.Sprintf("# gusset-bench-cpu-idle-before: %.2f\n", idleBefore))
	b.WriteString(fmt.Sprintf("# gusset-bench-cpu-idle-after: %.2f\n", idleAfter))
	b.WriteString("# gusset-bench-exclusive: yes\n")
	for _, line := range extra {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func validateAndPublish(cfg config, content string) error {
	outDir := filepath.Dir(cfg.out)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", outDir, err)
	}
	tmp, err := os.CreateTemp(outDir, ".benchrecord-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	parsed, err := benchfile.Parse(tmpPath)
	if err != nil {
		return fmt.Errorf("pre-publication parse failed (previous file untouched): %w", err)
	}
	if err := parsed.RequireProvenance(); err != nil {
		return fmt.Errorf("pre-publication provenance check failed (previous file untouched): %w", err)
	}
	if cfg.checkCalibration {
		if err := benchfile.CheckCalibrationAgreement(parsed.ByName); err != nil {
			return fmt.Errorf("pre-publication calibration check failed (previous file untouched): %w", err)
		}
	}

	if err := os.Rename(tmpPath, cfg.out); err != nil {
		return fmt.Errorf("publish %s: %w", cfg.out, err)
	}
	cleanup = false

	names := make([]string, 0, len(parsed.ByName))
	for name := range parsed.ByName {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Printf("benchrecord: published %s (%d sub-benchmarks, count=%d)\n", cfg.out, len(names), cfg.count)
	return nil
}

func runGoBench(ctx context.Context, dir, pkg, arm, benchtime string, count int, cpu string) (string, error) {
	args := []string{
		"test",
		"-run", "^$",
		"-bench", arm,
		"-benchmem",
		"-benchtime", benchtime,
		"-count", strconv.Itoa(count),
	}
	if cpu != "" {
		args = append(args, "-cpu", cpu)
	}
	args = append(args, pkg)
	return runCmdFn(ctx, dir, "go", args...)
}

func runCargoBench(ctx context.Context, dir, spec string, rounds int) (string, error) {
	pkg, bench, _ := strings.Cut(spec, "/")
	args := []string{
		"bench",
		"--locked",
		"-p", pkg,
		"--bench", bench,
		"--",
		"--rounds", strconv.Itoa(rounds),
	}
	return runCmdFn(ctx, dir, "cargo", args...)
}

func runCommand(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s failed: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func hasBenchmarkRow(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "Benchmark") {
			return true
		}
	}
	return false
}

func probeCmdVersion(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}
