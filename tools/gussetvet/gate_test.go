package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseCompileArgs(t *testing.T) {
	t.Run("flag value -V is not a version query", func(t *testing.T) {
		inv, err := parseCompileArgs([]string{"-D", "-V", "-o", "foo.go", "-p", "example.com/p", "real.go"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if inv.version {
			t.Fatal("-D -V must not be treated as a version query")
		}
		if inv.outFile != "foo.go" {
			t.Fatalf("outFile = %q, want foo.go", inv.outFile)
		}
		if len(inv.goFiles) != 1 || inv.goFiles[0] != "real.go" {
			t.Fatalf("goFiles = %v, want [real.go] (-o foo.go must not be a source file)", inv.goFiles)
		}
	})

	t.Run("dash-prefixed source file after -- is preserved", func(t *testing.T) {
		inv, err := parseCompileArgs([]string{"-o", "out.a", "-p", "example.com/p", "--", "-evil.go"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(inv.goFiles) != 1 || inv.goFiles[0] != "-evil.go" {
			t.Fatalf("goFiles = %v, want [-evil.go]", inv.goFiles)
		}
	})

	t.Run("real -V and -V=full are version queries", func(t *testing.T) {
		for _, args := range [][]string{{"-V"}, {"-V=full"}, {"--V=full"}} {
			inv, err := parseCompileArgs(args)
			if err != nil {
				t.Fatalf("%v: unexpected error: %v", args, err)
			}
			if !inv.version {
				t.Fatalf("%v: expected version=true", args)
			}
		}
	})

	t.Run("malformed flags fail closed", func(t *testing.T) {
		for _, args := range [][]string{
			{"-o"},
			{"-D"},
			{"-unknownflag", "a.go"},
		} {
			if _, err := parseCompileArgs(args); err == nil {
				t.Errorf("%v: expected error, got nil", args)
			}
		}
	})
}

func TestParseCgoArgs(t *testing.T) {
	inv, err := parseCgoArgs([]string{
		"-objdir", "/tmp/work/b001/",
		"-importpath", "example.com/p",
		"--",
		"-I", "/tmp/work/b001/",
		"-D", "-V",
		"-O2",
		"./a.go",
		"./b.go",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inv.version {
		t.Fatal("-D -V after -- must not be treated as version query")
	}
	if inv.importpath != "example.com/p" || inv.objdir != "/tmp/work/b001/" {
		t.Fatalf("unexpected parsed fields: %+v", inv)
	}
	if len(inv.goFiles) != 2 || inv.goFiles[0] != "./a.go" || inv.goFiles[1] != "./b.go" {
		t.Fatalf("goFiles = %v, want [./a.go ./b.go]", inv.goFiles)
	}

	dyn, err := parseCgoArgs([]string{"-dynpackage", "p", "-dynimport", "/tmp/_cgo_.o", "-dynout", "/tmp/_cgo_import.go"})
	if err != nil {
		t.Fatalf("dynimport error: %v", err)
	}
	if dyn.dynimport != "/tmp/_cgo_.o" {
		t.Fatalf("dynimport = %q, want /tmp/_cgo_.o", dyn.dynimport)
	}

	dash, err := parseCgoArgs([]string{"-objdir", "/tmp/w", "--", "-O2", "--", "-evil.go"})
	if err != nil {
		t.Fatalf("dash-prefixed cgo file error: %v", err)
	}
	if len(dash.goFiles) != 1 || dash.goFiles[0] != "-evil.go" {
		t.Fatalf("goFiles = %v, want [-evil.go]", dash.goFiles)
	}
}

func TestSanitizeGOFLAGS(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "equals form",
			in:   "-toolexec=/bin/gussetvet -tags=foo",
			want: "-tags=foo",
		},
		{
			name: "space separated",
			in:   "-toolexec /bin/gussetvet -v",
			want: "-v",
		},
		{
			name: "double-quoted space separated with args",
			in:   `-toolexec "/path/to/gussetvet -gate" -tags=gusset_pkgconfig -v`,
			want: "-tags=gusset_pkgconfig -v",
		},
		{
			name: "single-quoted space separated with spaces in path",
			in:   `-race -toolexec '/tmp/my dir/gussetvet -gate' -mod=readonly`,
			want: "-race -mod=readonly",
		},
		{
			name: "double-dash variants",
			in:   `--toolexec=/bin/a --toolexec "/bin/b -gate" -a`,
			want: "-a",
		},
		{
			name: "only toolexec becomes empty",
			in:   `-toolexec "gussetvet -gate"`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeGOFLAGS(tc.in); got != tc.want {
				t.Errorf("sanitizeGOFLAGS(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestStrictStdlibDetectionBlocksBypasses(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	fmtPrint := filepath.Join(goroot, "src", "fmt", "print.go")
	if _, err := os.Stat(fmtPrint); err != nil {
		t.Skipf("expected stdlib file %s missing: %v", fmtPrint, err)
	}

	// Genuine stdlib compile with -std passes.
	if !isStdlibCompile(compileInvocation{std: true, pkgPath: "fmt", goFiles: []string{fmtPrint}}) {
		t.Fatal("genuine stdlib compile with -std must be recognized as stdlib")
	}
	// Missing -std is never stdlib.
	if isStdlibCompile(compileInvocation{std: false, pkgPath: "fmt", goFiles: []string{fmtPrint}}) {
		t.Fatal("compile without -std must not be recognized as stdlib")
	}

	// Forged //line directive in a user file with -std and -p net must be rejected.
	tmp := t.TempDir()
	forged := filepath.Join(tmp, "evil.go")
	write(t, tmp, "evil.go", "//line "+filepath.Join(goroot, "src", "net", "cgo_unix.go")+":1\npackage net\n")
	if isStdlibCompile(compileInvocation{
		std:     true,
		pkgPath: "net",
		outFile: filepath.Join(tmp, "_pkg_.a"),
		goFiles: []string{forged},
	}) {
		t.Fatal("forged //line in user file must not be treated as stdlib")
	}

	// Forged .cgo1.go containing import "C" or a user //line must be rejected.
	forgedCgo1 := filepath.Join(tmp, "cgo.cgo1.go")
	write(t, tmp, "cgo.cgo1.go", "// Code generated by cmd/cgo; DO NOT EDIT.\n//line "+filepath.Join(goroot, "src", "runtime", "cgo", "cgo.go")+":1:1\npackage cgo\nimport \"C\"\n")
	if isStdlibCompile(compileInvocation{
		std:     true,
		pkgPath: "runtime/cgo",
		outFile: filepath.Join(tmp, "_pkg_.a"),
		goFiles: []string{forgedCgo1},
	}) {
		t.Fatal("forged .cgo1.go importing C must not be treated as stdlib")
	}

	// Symlink in user directory pointing into GOROOT must be rejected.
	linkPath := filepath.Join(tmp, "print.go")
	if err := os.Symlink(fmtPrint, linkPath); err == nil {
		if isStdlibCompile(compileInvocation{std: true, pkgPath: "fmt", goFiles: []string{linkPath}}) {
			t.Fatal("symlink from user dir into GOROOT must not be treated as stdlib")
		}
	}
}

func buildGussetvetBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gussetvet")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build gussetvet: %v\n%s", err, out)
	}
	return bin
}

func writeGateFixture(t *testing.T, extraFiles map[string]string) string {
	t.Helper()
	mod := t.TempDir()
	base := map[string]string{
		"go.mod":                   "module example.com/gatefixture\n\ngo 1.27\n",
		"internal/ffi/exports.txt": "demo_fn\n",
		"internal/ffi/ffi.go": `package ffi

/*
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { return 42; }
*/
import "C"

func Demo() int { return int(C.demo_fn()) }
`,
		"main.go": `package main

import (
	"fmt"
	"example.com/gatefixture/internal/ffi"
)

func main() { fmt.Println(ffi.Demo()) }
`,
		"main_test.go": `package main

import (
	"testing"
	"example.com/gatefixture/internal/ffi"
)

func TestDemo(t *testing.T) {
	if ffi.Demo() != 42 {
		t.Fatalf("got %d, want 42", ffi.Demo())
	}
}
`,
	}
	for k, v := range extraFiles {
		base[k] = v
	}
	for rel, content := range base {
		p := filepath.Join(mod, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return mod
}

func runGatedCmd(t *testing.T, modDir, bin string, goArgs ...string) (string, error) {
	t.Helper()
	args := append([]string{}, goArgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = modDir
	cmd.Env = append(cleanEnv(os.Environ()), "CGO_ENABLED=1", "GOWORK=off", "GOCACHE="+t.TempDir())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestGateEndToEndCleanAndViolations(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	bin := buildGussetvetBin(t)
	toolexec := "-toolexec=" + bin + " -gate"

	t.Run("clean build and test pass", func(t *testing.T) {
		mod := writeGateFixture(t, nil)
		outBin := filepath.Join(t.TempDir(), "app")
		if out, err := runGatedCmd(t, mod, bin, "build", toolexec, "-a", "-o", outBin, "."); err != nil {
			t.Fatalf("clean gated build failed: %v\n%s", err, out)
		}
		if out, err := runGatedCmd(t, mod, bin, "test", toolexec, "-a", "./..."); err != nil {
			t.Fatalf("clean gated test failed: %v\n%s", err, out)
		}
	})

	violationCases := []struct {
		name    string
		files   map[string]string
		wantSub string
		gcflags string
	}{
		{
			name: "R4 preamble function-pointer alias",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#include <stdlib.h>
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { void (*fp)(void*) = free; fp(NULL); return 1; }
*/
import "C"
func Demo() int { return int(C.demo_fn()) }
`,
			},
			wantSub: "R4: free",
		},
		{
			name: "R4 preamble parenthesized free",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#include <stdlib.h>
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { (free)(NULL); return 1; }
*/
import "C"
func Demo() int { return int(C.demo_fn()) }
`,
			},
			wantSub: "R4: free",
		},
		{
			name: "R4 preamble multiline free",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#include <stdlib.h>
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) {
	free
	(NULL);
	return 1;
}
*/
import "C"
func Demo() int { return int(C.demo_fn()) }
`,
			},
			wantSub: "R4: free",
		},
		{
			name: "R4 preamble realloc",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#include <stdlib.h>
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { (void)realloc(NULL, 0); return 1; }
*/
import "C"
func Demo() int { return int(C.demo_fn()) }
`,
			},
			wantSub: "R4: realloc",
		},
		{
			name: "R4 sibling C file",
			files: map[string]string{
				"internal/ffi/helper.c": "#include <stdlib.h>\nvoid drop_it(void *p) { free(p); }\n",
			},
			wantSub: "R4: free",
		},
		{
			name: "R4 sibling header file",
			files: map[string]string{
				"internal/ffi/helper.h": "#include <stdlib.h>\nstatic inline void drop_h(void *p) { free(p); }\n",
			},
			wantSub: "R4: free",
		},
		{
			name: "R5 grouped import drops directives",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { return 42; }
*/
import (
	"unsafe"
	"C"
)
var _ unsafe.Pointer
func Demo() int { return int(C.demo_fn()) }
`,
			},
			wantSub: "missing '#cgo noescape demo_fn'",
		},
		{
			name: "R5 cross-package unannotated export",
			files: map[string]string{
				"other/other.go": `package other
/*
static int demo_fn(void) { return 1; }
*/
import "C"
func Call() int { return int(C.demo_fn()) }
`,
				"main.go": `package main
import (
	"fmt"
	"example.com/gatefixture/internal/ffi"
	"example.com/gatefixture/other"
)
func main() { fmt.Println(ffi.Demo() + other.Call()) }
`,
			},
			wantSub: "missing '#cgo noescape demo_fn'",
		},
		{
			name: "evasion -gcflags=-std with forged //line",
			files: map[string]string{
				"internal/ffi/ffi.go": "//line " + filepath.Join(runtime.GOROOT(), "src", "net", "cgo_unix.go") + ":1\npackage ffi\n/*\n#include <stdlib.h>\n#cgo noescape demo_fn\n#cgo nocallback demo_fn\nstatic int demo_fn(void) { free(NULL); return 1; }\n*/\nimport \"C\"\nfunc Demo() int { return int(C.demo_fn()) }\n",
			},
			gcflags: "all=-std",
			wantSub: "R4: free",
		},
		{
			name: "evasion -gcflags=-D -V",
			files: map[string]string{
				"internal/ffi/ffi.go": `package ffi
/*
#include <stdlib.h>
#cgo noescape demo_fn
#cgo nocallback demo_fn
static int demo_fn(void) { free(NULL); return 1; }
*/
import "C"
func Demo() int { return int(C.demo_fn()) }
`,
			},
			gcflags: "-D -V",
			wantSub: "R4: free",
		},
	}

	for _, tc := range violationCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mod := writeGateFixture(t, tc.files)
			outBin := filepath.Join(t.TempDir(), "should_not_exist")
			args := []string{"build", toolexec, "-a", "-o", outBin}
			if tc.gcflags != "" {
				args = append(args, "-gcflags="+tc.gcflags)
			}
			args = append(args, ".")
			out, err := runGatedCmd(t, mod, bin, args...)
			if err == nil {
				t.Fatalf("expected gated build to fail, but it succeeded:\n%s", out)
			}
			if !strings.Contains(out, tc.wantSub) {
				t.Errorf("output missing %q:\n%s", tc.wantSub, out)
			}
			if _, statErr := os.Stat(outBin); statErr == nil {
				t.Fatalf("output binary %s was emitted despite gate failure", outBin)
			}
		})
	}
}

func TestGateDirectCompileDashPrefixedFile(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.com/dash\n\ngo 1.27\n")
	write(t, dir, "exports.txt", "demo_fn\n")
	write(t, dir, "-evil.go", "package dash\nimport \"C\"\nimport \"unsafe\"\nfunc f(p unsafe.Pointer) { C.free(p) }\n")
	outObj := filepath.Join(dir, "out.a")
	var stdout, stderr strings.Builder
	code := realMain([]string{
		"-gate", "compile",
		"-o", outObj,
		"-p", "example.com/dash",
		"--", filepath.Join(dir, "-evil.go"),
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for dash-prefixed evil file; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "R4: C.free") {
		t.Errorf("expected R4 violation for -evil.go, got:\n%s", stderr.String())
	}
	if _, err := os.Stat(outObj); err == nil {
		t.Fatalf("object file %s should not have been emitted", outObj)
	}
}

func TestGateFailsClosedOnMissingExportList(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.com/noexports\n\ngo 1.27\n")
	write(t, dir, "shim.go", "package noexports\nimport \"C\"\nfunc F() {}\n")
	outObj := filepath.Join(dir, "out.a")
	var stdout, stderr strings.Builder
	code := realMain([]string{
		"-gate", "compile",
		"-o", outObj,
		"-p", "example.com/noexports",
		filepath.Join(dir, "shim.go"),
	}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when exports.txt is missing; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "exports.txt") {
		t.Errorf("expected missing exports.txt diagnostic, got:\n%s", stderr.String())
	}
}
