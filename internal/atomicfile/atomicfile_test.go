package atomicfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, ".*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestWriteFile_SyncsPreservesModeAndReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	var syncCalls int
	origSync := syncFile
	t.Cleanup(func() { syncFile = origSync })
	syncFile = func(f *os.File) error {
		syncCalls++
		return origSync(f)
	}

	want := []byte("new-content")
	if err := WriteFile(target, want, 0o640); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if syncCalls != 1 {
		t.Errorf("syncCalls = %d, want 1", syncCalls)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("content = %q, want %q", got, want)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want %o", info.Mode().Perm(), 0o640)
	}
	assertNoTempFiles(t, dir)
}

func TestStage_MutationCallbackResyncsAndReappliesMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	var syncCalls int
	origSync := syncFile
	t.Cleanup(func() { syncFile = origSync })
	syncFile = func(f *os.File) error {
		syncCalls++
		return origSync(f)
	}

	s, err := Stage(target, 0o600)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	defer s.Close()
	if !strings.HasPrefix(filepath.Base(s.Name()), ".") {
		t.Errorf("staged temp file %q should be dot-prefixed", s.Name())
	}
	if _, err := s.ReadFrom(bytes.NewReader([]byte("initial"))); err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	err = s.Commit(func(tmp string) error {
		// Simulate an external tool replacing tmp with different content and mode.
		if err := os.WriteFile(tmp, []byte("mutated"), 0o644); err != nil {
			return err
		}
		return os.Chmod(tmp, 0o644)
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if syncCalls != 2 {
		t.Errorf("syncCalls = %d, want 2 (initial sync + post-mutation re-sync)", syncCalls)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "mutated" {
		t.Errorf("content = %q, want %q", got, "mutated")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want %o", info.Mode().Perm(), 0o600)
	}
	assertNoTempFiles(t, dir)
}

func TestStage_CallbackErrorCleansUpAndPreservesTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(target, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := Stage(target, 0o644)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	defer s.Close()
	if _, err := s.Write([]byte("replacement")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("mutation failed")
	err = s.Commit(func(tmp string) error {
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Commit err = %v, want %v", err, boom)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keep-me" {
		t.Errorf("target was modified on callback error: got %q", got)
	}
	assertNoTempFiles(t, dir)
}

func TestWriteFile_SyncErrorCleansUpAndPreservesTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "syncfail.txt")
	if err := os.WriteFile(target, []byte("intact"), 0o644); err != nil {
		t.Fatal(err)
	}

	origSync := syncFile
	t.Cleanup(func() { syncFile = origSync })
	syncErr := errors.New("simulated EIO on fsync")
	syncFile = func(*os.File) error {
		return syncErr
	}

	err := WriteFile(target, []byte("new"), 0o644)
	if !errors.Is(err, syncErr) {
		t.Fatalf("WriteFile err = %v, want %v", err, syncErr)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "intact" {
		t.Errorf("target was modified on sync error: got %q", got)
	}
	assertNoTempFiles(t, dir)
}

func TestStage_CloseWithoutCommitRemovesTempFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "aborted.txt")

	s, err := Stage(target, 0o644)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	tmpPath := s.Name()
	if _, err := s.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(tmpPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("temp file %s still exists after Close: err=%v", tmpPath, err)
	}
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("target %s should not exist after aborted Stage: err=%v", target, err)
	}
	// Closing again is a safe no-op, and committing after Close fails.
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := s.Commit(nil); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Commit after Close = %v, want fs.ErrClosed", err)
	}
}
