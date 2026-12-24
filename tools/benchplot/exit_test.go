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
	benchplotBinOnce sync.Once
	benchplotBinPath string
	benchplotBinErr  error
)

func getBenchplotBin(t *testing.T) string {
	t.Helper()
	benchplotBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "benchplot-exit-test-*")
		if err != nil {
			benchplotBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "benchplot")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			benchplotBinErr = err
			t.Logf("build failed: %s", string(out))
			return
		}
		benchplotBinPath = bin
	})
	if benchplotBinErr != nil {
		t.Fatalf("failed to build benchplot binary: %v", benchplotBinErr)
	}
	return benchplotBinPath
}

func runBenchplot(t *testing.T, dir string, args ...string) (string, string, int) {
	t.Helper()
	bin := getBenchplotBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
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

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestExitCode0_CleanAndHelp(t *testing.T) {
	root := repoRoot(t)
	for _, flagName := range []string{"-h", "-help", "--help"} {
		t.Run("help_"+flagName, func(t *testing.T) {
			stdout, stderr, code := runBenchplot(t, root, flagName)
			if code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "usage: benchplot") {
				t.Errorf("expected usage on stdout, got stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}

	stdout, stderr, code := runBenchplot(t, root, "-check")
	if code != 0 {
		t.Fatalf("clean -check exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExitCode1_OperationalErrors(t *testing.T) {
	// Empty working directory has no bench/results/crossover files.
	_, stderr, code := runBenchplot(t, t.TempDir(), "-check")
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
	}
}

func TestExitCode2_UsageErrors(t *testing.T) {
	root := repoRoot(t)
	cases := []struct {
		name string
		args []string
	}{
		{"unknown_flag", []string{"-nope"}},
		{"positional_arg", []string{"extra.txt"}},
		{"check_with_positional_arg", []string{"-check", "extra.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runBenchplot(t, root, tc.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "usage: benchplot") {
				t.Errorf("expected usage on stderr, got: %q", stderr)
			}
		})
	}
}

func TestExitCode3_StaleCheck(t *testing.T) {
	root := repoRoot(t)
	ws := t.TempDir()

	// Symlink bench/ read-only into workspace; create docs/ with a stale choosing.md.
	if err := os.Symlink(filepath.Join(root, "bench"), filepath.Join(ws, "bench")); err != nil {
		t.Fatal(err)
	}
	docsDir := filepath.Join(ws, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "docs", "img"), filepath.Join(docsDir, "img")); err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(filepath.Join(root, "docs", "choosing.md"))
	if err != nil {
		t.Fatal(err)
	}
	// The committed document with one line of a generated block changed, so every
	// block benchplot writes is still there to be compared.
	const begin = "<!-- BENCHPLOT:BEGIN -->\n"
	if !strings.Contains(string(current), begin) {
		t.Fatalf("docs/choosing.md has no %q marker", begin)
	}
	staleDoc := strings.Replace(string(current), begin, begin+"stale table\n", 1)
	if err := os.WriteFile(filepath.Join(docsDir, "choosing.md"), []byte(staleDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := runBenchplot(t, ws, "-check")
	if code != 3 {
		t.Fatalf("stale -check exit %d, want 3\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "stale") {
		t.Errorf("stderr = %q, want stale diagnostic", stderr)
	}
}
