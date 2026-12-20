package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildVetTool(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gussetvet-analyzer")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build gussetvet-analyzer failed: %v\n%s", err, out)
	}
	return bin
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runGoVet(t *testing.T, dir, vettool string, extraArgs ...string) (string, error) {
	t.Helper()
	args := append([]string{"vet", "-vettool=" + vettool}, extraArgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestVetToolPassesOnRealInternalFFI(t *testing.T) {
	vettool := buildVetTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// Only run if libgusset.a is staged or go vet can analyze ./internal/ffi.
	out, err := runGoVet(t, repoRoot, vettool, "./internal/ffi")
	if err != nil {
		t.Fatalf("go vet -vettool on ./internal/ffi failed: %v\n%s", err, out)
	}
}

func TestVetToolReportsR1R4R5AndCgoFuncViolations(t *testing.T) {
	vettool := buildVetTool(t)

	t.Run("missing directives on //cgo:func fixture", func(t *testing.T) {
		mod := t.TempDir()
		writeFile(t, mod, "go.mod", "module example.com/cgofunc\n\ngo 1.27\n")
		writeFile(t, mod, "ffi/exports.txt", "my_init\nmy_unwrapped\n")
		writeFile(t, mod, "ffi/bindings.go", `package ffi

//cgo:func my_init
func myInit() {}
`)
		out, err := runGoVet(t, mod, vettool, "./ffi")
		if err == nil {
			t.Fatalf("expected go vet to fail on missing directives and R1 wrapper, got pass:\n%s", out)
		}
		for _, want := range []string{
			"missing '#cgo noescape my_init'",
			"missing '#cgo nocallback my_init'",
			"R1: export my_unwrapped has no Go wrapper",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in go vet output:\n%s", want, out)
			}
		}
	})

	t.Run("clean //cgo:func fixture passes", func(t *testing.T) {
		mod := t.TempDir()
		writeFile(t, mod, "go.mod", "module example.com/cgofuncclean\n\ngo 1.27\n")
		writeFile(t, mod, "ffi/exports.txt", "my_init\n")
		writeFile(t, mod, "ffi/bindings.go", `package ffi

//cgo:func my_init noescape nocallback
func myInit() {}
`)
		out, err := runGoVet(t, mod, vettool, "./ffi")
		if err != nil {
			t.Fatalf("clean //cgo:func fixture failed: %v\n%s", err, out)
		}
	})

	t.Run("cgo preamble R5 missing directive, R4 C.free, and R5 //export", func(t *testing.T) {
		mod := t.TempDir()
		writeFile(t, mod, "go.mod", "module example.com/cgobad\n\ngo 1.27\n")
		writeFile(t, mod, "ffi/exports.txt", "my_init\n")
		writeFile(t, mod, "ffi/ffi.go", `package ffi

/*
#include <stdlib.h>
#cgo nocallback my_init
static void my_init(void) {}
*/
import "C"
import "unsafe"

func Init(p unsafe.Pointer) {
	C.my_init()
	C.free(p)
}

//export goCallback
func goCallback() {}
`)
		out, err := runGoVet(t, mod, vettool, "./ffi")
		if err == nil {
			t.Fatalf("expected go vet to fail on R4/R5 violations, got pass:\n%s", out)
		}
		for _, want := range []string{
			"missing '#cgo noescape my_init'",
			"R4: C.free on Rust-owned memory",
			"R5: //export makes Go callable from C",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in go vet output:\n%s", want, out)
			}
		}
	})

	t.Run("external -exports flag via go vet", func(t *testing.T) {
		mod := t.TempDir()
		writeFile(t, mod, "go.mod", "module example.com/extflag\n\ngo 1.27\n")
		writeFile(t, mod, "exports.txt", "my_init\n")
		writeFile(t, mod, "ffi/bindings.go", `package ffi

//cgo:func my_init
func myInit() {}
`)
		exportsPath := filepath.Join(mod, "exports.txt")
		out, err := runGoVet(t, mod, vettool, "-exports="+exportsPath, "./ffi")
		if err == nil {
			t.Fatalf("expected go vet with -exports to fail, got pass:\n%s", out)
		}
		if !strings.Contains(out, "missing '#cgo noescape my_init'") {
			t.Errorf("expected missing noescape diagnostic, got:\n%s", out)
		}
	})
}
