package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMakefilePrependsGoBinToPath verifies that Makefile resolves GOBIN (with
// GOPATH/bin as fallback) and prepends it to PATH so pinned Go tools shadow
// older system binaries.
func TestMakefilePrependsGoBinToPath(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Skip("no make on PATH")
	}

	probeMakefile := filepath.Join(t.TempDir(), "probe.mk")
	// Include the repo's Makefile and print the exported PATH.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	body := "include " + filepath.Join(repoRoot, "Makefile") + "\nprint-path:\n\t@printf '%s' \"$$PATH\"\n"
	if err := os.WriteFile(probeMakefile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// Case 1: explicit GOBIN is prepended before existing PATH.
	customGoBin := t.TempDir()
	cmd := exec.Command(makePath, "-f", probeMakefile, "print-path")
	cmd.Env = append(os.Environ(), "GOBIN="+customGoBin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make print-path (GOBIN): %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), customGoBin+":") {
		t.Errorf("expected PATH to start with GOBIN %q, got %q", customGoBin+":", string(out))
	}

	// Case 2: unset GOBIN falls back to GOPATH/bin and prepends it.
	customGoPath := t.TempDir()
	wantFallback := filepath.Join(customGoPath, "bin") + ":"
	cmd = exec.Command(makePath, "-f", probeMakefile, "print-path")
	cmd.Env = append(os.Environ(), "GOBIN=", "GOPATH="+customGoPath)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make print-path (GOPATH fallback): %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), wantFallback) {
		t.Errorf("expected PATH to start with GOPATH/bin %q, got %q", wantFallback, string(out))
	}
}

// TestMakefileInstallGussetPCIsAtomicAndChecksChmod verifies that `make install`
// writes gusset.pc via a temporary file inside $(DESTDIR)$(PKGCONFIGDIR), fails
// closed when awk or chmod fails, leaves no truncated gusset.pc, and cleans up
// the temp file.
func TestMakefileInstallGussetPCIsAtomicAndChecksChmod(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Skip("no make on PATH")
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	setupArchive := func(t *testing.T) string {
		t.Helper()
		arch := filepath.Join(t.TempDir(), "libgusset.a")
		if err := os.WriteFile(arch, []byte("fake archive"), 0o644); err != nil {
			t.Fatal(err)
		}
		return arch
	}

	makeFailStub := func(t *testing.T, name, script string) string {
		t.Helper()
		stubDir := t.TempDir()
		p := filepath.Join(stubDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return stubDir
	}

	t.Run("awk failure leaves existing gusset.pc untouched and removes temp file", func(t *testing.T) {
		prefix := t.TempDir()
		pcDir := filepath.Join(prefix, "lib", "pkgconfig")
		if err := os.MkdirAll(pcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		existing := "original gusset.pc\n"
		pcPath := filepath.Join(pcDir, "gusset.pc")
		if err := os.WriteFile(pcPath, []byte(existing), 0o644); err != nil {
			t.Fatal(err)
		}
		stubDir := makeFailStub(t, "awk", "echo partial-garbage; exit 1")
		cmd := exec.Command(makePath, "-C", repoRoot, "install",
			"PREFIX="+prefix,
			"ARCHIVE="+setupArchive(t),
			"TARGET_DIR="+t.TempDir(),
		)
		cmd.Env = append(os.Environ(), "PATH="+stubDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("make install succeeded when awk failed:\n%s", out)
		}
		got, err := os.ReadFile(pcPath)
		if err != nil {
			t.Fatalf("existing gusset.pc was removed: %v", err)
		}
		if string(got) != existing {
			t.Errorf("existing gusset.pc was overwritten/truncated on awk failure: got %q, want %q", string(got), existing)
		}
		entries, err := os.ReadDir(pcDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "gusset.pc" {
			t.Errorf("temp file left behind in %s: %v", pcDir, entries)
		}
	})

	t.Run("chmod failure fails make install and leaves no gusset.pc or temp file", func(t *testing.T) {
		prefix := t.TempDir()
		pcDir := filepath.Join(prefix, "lib", "pkgconfig")
		stubDir := makeFailStub(t, "chmod", "exit 1")
		cmd := exec.Command(makePath, "-C", repoRoot, "install",
			"PREFIX="+prefix,
			"ARCHIVE="+setupArchive(t),
			"TARGET_DIR="+t.TempDir(),
		)
		cmd.Env = append(os.Environ(), "PATH="+stubDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("make install succeeded when chmod failed:\n%s", out)
		}
		entries, err := os.ReadDir(pcDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("expected empty pkgconfig dir on chmod failure, found %v", entries)
		}
	})
}
