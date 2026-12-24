package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// ltoSource is C that defines sym and carries the LTO section a Rust staticlib's
// std members carry, as this host's objcopy names it.
func ltoSource(sym string) string {
	asm := `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`
	if runtime.GOOS == "darwin" {
		asm = `.section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n`
	}
	return "int " + sym + " = 1;\n__asm__(\"" + asm + "\");\n"
}

func TestStripLTOMain_FileMode(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	if found, err := ltostrip.Scan(in); err != nil || len(found) == 0 {
		t.Fatalf("setup: the input should carry an LTO section: %v, %v", found, err)
	}
	out := filepath.Join(dir, "out.a")
	if code := stripLTOMain(out, "", []string{in}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Errorf("the output still carries LTO sections: %v, %v", found, err)
	}
	if found, _ := ltostrip.Scan(in); len(found) == 0 {
		t.Error("the input was modified; -o must leave it alone")
	}
}

func TestStripLTOMain_TreeModeRewritesInPlace(t *testing.T) {
	need(t, "cc", "ar")
	root := t.TempDir()
	nested := filepath.Join(root, "build", "pkg", "out")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	a := archive(t, nested, ltoSource("sym_a"))
	if code := stripLTOMain("", root, nil); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(a); err != nil || len(found) != 0 {
		t.Errorf("the archive under the tree still carries LTO sections: %v, %v", found, err)
	}
}

// Anything that is not exactly one of the two modes is a usage error, never a
// silent no-op.
func TestStripLTOMain_UsageErrors(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		out, tree string
		args      []string
	}{
		"nothing":             {},
		"output but no input": {out: filepath.Join(dir, "o.a")},
		"tree and output":     {out: filepath.Join(dir, "o.a"), tree: dir},
		"tree and an input":   {tree: dir, args: []string{"in.a"}},
		"two inputs":          {out: filepath.Join(dir, "o.a"), args: []string{"a.a", "b.a"}},
	} {
		if code := stripLTOMain(c.out, c.tree, c.args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}

func TestCheckLTOMain(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_check"))
	if code := checkLTOMain([]string{in}); code != 1 {
		t.Fatalf("unstripped archive: exit %d, want 1", code)
	}
	out := filepath.Join(dir, "clean.a")
	if code := stripLTOMain(out, "", []string{in}); code != 0 {
		t.Fatalf("strip exit %d, want 0", code)
	}
	if code := checkLTOMain([]string{out}); code != 0 {
		t.Fatalf("stripped archive: exit %d, want 0", code)
	}
	if code := checkLTOMain(nil); code != 2 {
		t.Fatalf("no args: exit %d, want 2", code)
	}
}

func TestStageArchive_StripsCleansVerifiesAndHashes(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("stage_sym"))
	inBefore, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}

	stageDir := filepath.Join(dir, "staged")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(stageDir, "libstale.a")
	if err := os.WriteFile(stale, []byte("stale archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(stageDir, "libgusset.a")

	digest, err := stageArchive(context.Background(), in, out)
	if err != nil {
		t.Fatalf("stageArchive: %v", err)
	}
	if len(digest) != 64 {
		t.Fatalf("digest = %q (len %d), want 64 hex chars", digest, len(digest))
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale file in staging directory was not cleaned")
	}
	stagedBytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := fmt.Sprintf("%x", sha256.Sum256(stagedBytes))
	if digest != wantDigest {
		t.Errorf("digest = %s, want %s", digest, wantDigest)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Errorf("staged archive carries LTO sections: %v (err=%v)", found, err)
	}
	inAfter, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inBefore, inAfter) {
		t.Error("stageArchive mutated its input archive")
	}
}

func TestStageArchive_FailedStripLeavesNothingToLink(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("stage_fail_sym"))
	stageDir := filepath.Join(dir, "staged")
	out := filepath.Join(stageDir, "libgusset.a")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("previous build"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", filepath.Join(dir, "no-such-objcopy"))
	if _, err := stageArchive(context.Background(), in, out); err == nil || !strings.Contains(err.Error(), "no-such-objcopy") {
		t.Fatalf("stageArchive with missing objcopy: err = %v, want error naming no-such-objcopy", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("failed stageArchive left a stale archive in the staging directory")
	}
}

func TestStageMain_UsageAndSafetyErrors(t *testing.T) {
	dir := t.TempDir()
	if code := stageMain("", []string{"in.a"}, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("missing -o: exit %d, want 2", code)
	}
	if code := stageMain(filepath.Join(dir, "staged", "libgusset.a"), nil, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("missing input: exit %d, want 2", code)
	}
	if code := stageMain(filepath.Join(dir, "staged", "libgusset.a"), []string{"a.a", "b.a"}, io.Discard, io.Discard, func(io.Writer) {}); code != 2 {
		t.Errorf("two inputs: exit %d, want 2", code)
	}
	// Refusing to stage into the directory containing the input archive.
	in := filepath.Join(dir, "libin.a")
	if err := os.WriteFile(in, []byte("nonempty"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := stageArchive(context.Background(), in, filepath.Join(dir, "libout.a")); err == nil || !strings.Contains(err.Error(), "resides inside staging directory") {
		t.Errorf("staging into input dir: err = %v, want refusal", err)
	}
}

func TestStripLTOMain_DashPrefixedRelativeOutputDir(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	t.Chdir(dir)

	if err := os.MkdirAll("--inert-opt-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join("--inert-opt-dir", "out.a")
	if code := stripLTOMain(out, "", []string{filepath.Base(in)}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Fatalf("Scan(%q) = %v, %v; want clean", out, found, err)
	}
}
