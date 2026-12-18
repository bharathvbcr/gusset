package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

func buildLTOArchive(t *testing.T, outPath, cSource string) {
	t.Helper()
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Fatalf("cc not found on PATH: %v", err)
	}
	ar, err := exec.LookPath("ar")
	if err != nil {
		t.Fatalf("ar not found on PATH: %v", err)
	}
	asm := `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`
	if runtime.GOOS == "darwin" {
		asm = `.section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n`
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "unit.c")
	full := cSource + "\n__asm__(\"" + asm + "\");\n"
	if err := os.WriteFile(src, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}
	obj := filepath.Join(dir, "unit.o")
	if out, err := exec.Command(cc, "-c", "-o", obj, src).CombinedOutput(); err != nil {
		t.Fatalf("cc -c: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(outPath)
	if out, err := exec.Command(ar, "rcs", outPath, obj).CombinedOutput(); err != nil {
		t.Fatalf("ar rcs: %v\n%s", err, out)
	}
	if found, err := ltostrip.Scan(outPath); err != nil || len(found) == 0 {
		t.Fatalf("setup: %s should carry an LTO section: findings=%v err=%v", outPath, found, err)
	}
}

func TestStage_StripsArchiveCleansDirAndWritesHash(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "cargo", "libgusset.a")
	outDir := filepath.Join(root, "stage")
	pkgDir := filepath.Join(root, "internal", "engine")

	buildLTOArchive(t, in, "int engine_sym(void) { return 7; }")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant a stray archive in outDir that must be removed.
	stray := filepath.Join(outDir, "libstale.a")
	if err := os.WriteFile(stray, []byte("stale archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "engine.go"), []byte("package myengine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"-in", in, "-out", outDir, "-pkg", pkgDir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runCLI exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}

	// Only libgusset.a should exist among .a files in outDir.
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var archives []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".a") {
			archives = append(archives, e.Name())
		}
	}
	if len(archives) != 1 || archives[0] != "libgusset.a" {
		t.Fatalf("archives in staging dir = %v, want [libgusset.a]", archives)
	}

	staged := filepath.Join(outDir, "libgusset.a")
	if found, err := ltostrip.Scan(staged); err != nil || len(found) != 0 {
		t.Fatalf("staged archive still carries LTO sections: %v (err=%v)", found, err)
	}

	data, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := fmt.Sprintf("%x", sha256.Sum256(data))
	hashPath := filepath.Join(pkgDir, defaultHashFile)
	got, err := os.ReadFile(hashPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte("package myengine")) {
		t.Errorf("hash file has wrong package clause:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`const gussetArchiveHash = "`+wantHash+`"`)) {
		t.Errorf("hash file missing expected sha256 %s:\n%s", wantHash, got)
	}
	if formatted, err := format.Source(got); err != nil || !bytes.Equal(formatted, got) {
		t.Errorf("hash file is not gofmt-clean (err=%v):\n%s", err, got)
	}

	// Re-running with the same archive should succeed and leave the hash file untouched.
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"-out", outDir, "-pkg", pkgDir, in}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("second runCLI exit %d, want 0\nstderr: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "updated") {
		t.Errorf("expected no rewrite on identical archive, got stdout:\n%s", stdout.String())
	}
}

func TestStage_FailClosedRemovesStaleArchiveAndKeepsHash(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "cargo", "libgusset.a")
	outDir := filepath.Join(root, "stage")
	pkgDir := filepath.Join(root, "internal", "engine")

	buildLTOArchive(t, in, "int engine_sym(void) { return 7; }")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(outDir, "libgusset.a")
	if err := os.WriteFile(staged, []byte("stale previous archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	priorHash := []byte("package engine\n\nconst gussetArchiveHash = \"old\"\n")
	hashPath := filepath.Join(pkgDir, defaultHashFile)
	if err := os.WriteFile(hashPath, priorHash, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OBJCOPY", filepath.Join(root, "no-such-objcopy"))
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"-in", in, "-out", outDir, "-pkg", pkgDir}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected failure with nonexistent OBJCOPY, got exit 0")
	}
	if _, err := os.Stat(staged); err == nil {
		t.Errorf("failed stage left stale %s behind", staged)
	}
	gotHash, err := os.ReadFile(hashPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotHash, priorHash) {
		t.Errorf("failed stage modified %s", hashPath)
	}
}

func TestStage_RejectsSameInputAndOutputDir(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "libgusset.a")
	buildLTOArchive(t, in, "int x(void) { return 1; }")

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"-in", in, "-out", root}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("expected failure when -out equals input archive directory")
	}
	if _, err := os.Stat(in); err != nil {
		t.Errorf("input archive was removed on refusal: %v", err)
	}
}

func TestStage_UsageErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cases := [][]string{
		{},
		{"-in", "a.a"},
		{"-out", "dir"},
		{"-in", "a.a", "-out", "dir", "b.a"},
		{"-out", "dir", "a.a", "b.a"},
	}
	for _, args := range cases {
		stdout.Reset()
		stderr.Reset()
		if code := runCLI(args, &stdout, &stderr); code != 2 {
			t.Errorf("args %v: got exit %d, want 2", args, code)
		}
	}
}

// TestStage_CacheInvalidationOnArchiveChange verifies Acceptance Criterion 2:
// modifying a constant return byte in the static archive, re-running
// gussetstage, and running `go test ./...` without -a or -count=1 observes the
// new byte on the very first run.
func TestStage_CacheInvalidationOnArchiveChange(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	root := t.TempDir()
	gocache := filepath.Join(root, "gocache")
	modDir := filepath.Join(root, "app")
	stageDir := filepath.Join(modDir, "native", "gusset")
	pkgDir := filepath.Join(modDir, "engine")
	rawArchive := filepath.Join(root, "raw", "libgusset.a")

	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/cachetest\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engineGo := `package engine

/*
#cgo LDFLAGS: -L${SRCDIR}/../native/gusset -lgusset
int gusset_probe_byte(void);
*/
import "C"

func ProbeByte() int { return int(C.gusset_probe_byte()) }
`
	if err := os.WriteFile(filepath.Join(pkgDir, "engine.go"), []byte(engineGo), 0o644); err != nil {
		t.Fatal(err)
	}
	engineTestGo := `package engine

import (
	"os"
	"strconv"
	"testing"
)

func TestProbeByte(t *testing.T) {
	want, err := strconv.Atoi(os.Getenv("WANT_BYTE"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ProbeByte(); got != want {
		t.Fatalf("ProbeByte() = %d, want %d", got, want)
	}
}
`
	if err := os.WriteFile(filepath.Join(pkgDir, "engine_test.go"), []byte(engineTestGo), 0o644); err != nil {
		t.Fatal(err)
	}

	runGoTest := func(want int) {
		t.Helper()
		cmd := exec.Command("go", "test", "./...")
		cmd.Dir = modDir
		cmd.Env = append(os.Environ(),
			"GOCACHE="+gocache,
			"GOWORK=off",
			"GOTOOLCHAIN=local",
			fmt.Sprintf("WANT_BYTE=%d", want),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go test ./... (want %d): %v\n%s", want, err, out)
		}
	}

	// Build v1 (returns 41), stage, and test.
	buildLTOArchive(t, rawArchive, "int gusset_probe_byte(void) { return 41; }")
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"-in", rawArchive, "-out", stageDir, "-pkg", pkgDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("stage v1 failed: %s", stderr.String())
	}
	runGoTest(41)

	// Rebuild archive with new return byte (99), re-stage, and run `go test ./...`
	// with the SAME GOCACHE and without -a or -count=1.
	buildLTOArchive(t, rawArchive, "int gusset_probe_byte(void) { return 99; }")
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"-in", rawArchive, "-out", stageDir, "-pkg", pkgDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("stage v2 failed: %s", stderr.String())
	}
	runGoTest(99)
}
