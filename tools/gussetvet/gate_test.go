package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	gateBinOnce sync.Once
	gateBinPath string
	gateBinErr  error
)

func buildGateBinary(t *testing.T) string {
	t.Helper()
	gateBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "gussetvet-gate-bin-*")
		if err != nil {
			gateBinErr = err
			return
		}
		bin := filepath.Join(dir, "gussetvet")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		out, err := cmd.CombinedOutput()
		if err != nil {
			gateBinErr = &buildErr{err: err, out: string(out)}
			return
		}
		gateBinPath = bin
	})
	if gateBinErr != nil {
		t.Fatalf("failed to build gussetvet binary: %v", gateBinErr)
	}
	return gateBinPath
}

type buildErr struct {
	err error
	out string
}

func (e *buildErr) Error() string {
	return e.err.Error() + "\n" + e.out
}

type cmdResult struct {
	code   int
	stdout string
	stderr string
}

func runGateCmd(t *testing.T, dir string, extraEnv []string, name string, args ...string) cmdResult {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("failed to execute %s %v: %v", name, args, err)
		}
	}
	return cmdResult{
		code:   code,
		stdout: outBuf.String(),
		stderr: errBuf.String(),
	}
}

func requireCgo(t *testing.T) {
	t.Helper()
	out, err := exec.Command("go", "env", "CGO_ENABLED").Output()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skip("cgo is not enabled")
	}
}

// TestGateBuildStrictHalt verifies that under `go build -toolexec="<gussetvet> -gate"`,
// packages violating R1, R4, or R5 halt before compilation and emit NO .a archive
// or executable binary to disk.
func TestGateBuildStrictHalt(t *testing.T) {
	requireCgo(t)
	gateBin := buildGateBinary(t)

	cases := []struct {
		name        string
		files       map[string]string
		wantFinding string
		isMain      bool
	}{
		{
			name: "R1_missing_wrapper",
			files: map[string]string{
				"go.mod":      "module example.com/r1bad\n\ngo 1.24\n",
				"exports.txt": "demo_a\ndemo_missing\n",
				"ffi.go": `package r1bad

/*
#cgo noescape demo_a
#cgo nocallback demo_a
static void demo_a(void) {}
*/
import "C"

func A() { C.demo_a() }
`,
			},
			wantFinding: "R1: export demo_missing has no Go wrapper",
		},
		{
			name: "R4_c_free",
			files: map[string]string{
				"go.mod": "module example.com/r4cfree\n\ngo 1.24\n",
				"bad.go": `package r4cfree

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Free(p unsafe.Pointer) { C.free(p) }
`,
			},
			wantFinding: "R4: C.free on Rust-owned memory",
		},
		{
			name: "R4_preamble_free",
			files: map[string]string{
				"go.mod": "module example.com/r4preamble\n\ngo 1.24\n",
				"bad.go": `package r4preamble

/*
#include <stdlib.h>
static void drop_ptr(void *p) { free(p); }
*/
import "C"
import "unsafe"

func Drop(p unsafe.Pointer) { C.drop_ptr(p) }
`,
			},
			wantFinding: "R4: free() in a cgo preamble",
		},
		{
			name: "R5_missing_noescape",
			files: map[string]string{
				"go.mod":      "module example.com/r5noesc\n\ngo 1.24\n",
				"exports.txt": "demo_fn\n",
				"ffi.go": `package r5noesc

/*
#cgo nocallback demo_fn
static void demo_fn(void) {}
*/
import "C"

func Call() { C.demo_fn() }
`,
			},
			wantFinding: "missing '#cgo noescape demo_fn'",
		},
		{
			name: "R5_missing_nocallback",
			files: map[string]string{
				"go.mod":      "module example.com/r5nocb\n\ngo 1.24\n",
				"exports.txt": "demo_fn\n",
				"ffi.go": `package r5nocb

/*
#cgo noescape demo_fn
static void demo_fn(void) {}
*/
import "C"

func Call() { C.demo_fn() }
`,
			},
			wantFinding: "missing '#cgo nocallback demo_fn'",
		},
		{
			name: "R5_export_callback",
			files: map[string]string{
				"go.mod": "module example.com/r5export\n\ngo 1.24\n",
				"cb.go": `package main

import "C"

//export goCallback
func goCallback() {}

func main() {}
`,
			},
			wantFinding: "R5: //export makes Go callable from C",
			isMain:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkgDir := tree(t, tc.files)
			outDir := t.TempDir()
			outName := tc.name + ".a"
			if tc.isMain {
				outName = tc.name
			}
			targetOut := filepath.Join(outDir, outName)

			res := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
				"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-o", targetOut, ".")

			if res.code == 0 {
				t.Fatalf("gate breached: expected non-zero exit code for %s, got 0\nstdout: %s\nstderr: %s",
					tc.name, res.stdout, res.stderr)
			}

			combined := res.stdout + res.stderr
			if !strings.Contains(combined, tc.wantFinding) {
				t.Errorf("expected diagnostic %q in output, got:\n%s", tc.wantFinding, combined)
			}

			if fi, err := os.Stat(targetOut); !os.IsNotExist(err) {
				t.Fatalf("CRITICAL BREACH: output %s was emitted despite violation (size=%d)", targetOut, fi.Size())
			}
		})
	}
}

// TestGateEvasionResistance verifies that -gcflags=-std and symlink-to-GOROOT
// attacks cannot bypass gussetvet -gate.
func TestGateEvasionResistance(t *testing.T) {
	requireCgo(t)
	gateBin := buildGateBinary(t)

	t.Run("evasion_gcflags_std_bypass", func(t *testing.T) {
		pkgDir := tree(t, map[string]string{
			"go.mod": "module example.com/evadestd\n\ngo 1.24\n",
			"bad.go": `package evadestd

/*
#include <stdlib.h>
*/
import "C"
import "unsafe"

func Free(p unsafe.Pointer) { C.free(p) }
`,
		})
		targetArchive := filepath.Join(t.TempDir(), "evaded.a")
		res := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-gcflags=-std", "-o", targetArchive, ".")

		if res.code == 0 {
			t.Fatalf("CRITICAL EVASION: -gcflags=-std bypassed gussetvet -gate")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "R4: C.free") {
			t.Errorf("expected R4 diagnostic, got:\n%s", combined)
		}
		if _, err := os.Stat(targetArchive); !os.IsNotExist(err) {
			t.Fatalf("CRITICAL EVASION: archive %s emitted despite -gcflags=-std violation", targetArchive)
		}
	})

	t.Run("evasion_symlink_to_goroot_with_gcflags_std", func(t *testing.T) {
		gorootOut, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to get GOROOT: %v", err)
		}
		goroot := strings.TrimSpace(string(gorootOut))
		stdCmpFile := filepath.Join(goroot, "src", "cmp", "cmp.go")
		if _, err := os.Stat(stdCmpFile); err != nil {
			t.Skipf("stdlib file %s not found: %v", stdCmpFile, err)
		}

		pkgDir := tree(t, map[string]string{
			"go.mod": "module example.com/attackcmp\n\ngo 1.24\n",
			"bad.go": `package cmp

//export sneakCallback
func sneakCallback() {}
`,
		})
		if err := os.Symlink(stdCmpFile, filepath.Join(pkgDir, "cmp.go")); err != nil {
			t.Fatal(err)
		}

		targetArchive := filepath.Join(t.TempDir(), "evaded_cmp.a")
		res := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-gcflags=-std", "-o", targetArchive, ".")

		if res.code == 0 {
			t.Fatalf("CRITICAL EVASION: symlink stdlib evasion bypassed gussetvet -gate")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "R5: //export") {
			t.Errorf("expected R5 //export diagnostic, got:\n%s", combined)
		}
		if _, err := os.Stat(targetArchive); !os.IsNotExist(err) {
			t.Fatalf("CRITICAL EVASION: archive %s emitted despite symlink evasion", targetArchive)
		}
	})
}

// TestGateCleanBuildsAndAllowlist verifies that compliant cgo packages,
// explicit -exports / GUSSETVET_EXPORTS overrides, pure-Go executables, and
// the allowlisted tests/cgoprobe package build cleanly through gussetvet -gate.
func TestGateCleanBuildsAndAllowlist(t *testing.T) {
	requireCgo(t)
	gateBin := buildGateBinary(t)

	t.Run("clean_cgo_with_local_exports", func(t *testing.T) {
		pkgDir := tree(t, map[string]string{
			"go.mod":      "module example.com/cleancgo\n\ngo 1.24\n",
			"exports.txt": "demo_ok\n",
			"ffi.go": `package cleancgo

/*
#cgo noescape demo_ok
#cgo nocallback demo_ok
static int demo_ok(void) { return 42; }
*/
import "C"

func OK() int { return int(C.demo_ok()) }
`,
		})
		outArchive := filepath.Join(t.TempDir(), "cleancgo.a")
		res := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-o", outArchive, ".")
		if res.code != 0 {
			t.Fatalf("expected exit 0 on clean cgo package, got %d\nstdout: %s\nstderr: %s",
				res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outArchive); err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty archive at %s, err: %v", outArchive, err)
		}
	})

	t.Run("exports_override_flag_and_env", func(t *testing.T) {
		pkgDir := tree(t, map[string]string{
			"go.mod": "module example.com/override\n\ngo 1.24\n",
			"ffi.go": `package override

/*
#cgo noescape demo_ok
#cgo nocallback demo_ok
static int demo_ok(void) { return 1; }
*/
import "C"

func OK() int { return int(C.demo_ok()) }
`,
		})
		exportsFile := filepath.Join(t.TempDir(), "custom-exports.txt")
		if err := os.WriteFile(exportsFile, []byte("demo_ok\ndemo_unwrapped\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Via -exports flag: must fail on demo_unwrapped.
		out1 := filepath.Join(t.TempDir(), "override1.a")
		res1 := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate -exports "+exportsFile, "-a", "-o", out1, ".")
		if res1.code == 0 || !strings.Contains(res1.stdout+res1.stderr, "demo_unwrapped") {
			t.Fatalf("-exports override did not catch demo_unwrapped: code=%d\nstderr=%s", res1.code, res1.stderr)
		}
		if _, err := os.Stat(out1); !os.IsNotExist(err) {
			t.Fatalf("archive %s emitted despite -exports violation", out1)
		}

		// Via GUSSETVET_EXPORTS env var: must fail on demo_unwrapped.
		out2 := filepath.Join(t.TempDir(), "override2.a")
		res2 := runGateCmd(t, pkgDir, []string{"GOWORK=off", envExports + "=" + exportsFile},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-o", out2, ".")
		if res2.code == 0 || !strings.Contains(res2.stdout+res2.stderr, "demo_unwrapped") {
			t.Fatalf("GUSSETVET_EXPORTS override did not catch demo_unwrapped: code=%d\nstderr=%s", res2.code, res2.stderr)
		}
		if _, err := os.Stat(out2); !os.IsNotExist(err) {
			t.Fatalf("archive %s emitted despite GUSSETVET_EXPORTS violation", out2)
		}
	})

	t.Run("clean_pure_go_executable", func(t *testing.T) {
		pkgDir := tree(t, map[string]string{
			"go.mod":  "module example.com/cleanapp\n\ngo 1.24\n",
			"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"GUSSET_GATE_OK\") }\n",
		})
		outBin := filepath.Join(t.TempDir(), "cleanapp")
		res := runGateCmd(t, pkgDir, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-o", outBin, ".")
		if res.code != 0 {
			t.Fatalf("expected exit 0 on clean executable, got %d\nstderr: %s", res.code, res.stderr)
		}
		runRes := runGateCmd(t, pkgDir, nil, outBin)
		if runRes.code != 0 || !strings.Contains(runRes.stdout, "GUSSET_GATE_OK") {
			t.Fatalf("clean binary failed: code=%d stdout=%q stderr=%q", runRes.code, runRes.stdout, runRes.stderr)
		}
	})

	t.Run("allowlisted_tests_cgoprobe", func(t *testing.T) {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		outArchive := filepath.Join(t.TempDir(), "cgoprobe.a")
		res := runGateCmd(t, repoRoot, []string{"GOWORK=off"},
			"go", "build", "-toolexec="+gateBin+" -gate", "-a", "-o", outArchive, "./tests/cgoprobe")
		if res.code != 0 {
			t.Fatalf("allowlisted tests/cgoprobe failed gated build: code=%d\nstdout: %s\nstderr: %s",
				res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outArchive); err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty archive for tests/cgoprobe, err: %v", err)
		}
	})
}

// TestGateExitCodesAndHelpers verifies exit code contracts directly:
// 0 clean / version query, 1 parse or config error (outranking findings),
// 2 usage error, 3 rule violation, and cleanEnv stripping -toolexec.
func TestGateExitCodesAndHelpers(t *testing.T) {
	t.Run("exit_2_missing_tool", func(t *testing.T) {
		var out, errBuf strings.Builder
		if code := realMain([]string{"-gate"}, &out, &errBuf); code != exitUsage {
			t.Fatalf("want exit %d, got %d; stderr: %s", exitUsage, code, errBuf.String())
		}
	})

	t.Run("exit_3_on_violation", func(t *testing.T) {
		dir := t.TempDir()
		bad := filepath.Join(dir, "bad.go")
		write(t, dir, "bad.go", "package p\nimport \"C\"\nimport \"unsafe\"\nfunc f(p unsafe.Pointer) { C.free(p) }\n")
		var out, errBuf strings.Builder
		code := runGate("/nonexistent/compile", []string{"-o", "out.a", bad}, "", nil, &out, &errBuf)
		if code != exitFindings {
			t.Fatalf("want exit %d, got %d; stderr: %s", exitFindings, code, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "R4: C.free") {
			t.Errorf("expected R4 diagnostic, got: %s", errBuf.String())
		}
	})

	t.Run("exit_1_outranks_exit_3", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "bad.go", "package p\nimport \"C\"\nimport \"unsafe\"\nfunc f(p unsafe.Pointer) { C.free(p) }\n")
		write(t, dir, "syntax.go", "package p\nfunc broken( {\n")
		var out, errBuf strings.Builder
		code := runGate("/nonexistent/compile", []string{
			"-o", "out.a",
			filepath.Join(dir, "bad.go"),
			filepath.Join(dir, "syntax.go"),
		}, "", nil, &out, &errBuf)
		if code != exitFailed {
			t.Fatalf("exit 1 must outrank exit 3; got %d; stderr: %s", code, errBuf.String())
		}
	})

	t.Run("version_query_passthrough", func(t *testing.T) {
		compileOut, err := exec.Command("go", "tool", "-n", "compile").Output()
		if err != nil {
			t.Skip("cannot locate compile tool")
		}
		compilePath := strings.TrimSpace(string(compileOut))
		var out, errBuf strings.Builder
		code := runGate(compilePath, []string{"-V=full"}, "", nil, &out, &errBuf)
		if code != exitClean {
			t.Fatalf("version query failed: code=%d stderr=%s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "compile version") {
			t.Errorf("unexpected -V=full stdout: %q", out.String())
		}
	})

	t.Run("cleanEnv_strips_toolexec", func(t *testing.T) {
		in := []string{
			"PATH=/usr/bin",
			"GOFLAGS=-v -toolexec=/tmp/gussetvet -tags=foo",
			"HOME=/tmp",
		}
		got := cleanEnv(in)
		joined := strings.Join(got, "\n")
		if strings.Contains(joined, "-toolexec") {
			t.Errorf("cleanEnv failed to strip -toolexec:\n%s", joined)
		}
		if !strings.Contains(joined, "GOFLAGS=-v -tags=foo") {
			t.Errorf("cleanEnv lost non-toolexec GOFLAGS:\n%s", joined)
		}

		// Two-token form: -toolexec <path>
		in2 := []string{"GOFLAGS=-toolexec /tmp/gussetvet -race"}
		got2 := cleanEnv(in2)
		if len(got2) != 1 || got2[0] != "GOFLAGS=-race" {
			t.Errorf("cleanEnv two-token form: got %v, want [GOFLAGS=-race]", got2)
		}

		// Only -toolexec -> GOFLAGS removed completely
		in3 := []string{"GOFLAGS=-toolexec=/tmp/gussetvet"}
		got3 := cleanEnv(in3)
		if len(got3) != 0 {
			t.Errorf("cleanEnv empty GOFLAGS: got %v, want []", got3)
		}
	})
}
