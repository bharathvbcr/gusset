package main_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	benchgateBinOnce sync.Once
	benchgateBinPath string
	benchgateBinErr  error
)

func getBenchgateBin(t *testing.T) string {
	t.Helper()
	benchgateBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "benchgate-exit-test-*")
		if err != nil {
			benchgateBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "benchgate")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			benchgateBinErr = err
			t.Logf("build failed: %s", string(out))
			return
		}
		benchgateBinPath = bin
	})
	if benchgateBinErr != nil {
		t.Fatalf("failed to build benchgate binary: %v", benchgateBinErr)
	}
	return benchgateBinPath
}

func runBenchgate(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	bin := getBenchgateBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("command failed to start: %v", err)
		}
	}
	return stdout.String(), stderr.String(), code
}

func TestExitCode0_CleanAndHelp(t *testing.T) {
	// Help flags at top level and on both subcommands.
	for _, args := range [][]string{
		{"-h"},
		{"-help"},
		{"--help"},
		{"allocs", "-h"},
		{"allocs", "-help"},
		{"regress", "-h"},
		{"regress", "-help"},
	} {
		t.Run("help_"+strings.Join(args, "_"), func(t *testing.T) {
			stdout, stderr, code := runBenchgate(t, args...)
			if code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "usage:") {
				t.Errorf("expected usage on stdout, got stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}

	dir := t.TempDir()
	allocFile := filepath.Join(dir, "allocs.txt")
	if err := os.WriteFile(allocFile, []byte(
		"BenchmarkChannelHop-8 1000 50 ns/op 0 B/op 0 allocs/op\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runBenchgate(t, "allocs", "-max", "ChannelHop=0", allocFile)
	if code != 0 {
		t.Fatalf("clean allocs exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}

	stdout, stderr, code = runBenchgate(t, "regress", "-threshold", "10", "testdata/n6_steady.csv")
	if code != 0 {
		t.Fatalf("clean regress exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExitCode1_OperationalErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.txt")

	t.Run("allocs_missing_file", func(t *testing.T) {
		_, stderr, code := runBenchgate(t, "allocs", "-max", "ChannelHop=0", missing)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("regress_missing_file", func(t *testing.T) {
		_, stderr, code := runBenchgate(t, "regress", "-threshold", "10", missing)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("regress_empty_csv", func(t *testing.T) {
		empty := filepath.Join(t.TempDir(), "empty.csv")
		if err := os.WriteFile(empty, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runBenchgate(t, "regress", "-threshold", "10", empty)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})
}

func TestExitCode2_UsageErrors(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(f, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{"no_args", nil, "usage:"},
		{"unknown_subcommand", []string{"bogus"}, "unknown subcommand"},
		{"allocs_unknown_flag", []string{"allocs", "-nope", f}, "flag provided but not defined"},
		{"allocs_missing_max", []string{"allocs", f}, "usage:"},
		{"allocs_duplicate_max", []string{"allocs", "-max", "ChannelHop=0", "-max", "ChannelHop=1", f}, "duplicate bound"},
		{"allocs_extra_arg", []string{"allocs", "-max", "ChannelHop=0", f, f}, "usage:"},
		{"regress_unknown_flag", []string{"regress", "-nope", f}, "flag provided but not defined"},
		{"regress_extra_arg", []string{"regress", f, f}, "usage:"},
		{"regress_bad_min_samples", []string{"regress", "-min-samples", "0", f}, "at least 1"},
		{"regress_empty_allow", []string{"regress", "-allow-one-sided", "", f}, "empty benchmark name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runBenchgate(t, tc.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr, tc.wantStderr)
			}
		})
	}
}

func TestExitCode3_Findings(t *testing.T) {
	dir := t.TempDir()

	t.Run("allocs_over_bound", func(t *testing.T) {
		over := filepath.Join(dir, "over.txt")
		if err := os.WriteFile(over, []byte(
			"BenchmarkChannelHop-8 1000 50 ns/op 8 B/op 2 allocs/op\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runBenchgate(t, "allocs", "-max", "ChannelHop=0", over)
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "exceeds the bound") {
			t.Errorf("stderr = %q, want bound violation", stderr)
		}
	})

	t.Run("regress_threshold_violation", func(t *testing.T) {
		reg := filepath.Join(dir, "reg.csv")
		body := ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\nSlow-8,1.0,1%,1.5,1%,+50.00%,p=0.000 n=10\n"
		if err := os.WriteFile(reg, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runBenchgate(t, "regress", "-threshold", "10", reg)
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "Slow-8") {
			t.Errorf("stderr = %q, want regression name", stderr)
		}
	})

	t.Run("regress_min_samples_violation", func(t *testing.T) {
		_, stderr, code := runBenchgate(t, "regress", "testdata/n1_regressed.csv")
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
	})
}
