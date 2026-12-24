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
	gussetvetBinOnce sync.Once
	gussetvetBinPath string
	gussetvetBinErr  error
)

func getGussetvetBin(t *testing.T) string {
	t.Helper()
	gussetvetBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "gussetvet-exit-test-*")
		if err != nil {
			gussetvetBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "gussetvet")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			gussetvetBinErr = err
			t.Logf("build failed: %s", string(out))
			return
		}
		gussetvetBinPath = bin
	})
	if gussetvetBinErr != nil {
		t.Fatalf("failed to build gussetvet binary: %v", gussetvetBinErr)
	}
	return gussetvetBinPath
}

func runGussetvet(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	bin := getGussetvetBin(t)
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

func makeVetModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const cleanShim = `package ffi
/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
*/
import "C"
func A() { C.gusset_a() }
`

func TestExitCode0_CleanAndHelp(t *testing.T) {
	for _, flagName := range []string{"-h", "-help", "--help"} {
		t.Run("help_"+flagName, func(t *testing.T) {
			stdout, stderr, code := runGussetvet(t, flagName)
			if code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "Usage:\n  gussetvet") {
				t.Errorf("expected Usage on stdout, got stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}

	mod := makeVetModule(t, map[string]string{
		"go.mod":                   "module example.com/clean\n\ngo 1.27\n",
		"internal/ffi/exports.txt": "gusset_a\n",
		"internal/ffi/ffi.go":      cleanShim,
	})
	stdout, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
	if code != 0 {
		t.Fatalf("clean run exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestExitCode1_OperationalErrorsAndPrecedence(t *testing.T) {
	t.Run("missing_exports", func(t *testing.T) {
		mod := makeVetModule(t, map[string]string{
			"go.mod":              "module example.com/missing\n\ngo 1.27\n",
			"internal/ffi/ffi.go": cleanShim,
		})
		_, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("no_go_mod", func(t *testing.T) {
		dir := makeVetModule(t, map[string]string{
			"exports.txt": "gusset_a\n",
			"ffi.go":      cleanShim,
		})
		_, stderr, code := runGussetvet(t, dir)
		if code != 1 {
			t.Fatalf("exit %d, want 1\nstderr: %s", code, stderr)
		}
	})

	t.Run("parse_error_outranks_violation", func(t *testing.T) {
		// Module has BOTH an R5 violation in ffi.go AND a Go syntax error in broken.go.
		// Operational failure (1) must outrank findings (3).
		mod := makeVetModule(t, map[string]string{
			"go.mod":                   "module example.com/prec\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_a\n",
			"internal/ffi/ffi.go": `package ffi
/*
#cgo LDFLAGS: -lgusset
*/
import "C"
func A() { C.gusset_a() }
`,
			"broken.go": "package prec\nfunc broken( {\n",
		})
		_, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
		if code != 1 {
			t.Fatalf("precedence violation: expected exit 1 on parse error + R5 violation, got %d\nstderr: %s", code, stderr)
		}
	})
}

func TestExitCode2_UsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"unknown_flag", []string{"-bogus"}},
		{"extra_positional", []string{"-scan-module", "a", "b"}},
		{"empty_exports", []string{"-exports", "", "a"}},
		{"space_tags", []string{"-tags", "a b", "a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runGussetvet(t, tc.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "Usage:\n  gussetvet") {
				t.Errorf("expected Usage on stderr, got: %q", stderr)
			}
		})
	}
}

func TestExitCode3_PolicyViolations(t *testing.T) {
	t.Run("R5_missing_directive", func(t *testing.T) {
		mod := makeVetModule(t, map[string]string{
			"go.mod":                   "module example.com/r5\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_a\n",
			"internal/ffi/ffi.go": `package ffi
/*
#cgo LDFLAGS: -lgusset
*/
import "C"
func A() { C.gusset_a() }
`,
		})
		_, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "missing '#cgo noescape gusset_a'") {
			t.Errorf("stderr = %q, want R5 violation", stderr)
		}
	})

	t.Run("R4_c_free", func(t *testing.T) {
		mod := makeVetModule(t, map[string]string{
			"go.mod":                   "module example.com/r4\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_a\n",
			"internal/ffi/ffi.go":      cleanShim,
			"leak.go":                  "package r4\nimport \"C\"\nimport \"unsafe\"\nfunc f(p unsafe.Pointer) { C.free(p) }\n",
		})
		_, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "R4:") {
			t.Errorf("stderr = %q, want R4 violation", stderr)
		}
	})

	t.Run("R1_missing_wrapper", func(t *testing.T) {
		mod := makeVetModule(t, map[string]string{
			"go.mod":                   "module example.com/r1\n\ngo 1.27\n",
			"internal/ffi/exports.txt": "gusset_a\ngusset_b\n",
			"internal/ffi/ffi.go":      cleanShim,
		})
		_, stderr, code := runGussetvet(t, filepath.Join(mod, "internal", "ffi"))
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "R1:") {
			t.Errorf("stderr = %q, want R1 violation", stderr)
		}
	})
}
