package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

func withHooks(t *testing.T, idle func() (float64, error), excl func() error, cmd func(context.Context, string, string, ...string) (string, error)) {
	t.Helper()
	origIdle, origExcl, origCmd := sampleIdleFn, checkExclusiveFn, runCmdFn
	if idle != nil {
		sampleIdleFn = idle
	}
	if excl != nil {
		checkExclusiveFn = excl
	}
	if cmd != nil {
		runCmdFn = cmd
	}
	t.Cleanup(func() {
		sampleIdleFn = origIdle
		checkExclusiveFn = origExcl
		runCmdFn = origCmd
	})
}

func TestRefusesNoisyHostAndPreservesExistingFile(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.txt")
	const prior = "prior honest data\n"
	if err := os.WriteFile(outPath, []byte(prior), 0o644); err != nil {
		t.Fatal(err)
	}

	withHooks(t,
		func() (float64, error) { return 25.0, nil },
		func() error { return nil },
		func(context.Context, string, string, ...string) (string, error) {
			t.Fatal("command should not run when host is noisy")
			return "", nil
		},
	)

	cfg := config{
		out:              outPath,
		benchtime:        "1s",
		count:            6,
		dir:              dir,
		pkg:              ".",
		minIdle:          60.0,
		checkCalibration: true,
		lockPath:         filepath.Join(dir, ".lock"),
		skipWarmup:       true,
		arms:             []string{"CrossoverSerial/RawCgo"},
	}
	err := run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "below 60% floor") {
		t.Fatalf("expected idle floor refusal, got: %v", err)
	}
	got, _ := os.ReadFile(outPath)
	if string(got) != prior {
		t.Fatalf("existing file was modified on refusal: got %q", string(got))
	}
}

func TestInterleaveABBAAndCalibrationGating(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "interleaved.txt")
	var sequence []string

	withHooks(t,
		func() (float64, error) { return 95.0, nil },
		func() error { return nil },
		func(_ context.Context, _ string, _ string, args ...string) (string, error) {
			arm := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-bench" {
					arm = args[i+1]
				}
			}
			sequence = append(sequence, arm)
			// Slightly vary calibrated duration within 1% across rounds to verify
			// cross-round normalization preserves count=N without tripping the 10% gate.
			dur := "700us"
			if len(sequence)%2 == 0 {
				dur = "702us"
			}
			return fmt.Sprintf("goos: linux\ngoarch: amd64\npkg: example\nBenchmark%s/1000000it-%s-4\t1000\t705000 ns/op\t0 B/op\t0 allocs/op\nPASS\nok\texample\t0.1s\n", arm, dur), nil
		},
	)

	cfg := config{
		out:              outPath,
		benchtime:        "1s",
		count:            4,
		dir:              dir,
		pkg:              ".",
		minIdle:          60.0,
		interleave:       true,
		checkCalibration: true,
		lockPath:         filepath.Join(dir, ".lock"),
		skipWarmup:       true,
		arms:             []string{"CrossoverSerial/RawCgo", "CrossoverSerial/Gusset"},
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("interleaved run failed: %v", err)
	}

	// Verify ABBA order: r1(A,B), r2(B,A), r3(A,B), r4(B,A).
	wantSeq := []string{
		"CrossoverSerial/RawCgo", "CrossoverSerial/Gusset",
		"CrossoverSerial/Gusset", "CrossoverSerial/RawCgo",
		"CrossoverSerial/RawCgo", "CrossoverSerial/Gusset",
		"CrossoverSerial/Gusset", "CrossoverSerial/RawCgo",
	}
	if strings.Join(sequence, ",") != strings.Join(wantSeq, ",") {
		t.Fatalf("ABBA order mismatch:\ngot:  %v\nwant: %v", sequence, wantSeq)
	}

	parsed, err := benchfile.Parse(outPath)
	if err != nil {
		t.Fatalf("parse published file: %v", err)
	}
	if err := parsed.RequireProvenance(); err != nil {
		t.Fatalf("provenance check failed: %v", err)
	}
	if err := benchfile.CheckCalibrationAgreement(parsed.ByName); err != nil {
		t.Fatalf("calibration agreement failed: %v", err)
	}
}

func TestCalibrationDisagreementRefusesPublication(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "bad.txt")

	withHooks(t,
		func() (float64, error) { return 95.0, nil },
		func() error { return nil },
		func(_ context.Context, _ string, _ string, args ...string) (string, error) {
			arm := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-bench" {
					arm = args[i+1]
				}
			}
			// 700us vs 900us is a 28% disagreement -> must be refused.
			dur := "700us"
			if strings.Contains(arm, "Gusset") {
				dur = "900us"
			}
			return fmt.Sprintf("goos: linux\ngoarch: amd64\npkg: example\nBenchmark%s/1000000it-%s-4\t1000\t705000 ns/op\nPASS\n", arm, dur), nil
		},
	)

	cfg := config{
		out:              outPath,
		benchtime:        "1s",
		count:            1,
		dir:              dir,
		pkg:              ".",
		minIdle:          60.0,
		checkCalibration: true,
		lockPath:         filepath.Join(dir, ".lock"),
		skipWarmup:       true,
		arms:             []string{"CrossoverSerial/RawCgo", "CrossoverSerial/Gusset"},
	}
	err := run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "calibration check failed") {
		t.Fatalf("expected calibration refusal, got: %v", err)
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Fatalf("contaminated file must not be published")
	}
}

func TestFreshProcessSpawnsIndependentProcessPerSample(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "threads.txt")
	invocations := 0

	withHooks(t,
		func() (float64, error) { return 92.0, nil },
		func() error { return nil },
		func(_ context.Context, _ string, _ string, args ...string) (string, error) {
			invocations++
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-count" && args[i+1] != "1" {
					return "", fmt.Errorf("fresh-process must pass -count 1, got %s", args[i+1])
				}
			}
			return "goos: linux\ngoarch: amd64\npkg: example\nBenchmarkThreadPressure/10000000it/RawCgo-4\t5\t1000000 ns/op\t42 threads-peak\nPASS\n", nil
		},
	)

	cfg := config{
		out:              outPath,
		benchtime:        "5x",
		count:            6,
		dir:              dir,
		pkg:              ".",
		minIdle:          60.0,
		freshProcess:     true,
		checkCalibration: true,
		lockPath:         filepath.Join(dir, ".lock"),
		skipWarmup:       true,
		arms:             []string{"ThreadPressure/10000000it/RawCgo"},
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("fresh-process run failed: %v", err)
	}
	if invocations != 6 {
		t.Fatalf("expected 6 separate process invocations, got %d", invocations)
	}
	parsed, err := benchfile.Parse(outPath)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if err := parsed.RequireProvenance(); err != nil {
		t.Fatalf("provenance failed: %v", err)
	}
	if got := len(parsed.ByName["BenchmarkThreadPressure/10000000it/RawCgo"]); got != 6 {
		t.Fatalf("expected 6 samples, got %d", got)
	}
}

func TestReadCPUIdleOnCurrentHost(t *testing.T) {
	idle, err := readCPUIdle()
	if err != nil {
		t.Fatalf("readCPUIdle failed: %v", err)
	}
	if idle < 0 || idle > 100 {
		t.Fatalf("idle percentage out of bounds: %.2f", idle)
	}
}
