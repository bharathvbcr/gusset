package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func buildGateBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gusset-gate")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gusset-gate: %v\n%s", err, out)
	}
	return bin
}

// Verify flag-aware argument parsing defeats `-D -V`, `-- -evil.go`, and `-o foo.go`.
func TestParseToolArgsHardening(t *testing.T) {
	t.Run("D -V is not a version query", func(t *testing.T) {
		p := parseToolArgs("compile", []string{"-D", "-V", "-o", "out.a", "main.go"})
		if p.isVersionQuery {
			t.Fatalf("parseToolArgs misclassified `-D -V` as a version query")
		}
		if len(p.goFiles) != 1 || p.goFiles[0] != "main.go" {
			t.Fatalf("goFiles = %v, want [main.go]", p.goFiles)
		}
	})

	t.Run("real -V=full is a version query", func(t *testing.T) {
		p := parseToolArgs("compile", []string{"-V=full"})
		if !p.isVersionQuery {
			t.Fatalf("parseToolArgs missed -V=full")
		}
	})

	t.Run("double dash followed by leading-hyphen file", func(t *testing.T) {
		p := parseToolArgs("compile", []string{"-o", "out.a", "--", "-evil.go"})
		if p.isVersionQuery {
			t.Fatalf("unexpected version query")
		}
		if len(p.goFiles) != 1 || p.goFiles[0] != "-evil.go" {
			t.Fatalf("goFiles = %v, want [-evil.go]", p.goFiles)
		}
	})

	t.Run("double dash followed by -V.go is not version query", func(t *testing.T) {
		p := parseToolArgs("compile", []string{"-o", "out.a", "--", "-V"})
		if p.isVersionQuery {
			t.Fatalf("`-- -V` must not be treated as version query")
		}
	})

	t.Run("flag value ending in .go is not an input file", func(t *testing.T) {
		p := parseToolArgs("compile", []string{"-o", "fake.go", "-I", "dir.go", "real.go"})
		if len(p.goFiles) != 1 || p.goFiles[0] != "real.go" {
			t.Fatalf("goFiles = %v, want [real.go]", p.goFiles)
		}
	})

	t.Run("cgo args with -- and cc flags", func(t *testing.T) {
		p := parseToolArgs("cgo", []string{"-objdir", "/tmp/w", "-importpath", "example.com/p", "--", "-I", "/tmp/w", "-g", "-O2", "ffi.go", "-evil.go"})
		if p.pkgPath != "example.com/p" || p.objDir != "/tmp/w" {
			t.Fatalf("unexpected parsed cgo metadata: %+v", p)
		}
		if len(p.goFiles) != 2 || p.goFiles[0] != "ffi.go" || p.goFiles[1] != "-evil.go" {
			t.Fatalf("cgo goFiles = %v, want [ffi.go -evil.go]", p.goFiles)
		}
	})

	t.Run("cgo dynimport mode", func(t *testing.T) {
		p := parseToolArgs("cgo", []string{"-dynpackage", "cgo", "-dynimport", "/tmp/w/_cgo_.o", "-dynout", "/tmp/w/_cgo_import.go"})
		if !p.isDynImport {
			t.Fatalf("expected isDynImport=true")
		}
	})
}

// Verify strict GOROOT + EvalSymlinks stdlib verification never trusts forged //line
// directives or symlinks pointing into GOROOT.
func TestIsStandardLibraryRejectsForgedLineAndSymlinks(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}

	// Forged -std + forged //line pointing into GOROOT.
	tmp := t.TempDir()
	forged := writeFixture(t, tmp, "evil.cgo1.go", "//line "+filepath.Join(goroot, "src", "runtime", "cgo", "cgo.go")+":1\npackage net\n")
	p := parseToolArgs("compile", []string{"-std", "-p", "net", "-o", filepath.Join(tmp, "_pkg_.a"), forged})
	if isStandardLibrary("compile", p, goroot) {
		t.Fatalf("isStandardLibrary trusted forged //line with -std")
	}

	// Symlink in user directory pointing to a genuine GOROOT file.
	realStdFile := filepath.Join(goroot, "src", "fmt", "print.go")
	if _, err := os.Stat(realStdFile); err == nil {
		sym := filepath.Join(tmp, "print.go")
		if err := os.Symlink(realStdFile, sym); err == nil {
			pSym := parseToolArgs("compile", []string{"-std", "-p", "fmt", sym})
			if isStandardLibrary("compile", pSym, goroot) {
				t.Fatalf("isStandardLibrary accepted user symlink pointing into GOROOT")
			}
		}

		// Genuine GOROOT file with -std must be accepted.
		pReal := parseToolArgs("compile", []string{"-std", "-p", "fmt", realStdFile})
		if !isStandardLibrary("compile", pReal, goroot) {
			t.Fatalf("isStandardLibrary rejected genuine GOROOT file %s", realStdFile)
		}
	}
}

// Direct evasion tests: `-D -V` and `-- -evil.go` must still be blocked by gusset-gate.
func TestGateBlocksDirectEvasionInvocations(t *testing.T) {
	gate := buildGateBinary(t)
	tmp := t.TempDir()
	writeFixture(t, tmp, "go.mod", "module example.com/evade\n\ngo 1.27\n")
	evil := writeFixture(t, tmp, "-evil.go", `package evade
/*
#include <stdlib.h>
static void boom(void *p) { free(p); }
*/
import "C"
func Boom() { C.boom(nil) }
`)

	// Fake underlying tool that would exit 0 if gusset-gate failed open.
	fakeTool := writeFixture(t, tmp, "compile", "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(fakeTool, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("D -V evasion", func(t *testing.T) {
		cmd := exec.Command(gate, fakeTool, "-D", "-V", "-o", filepath.Join(tmp, "out.a"), "--", evil)
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("gusset-gate bypassed via -D -V:\n%s", out)
		}
		if !strings.Contains(string(out), "R4") {
			t.Fatalf("expected R4 diagnostic, got:\n%s", out)
		}
	})

	t.Run("double dash -evil.go evasion", func(t *testing.T) {
		cmd := exec.Command(gate, fakeTool, "-o", filepath.Join(tmp, "out.a"), "--", "-evil.go")
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("gusset-gate bypassed via -- -evil.go:\n%s", out)
		}
		if !strings.Contains(string(out), "R4") {
			t.Fatalf("expected R4 diagnostic, got:\n%s", out)
		}
	})
}

// End-to-end integration tests running `go build -toolexec=<gate> -a ./...` and
// `go test -toolexec=<gate> -a ./...` against clean and violating modules.
func TestGateEndToEndGoBuildAndGoTest(t *testing.T) {
	gate := buildGateBinary(t)

	// 1. Clean module with #include <stdlib.h>, valid #cgo noescape/nocallback,
	//    and clean sibling .c/.h files must build and test cleanly.
	t.Run("clean cgo module builds and tests with -a", func(t *testing.T) {
		mod := t.TempDir()
		writeFixture(t, mod, "go.mod", "module example.com/cleanmod\n\ngo 1.27\n")
		writeFixture(t, mod, "internal/ffi/exports.txt", "my_noop\n")
		writeFixture(t, mod, "internal/ffi/helper.h", `#include <stdlib.h>
int my_noop(void);
`)
		writeFixture(t, mod, "internal/ffi/helper.c", `#include "helper.h"
int my_noop(void) { return 42; }
`)
		writeFixture(t, mod, "internal/ffi/ffi.go", `package ffi
/*
#cgo noescape my_noop
#cgo nocallback my_noop
#include <stdlib.h>
#include "helper.h"
*/
import "C"
func Noop() int { return int(C.my_noop()) }
`)
		writeFixture(t, mod, "internal/ffi/ffi_test.go", `package ffi
import "testing"
func TestNoop(t *testing.T) {
	if got := Noop(); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`)
		cmd := exec.Command("go", "build", "-toolexec="+gate, "-a", "./...")
		cmd.Dir = mod
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clean go build failed: %v\n%s", err, out)
		}

		cmdTest := exec.Command("go", "test", "-toolexec="+gate, "-a", "-count=1", "./...")
		cmdTest.Dir = mod
		if out, err := cmdTest.CombinedOutput(); err != nil {
			t.Fatalf("clean go test failed: %v\n%s", err, out)
		}
	})

	// 2. GOFLAGS=-toolexec=<gate> and space-separated GOFLAGS="-toolexec <gate>"
	//    must not loop recursively or break packages.Load.
	t.Run("GOFLAGS toolexec equals and space-separated do not loop", func(t *testing.T) {
		mod := t.TempDir()
		writeFixture(t, mod, "go.mod", "module example.com/goflagsmod\n\ngo 1.27\n")
		mainGo := writeFixture(t, mod, "main.go", `package main
func main() {}
`)
		// Equals form via go build.
		cmd := exec.Command("go", "build", "-a", "./...")
		cmd.Dir = mod
		cmd.Env = append(os.Environ(), "GOFLAGS=-toolexec="+gate)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("GOFLAGS=-toolexec=... failed: %v\n%s", err, out)
		}

		// Space-separated form passed directly to gusset-gate: if CleanEnv()
		// failed to strip the value after `-toolexec`, packages.Load would fail
		// with `go: parsing $GOFLAGS: non-flag`.
		fakeTool := writeFixture(t, mod, "compile", "#!/bin/sh\nexit 0\n")
		if err := os.Chmod(fakeTool, 0o755); err != nil {
			t.Fatal(err)
		}
		cmdSpace := exec.Command(gate, fakeTool, "-o", filepath.Join(mod, "out.a"), mainGo)
		cmdSpace.Dir = mod
		cmdSpace.Env = append(os.Environ(), "GOFLAGS=-toolexec "+gate)
		if out, err := cmdSpace.CombinedOutput(); err != nil {
			t.Fatalf("space-separated GOFLAGS failed inside gusset-gate: %v\n%s", err, out)
		}
	})

	// 3. Violation fixtures must all block object emission!
	violationCases := []struct {
		name    string
		files   map[string]string
		extraGo []string
		wantErr string
	}{
		{
			name: "macro-expanded free",
			files: map[string]string{
				"go.mod": "module example.com/v1\n\ngo 1.27\n",
				"main.go": `package main
/*
#include <stdlib.h>
#define HIDE_FREE(x) free(x)
static void drop(void *p) { HIDE_FREE(p); }
*/
import "C"
func main() { C.drop(nil) }
`,
			},
			wantErr: "R4",
		},
		{
			name: "C function-pointer alias",
			files: map[string]string{
				"go.mod": "module example.com/v2\n\ngo 1.27\n",
				"main.go": `package main
/*
#include <stdlib.h>
static void drop(void *p) { void (*fp)(void*) = free; fp(p); }
*/
import "C"
func main() { C.drop(nil) }
`,
			},
			wantErr: "R4",
		},
		{
			name: "multi-line free and realloc",
			files: map[string]string{
				"go.mod": "module example.com/v3\n\ngo 1.27\n",
				"main.go": `package main
/*
#include <stdlib.h>
static void* shrink(void *p) { return realloc
(p, 0); }
*/
import "C"
func main() { C.shrink(nil) }
`,
			},
			wantErr: "R4",
		},
		{
			name: "sibling .c file free",
			files: map[string]string{
				"go.mod": "module example.com/v4\n\ngo 1.27\n",
				"helper.c": `#include <stdlib.h>
void drop_c(void *p) { free(p); }
`,
				"main.go": `package main
/*
void drop_c(void *p);
*/
import "C"
func main() { C.drop_c(nil) }
`,
			},
			wantErr: "R4",
		},
		{
			name: "sibling .h file free",
			files: map[string]string{
				"go.mod": "module example.com/v5\n\ngo 1.27\n",
				"helper.h": `#include <stdlib.h>
static inline void drop_h(void *p) { free(p); }
`,
				"main.go": `package main
/*
#include "helper.h"
*/
import "C"
func main() { C.drop_h(nil) }
`,
			},
			wantErr: "R4",
		},
		{
			name: "grouped import C with GenDecl directives (R5)",
			files: map[string]string{
				"go.mod":                   "module example.com/v6\n\ngo 1.27\n",
				"internal/ffi/exports.txt": "my_fn\n",
				"internal/ffi/ffi.go": `package ffi
/*
#cgo noescape my_fn
#cgo nocallback my_fn
static void my_fn(void) {}
*/
import (
	"unsafe"
	"C"
)
var _ unsafe.Pointer
func Call() { C.my_fn() }
`,
			},
			wantErr: "R5",
		},
		{
			name: "cross-package R5 violation",
			files: map[string]string{
				"go.mod":                   "module example.com/v7\n\ngo 1.27\n",
				"internal/ffi/exports.txt": "my_fn\n",
				"internal/ffi/ffi.go": `package ffi
/*
#cgo noescape my_fn
#cgo nocallback my_fn
static void my_fn(void) {}
*/
import "C"
func Call() { C.my_fn() }
`,
				"other/other.go": `package other
/*
static void my_fn(void) {}
*/
import "C"
func Sneaky() { C.my_fn() }
`,
			},
			wantErr: "#cgo noescape my_fn",
		},
		{
			name: "gcflags=-std with forged //line evasion",
			files: map[string]string{
				"go.mod": "module example.com/v8\n\ngo 1.27\n",
				"main.go": "//line " + filepath.Join(runtime.GOROOT(), "src", "runtime", "cgo", "cgo.go") + ":1\n" + `package main
/*
#include <stdlib.h>
static void drop(void *p) { free(p); }
*/
import "C"
func main() { C.drop(nil) }
`,
			},
			extraGo: []string{"-gcflags=-std"},
			wantErr: "R4",
		},
	}

	for _, tc := range violationCases {
		t.Run(tc.name, func(t *testing.T) {
			mod := t.TempDir()
			for rel, content := range tc.files {
				writeFixture(t, mod, rel, content)
			}
			args := append([]string{"build", "-toolexec=" + gate, "-a"}, tc.extraGo...)
			args = append(args, "./...")
			cmd := exec.Command("go", args...)
			cmd.Dir = mod
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected build to be blocked by gusset-gate, but it succeeded:\n%s", out)
			}
			if !strings.Contains(string(out), tc.wantErr) {
				t.Errorf("output missing %q:\n%s", tc.wantErr, out)
			}
		})
	}
}
