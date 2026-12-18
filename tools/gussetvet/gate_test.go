package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGateStrictHaltNonEmission verifies that under go build -toolexec="<gussetvet> -gate",
// any package violating R1, R4, or R5 is strictly halted before object emission
// and NO .a archive or binary is written to disk.
func TestGateStrictHaltNonEmission(t *testing.T) {
	vetBin := buildGussetvetBinary(t)

	cases := []struct {
		name        string
		pkg         string
		files       map[string]string
		wantFinding string
	}{
		{
			name: "R1_missing_wrapper",
			pkg:  "./shim",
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
			name: "R4_c_free",
			pkg:  "./leak",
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
			pkg:  "./leak",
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
			name: "R5_missing_noescape_nocallback",
			pkg:  "./shim",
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
			name: "R5_export_callback",
			pkg:  "./cb",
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
			outArchive := filepath.Join(t.TempDir(), tc.name+".a")

			res := runCmd(t, modDir, []string{"GOWORK=off"},
				"go", "build", "-toolexec="+vetBin+" -gate", "-a", "-o", outArchive, tc.pkg)

			if res.code == 0 {
				t.Fatalf("BREACH: expected non-zero exit code for %s, got 0", tc.name)
			}
			combined := res.stdout + res.stderr
			if !strings.Contains(combined, tc.wantFinding) {
				t.Errorf("expected finding %q in output, got:\n%s", tc.wantFinding, combined)
			}
			// Forensic check: target archive MUST NOT exist on disk.
			if fi, err := os.Stat(outArchive); !os.IsNotExist(err) {
				t.Fatalf("CRITICAL BREACH: output archive %s was emitted despite findings (size=%d)", outArchive, fi.Size())
			}
		})
	}
}

func TestGateExitCode3Directly(t *testing.T) {
	vetBin := buildGussetvetBinary(t)
	modDir := writeTestModule(t, map[string]string{
		"leak/leak.go": `package leak

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Drop(p unsafe.Pointer) { C.free(p) }
`,
	})
	leakFile := filepath.Join(modDir, "leak", "leak.go")
	res := runCmd(t, modDir, nil, vetBin, "-gate", "compile", "-o", filepath.Join(t.TempDir(), "out.a"), leakFile)
	if res.code != exitFindings {
		t.Fatalf("expected gate exit code %d on findings, got %d\nstdout: %s\nstderr: %s", exitFindings, res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "R4: C.free") {
		t.Errorf("expected R4 diagnostic on stderr, got:\n%s", res.stderr)
	}
}

func TestGateCleanPassThrough(t *testing.T) {
	vetBin := buildGussetvetBinary(t)

	t.Run("clean_cgo_executable", func(t *testing.T) {
		modDir := writeTestModule(t, map[string]string{
			"exports.txt": "gusset_a\n",
			"main.go": `package main

/*
#cgo noescape gusset_a
#cgo nocallback gusset_a
static int gusset_a(void) { return 42; }
*/
import "C"
import "fmt"

func main() { fmt.Println(int(C.gusset_a())) }
`,
		})
		outBin := filepath.Join(t.TempDir(), "clean_app")
		res := runCmd(t, modDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+vetBin+" -gate", "-a", "-o", outBin, ".")
		if res.code != 0 {
			t.Fatalf("expected exit 0 for clean cgo executable, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outBin); err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty binary at %s", outBin)
		}
		runRes := runCmd(t, modDir, nil, outBin)
		if runRes.code != 0 || strings.TrimSpace(runRes.stdout) != "42" {
			t.Fatalf("clean binary failed execution: code=%d stdout=%q stderr=%q", runRes.code, runRes.stdout, runRes.stderr)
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
		outArchive := filepath.Join(t.TempDir(), "cgoprobe.a")
		res := runCmd(t, modDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+vetBin+" -gate", "-a", "-o", outArchive, "./tests/cgoprobe")
		if res.code != 0 {
			t.Fatalf("expected exit 0 for allowlisted tests/cgoprobe, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outArchive); err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty archive at %s", outArchive)
		}
	})
}

func TestGateEvasionAttempts(t *testing.T) {
	vetBin := buildGussetvetBinary(t)

	t.Run("gcflags_std_bypass", func(t *testing.T) {
		modDir := writeTestModule(t, map[string]string{
			"leak/leak.go": `package leak

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Drop(p unsafe.Pointer) { C.free(p) }
`,
		})
		outArchive := filepath.Join(t.TempDir(), "evaded.a")
		res := runCmd(t, modDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+vetBin+" -gate", "-a", "-gcflags=-std", "-o", outArchive, "./leak")
		if res.code == 0 {
			t.Fatalf("CRITICAL EVASION: -gcflags=-std bypassed gussetvet -gate!")
		}
		if !strings.Contains(res.stdout+res.stderr, "R4:") {
			t.Errorf("expected R4 diagnostic, got:\n%s\n%s", res.stdout, res.stderr)
		}
		if _, err := os.Stat(outArchive); !os.IsNotExist(err) {
			t.Fatalf("CRITICAL EVASION: archive %s emitted under -gcflags=-std!", outArchive)
		}
	})

	t.Run("gcflags_std_symlink_evasion", func(t *testing.T) {
		gorootOut, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to get GOROOT: %v", err)
		}
		goroot := strings.TrimSpace(string(gorootOut))
		stdCmpFile := filepath.Join(goroot, "src", "cmp", "cmp.go")
		if _, err := os.Stat(stdCmpFile); err != nil {
			t.Skipf("stdlib file %s not found: %v", stdCmpFile, err)
		}

		modDir := writeTestModule(t, map[string]string{
			"go.mod": "module attackcmp\n\ngo 1.27\n",
			"bad.go": `package cmp

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Exploit(p unsafe.Pointer) { C.free(p) }
`,
		})
		if err := os.Symlink(stdCmpFile, filepath.Join(modDir, "cmp.go")); err != nil {
			t.Fatal(err)
		}

		outArchive := filepath.Join(t.TempDir(), "evaded_cmp.a")
		res := runCmd(t, modDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+vetBin+" -gate", "-a", "-gcflags=-std", "-o", outArchive, ".")
		if res.code == 0 {
			t.Fatalf("CRITICAL EVASION: symlink stdlib evasion bypassed gussetvet -gate!")
		}
		if !strings.Contains(res.stdout+res.stderr, "R4:") {
			t.Errorf("expected R4 diagnostic, got:\n%s\n%s", res.stdout, res.stderr)
		}
		if _, err := os.Stat(outArchive); !os.IsNotExist(err) {
			t.Fatalf("CRITICAL EVASION: archive %s emitted via symlink evasion!", outArchive)
		}
	})
}

func TestStripToolexecFromEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"GOFLAGS=-mod=readonly -toolexec=/tmp/gussetvet -tags=foo",
	}
	got := stripToolexecFromEnv(in)
	var goflags string
	for _, kv := range got {
		if strings.HasPrefix(kv, "GOFLAGS=") {
			goflags = strings.TrimPrefix(kv, "GOFLAGS=")
		}
	}
	if goflags != "-mod=readonly -tags=foo" {
		t.Fatalf("GOFLAGS = %q, want %q", goflags, "-mod=readonly -tags=foo")
	}

	inSpace := []string{
		"GOFLAGS=-toolexec /tmp/gussetvet -v",
	}
	gotSpace := stripToolexecFromEnv(inSpace)
	if len(gotSpace) != 1 || gotSpace[0] != "GOFLAGS=-v" {
		t.Fatalf("space-separated -toolexec: got %v, want [GOFLAGS=-v]", gotSpace)
	}
}
