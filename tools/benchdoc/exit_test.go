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
	benchdocBinOnce sync.Once
	benchdocBinPath string
	benchdocBinErr  error
)

func getBenchdocBin(t *testing.T) string {
	t.Helper()
	benchdocBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "benchdoc-exit-test-*")
		if err != nil {
			benchdocBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "benchdoc")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			benchdocBinErr = err
			t.Logf("build failed: %s", string(out))
			return
		}
		benchdocBinPath = bin
	})
	if benchdocBinErr != nil {
		t.Fatalf("failed to build benchdoc binary: %v", benchdocBinErr)
	}
	return benchdocBinPath
}

func runBenchdoc(t *testing.T, dir string, env []string, args ...string) (string, string, int) {
	t.Helper()
	bin := getBenchdocBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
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

const validBenchResults = `# gusset-bench: v1
# gusset-bench-recorded: 2026-10-10T17:10:17Z
# gusset-bench-host: test-host
# gusset-bench-uname: Linux 6.1 x86_64
# gusset-bench-package: . ./bench/...
# gusset-bench-arms: .
# gusset-bench-benchtime: 1s
# gusset-bench-count: 6
# gusset-bench-cpu: default
# gusset-bench-cpu-idle-before: 80.0
# gusset-bench-cpu-idle-after: 80.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Test CPU
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkGussetCallNoop-8 10000 1000 ns/op 1 B/op 1 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
BenchmarkChannelHop-8 100000 50 ns/op 0 B/op 0 allocs/op
`

const stubBenchstatScript = `#!/bin/sh
cat <<'EOF'
goos: linux
goarch: amd64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Test CPU
                 │ bench/results/linux-amd64.txt │
                 │            sec/op             │
GussetCallNoop-8                     1.000µ ± 1%
ChannelHop-8                         50.00n ± 1%
geomean                              223.6n

                 │ bench/results/linux-amd64.txt │
                 │             B/op              │
GussetCallNoop-8                      1.000 ± 0%
ChannelHop-8                          0.000 ± 0%

                 │ bench/results/linux-amd64.txt │
                 │           allocs/op           │
GussetCallNoop-8                      1.000 ± 0%
ChannelHop-8                          0.000 ± 0%
EOF
`

func setupBenchdocWorkspace(t *testing.T, script string) (ws string, env []string) {
	t.Helper()
	ws = t.TempDir()
	resDir := filepath.Join(ws, "bench", "results")
	if err := os.MkdirAll(resDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resDir, "linux-amd64.txt"), []byte(validBenchResults), 0o644); err != nil {
		t.Fatal(err)
	}
	readme := "# README\n<!-- BENCHDOC:BEGIN -->\nold\n<!-- BENCHDOC:END -->\n"
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte(readme), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(ws, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		stub := filepath.Join(binDir, "benchstat")
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return ws, env
}

func TestExitCode0_CleanAndHelp(t *testing.T) {
	ws, env := setupBenchdocWorkspace(t, stubBenchstatScript)

	for _, flagName := range []string{"-h", "-help", "--help"} {
		t.Run("help_"+flagName, func(t *testing.T) {
			stdout, stderr, code := runBenchdoc(t, ws, env, flagName)
			if code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "usage: benchdoc") {
				t.Errorf("expected usage on stdout, got stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}

	// Regenerate README.md first, then verify -check exits 0.
	stdout, stderr, code := runBenchdoc(t, ws, env)
	if code != 0 {
		t.Fatalf("regenerate exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	stdout, stderr, code = runBenchdoc(t, ws, env, "-check")
	if code != 0 {
		t.Fatalf("clean -check exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExitCode1_OperationalErrors(t *testing.T) {
	t.Run("missing_results_file", func(t *testing.T) {
		ws, env := setupBenchdocWorkspace(t, stubBenchstatScript)
		_, stderr, code := runBenchdoc(t, ws, env, filepath.Join(ws, "nonexistent.txt"))
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("benchstat_fails", func(t *testing.T) {
		ws, env := setupBenchdocWorkspace(t, "#!/bin/sh\necho boom >&2\nexit 1\n")
		_, stderr, code := runBenchdoc(t, ws, env, "-check")
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "benchstat failed") {
			t.Errorf("stderr = %q, want benchstat failed", stderr)
		}
	})

	t.Run("missing_provenance", func(t *testing.T) {
		ws, env := setupBenchdocWorkspace(t, stubBenchstatScript)
		unverified := filepath.Join(ws, "unverified.txt")
		if err := os.WriteFile(unverified, []byte("BenchmarkA-8 100 10 ns/op\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runBenchdoc(t, ws, env, "-check", unverified)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})
}

func TestExitCode2_UsageErrors(t *testing.T) {
	ws, env := setupBenchdocWorkspace(t, stubBenchstatScript)
	cases := []struct {
		name string
		args []string
	}{
		{"unknown_flag", []string{"-nope"}},
		{"extra_positional", []string{"a.txt", "b.txt"}},
		{"check_extra_positional", []string{"-check", "a.txt", "b.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runBenchdoc(t, ws, env, tc.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "usage: benchdoc") {
				t.Errorf("expected usage on stderr, got: %q", stderr)
			}
		})
	}
}

func TestExitCode3_StaleCheck(t *testing.T) {
	ws, env := setupBenchdocWorkspace(t, stubBenchstatScript)
	_, stderr, code := runBenchdoc(t, ws, env, "-check")
	if code != 3 {
		t.Fatalf("stale -check exit %d, want 3\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "out of date") {
		t.Errorf("stderr = %q, want out of date diagnostic", stderr)
	}
}
