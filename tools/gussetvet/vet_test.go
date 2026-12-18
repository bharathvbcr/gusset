package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type cmdResult struct {
	code   int
	stdout string
	stderr string
}

func runCmd(t *testing.T, dir string, extraEnv []string, name string, args ...string) cmdResult {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("failed to run %s %v: %v", name, args, err)
		}
	}
	return cmdResult{
		code:   code,
		stdout: outBuf.String(),
		stderr: errBuf.String(),
	}
}

func buildGussetvetBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gussetvet")
	res := runCmd(t, ".", nil, "go", "build", "-o", bin, ".")
	if res.code != 0 {
		t.Fatalf("failed to build gussetvet: code=%d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	return bin
}

func writeTestModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if _, hasMod := files["go.mod"]; !hasMod {
		write(t, dir, "go.mod", "module example.com/vettest\n\ngo 1.27\n")
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestGoVetToolCleanPackages(t *testing.T) {
	vetBin := buildGussetvetBinary(t)

	t.Run("clean_cgo_shim", func(t *testing.T) {
		modDir := writeTestModule(t, map[string]string{
			"shim/exports.txt": "gusset_a\n",
			"shim/shim.go": `package shim

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
static void gusset_a(void) {}
*/
import "C"

func CallA() { C.gusset_a() }
`,
		})

		res := runCmd(t, modDir, []string{"GOWORK=off"}, "go", "vet", "-vettool="+vetBin, "./...")
		if res.code != 0 {
			t.Fatalf("expected go vet exit 0 on clean cgo package, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if len(strings.TrimSpace(res.stderr)) != 0 {
			t.Errorf("expected clean stderr, got: %s", res.stderr)
		}
	})

	t.Run("clean_allowlisted_cgoprobe", func(t *testing.T) {
		modDir := writeTestModule(t, map[string]string{
			"tests/cgoprobe/probe.go": `package cgoprobe

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func AllocAndFree() {
	p := C.malloc(8)
	C.free(unsafe.Pointer(p))
}
`,
		})

		res := runCmd(t, modDir, []string{"GOWORK=off"}, "go", "vet", "-vettool="+vetBin, "./...")
		if res.code != 0 {
			t.Fatalf("expected go vet exit 0 on allowlisted tests/cgoprobe, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
	})
}

func TestGoVetToolViolatingPackages(t *testing.T) {
	vetBin := buildGussetvetBinary(t)

	cases := []struct {
		name        string
		files       map[string]string
		wantFinding string
	}{
		{
			name: "R1_missing_wrapper",
			files: map[string]string{
				"shim/exports.txt": "gusset_a\ngusset_b\n",
				"shim/shim.go": `package shim

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
static void gusset_a(void) {}
*/
import "C"

func CallA() { C.gusset_a() }
`,
			},
			wantFinding: "R1: export gusset_b has no Go wrapper",
		},
		{
			name: "R4_c_free_call",
			files: map[string]string{
				"leak/leak.go": `package leak

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Drop(p unsafe.Pointer) { C.free(p) }
`,
			},
			wantFinding: "R4: C.free on Rust-owned memory",
		},
		{
			name: "R4_preamble_free",
			files: map[string]string{
				"leak/leak.go": `package leak

/*
#include <stdlib.h>
static void drop_it(void *p) { free(p); }
*/
import "C"

func Drop() { C.drop_it(nil) }
`,
			},
			wantFinding: "R4: free() in a cgo preamble",
		},
		{
			name: "R5_missing_noescape_and_nocallback",
			files: map[string]string{
				"shim/exports.txt": "gusset_a\n",
				"shim/shim.go": `package shim

/*
static void gusset_a(void) {}
*/
import "C"

func CallA() { C.gusset_a() }
`,
			},
			wantFinding: "R5: missing '#cgo noescape gusset_a'",
		},
		{
			name: "R5_missing_nocallback_only",
			files: map[string]string{
				"shim/exports.txt": "gusset_a\n",
				"shim/shim.go": `package shim

/*
#cgo noescape gusset_a
static void gusset_a(void) {}
*/
import "C"

func CallA() { C.gusset_a() }
`,
			},
			wantFinding: "R5: missing '#cgo nocallback gusset_a'",
		},
		{
			name: "R5_export_callback",
			files: map[string]string{
				"cb/cb.go": `package cb

import "C"

//export goCallback
func goCallback() {}
`,
			},
			wantFinding: "R5: //export makes Go callable from C",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := writeTestModule(t, tc.files)
			res := runCmd(t, modDir, []string{"GOWORK=off"}, "go", "vet", "-vettool="+vetBin, "./...")

			// go vet standard: exit 1 on findings
			if res.code != 1 {
				t.Fatalf("expected go vet exit 1 on %s, got %d\nstdout: %s\nstderr: %s", tc.name, res.code, res.stdout, res.stderr)
			}

			combined := res.stdout + res.stderr
			if !strings.Contains(combined, tc.wantFinding) {
				t.Errorf("expected %q in go vet output for %s, got:\n%s", tc.wantFinding, tc.name, combined)
			}
		})
	}
}
