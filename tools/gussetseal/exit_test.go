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
	gussetsealBinOnce sync.Once
	gussetsealBinPath string
	gussetsealBinErr  error
)

func getGussetsealBin(t *testing.T) string {
	t.Helper()
	gussetsealBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "gussetseal-exit-test-*")
		if err != nil {
			gussetsealBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "gussetseal")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			gussetsealBinErr = err
			t.Logf("build failed: %s", string(out))
			return
		}
		gussetsealBinPath = bin
	})
	if gussetsealBinErr != nil {
		t.Fatalf("failed to build gussetseal binary: %v", gussetsealBinErr)
	}
	return gussetsealBinPath
}

func runGussetseal(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	bin := getGussetsealBin(t)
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

func compileTestObject(t *testing.T, dir, name, cSrc string) string {
	t.Helper()
	cPath := filepath.Join(dir, name+".c")
	oPath := filepath.Join(dir, name+".o")
	if err := os.WriteFile(cPath, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cc", "-c", "-fPIC", "-o", oPath, cPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cc failed: %v\n%s", err, out)
	}
	return oPath
}

func TestExitCode0_CleanAndHelp(t *testing.T) {
	for _, flagName := range []string{"-h", "-help", "--help"} {
		t.Run("help_"+flagName, func(t *testing.T) {
			stdout, stderr, code := runGussetseal(t, flagName)
			if code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "usage: gussetseal") {
				t.Errorf("expected usage on stdout, got stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}

	dir := t.TempDir()
	cleanObj := compileTestObject(t, dir, "clean", "static int helper(int x) { return x; }\nint ea_call(int x) { return helper(x); }\n")
	stdout, stderr, code := runGussetseal(t, "-prefix", "ea_", "-verify", cleanObj)
	if code != 0 {
		t.Fatalf("clean -verify exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExitCode1_OperationalErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.o")

	t.Run("verify_missing_object", func(t *testing.T) {
		_, stderr, code := runGussetseal(t, "-prefix", "ea_", "-verify", missing)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("verify_non_object_file", func(t *testing.T) {
		bad := filepath.Join(dir, "notanobj.o")
		if err := os.WriteFile(bad, []byte("not an elf or macho"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runGussetseal(t, "-prefix", "ea_", "-verify", bad)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("seal_missing_archive", func(t *testing.T) {
		_, stderr, code := runGussetseal(t, "-prefix", "ea_", "-o", filepath.Join(dir, "out.a"), filepath.Join(dir, "missing.a"))
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("strip_lto_missing_input", func(t *testing.T) {
		_, stderr, code := runGussetseal(t, "-strip-lto", "-o", filepath.Join(dir, "out.a"), filepath.Join(dir, "missing.a"))
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})
}

func TestExitCode2_UsageErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		args []string
	}{
		{"no_args", nil},
		{"unknown_flag", []string{"-nope"}},
		{"strip_lto_with_verify", []string{"-strip-lto", "-verify", "in.o"}},
		{"strip_lto_with_prefix", []string{"-strip-lto", "-prefix", "ea_", "-o", "out.a", "in.a"}},
		{"strip_lto_with_empty_prefix", []string{"-strip-lto", "-prefix=", "-o", "out.a", "in.a"}},
		{"tree_without_strip_lto", []string{"-tree", dir}},
		{"missing_prefix_verify", []string{"-verify", "in.o"}},
		{"missing_prefix_seal", []string{"-o", "out.a", "in.a"}},
		{"reserved_prefix_verify", []string{"-prefix", "gusset_", "-verify", "in.o"}},
		{"reserved_prefix_seal", []string{"-prefix", "rust_", "-o", "out.a", "in.a"}},
		{"both_verify_and_o", []string{"-prefix", "ea_", "-verify", "-o", "out.a", "in.o"}},
		{"extra_positional", []string{"-prefix", "ea_", "-verify", "a.o", "b.o"}},
		{"stage_with_strip_lto", []string{"-stage", "-strip-lto", "-o", "d/out.a", "in.a"}},
		{"stage_with_prefix", []string{"-stage", "-prefix", "ea_", "-o", "d/out.a", "in.a"}},
		{"stage_without_output", []string{"-stage", "in.a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runGussetseal(t, tc.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "usage: gussetseal") {
				t.Errorf("expected usage on stderr, got: %q", stderr)
			}
		})
	}
}

func TestExitCode3_VerifyFindings(t *testing.T) {
	dir := t.TempDir()

	t.Run("leaked_global", func(t *testing.T) {
		leakedObj := compileTestObject(t, dir, "leaked", "int helper(int x) { return x; }\nint ea_call(int x) { return helper(x); }\n")
		_, stderr, code := runGussetseal(t, "-prefix", "ea_", "-verify", leakedObj)
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "helper") {
			t.Errorf("stderr = %q, want leaked symbol name", stderr)
		}
	})

	t.Run("no_exported_prefix", func(t *testing.T) {
		emptyObj := compileTestObject(t, dir, "empty", "static int helper(int x) { return x; }\nint (*keep)(int) = 0;\n")
		_, stderr, code := runGussetseal(t, "-prefix", "ea_", "-verify", emptyObj)
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "export nothing") {
			t.Errorf("stderr = %q, want export nothing diagnostic", stderr)
		}
	})
}
