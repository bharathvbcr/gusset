package ci_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestCrateLicenseFilesMatchRoot verifies that crates/gusset carries byte-identical
// copies of the workspace root LICENSE, LICENSE-APACHE, LICENSE-MIT, and NOTICE
// files so `cargo package -p gusset` ships them without drifting from the root.
func TestCrateLicenseFilesMatchRoot(t *testing.T) {
	files := []string{
		"LICENSE",
		"LICENSE-APACHE",
		"LICENSE-MIT",
		"NOTICE",
	}
	rootDir := filepath.Join("..", "..")
	crateDir := filepath.Join(rootDir, "crates", "gusset")

	for _, name := range files {
		rootPath := filepath.Join(rootDir, name)
		cratePath := filepath.Join(crateDir, name)

		rootBytes, err := os.ReadFile(rootPath)
		if err != nil {
			t.Fatalf("read root %s: %v", name, err)
		}
		crateBytes, err := os.ReadFile(cratePath)
		if err != nil {
			t.Fatalf("read crate %s: %v", name, err)
		}
		if !bytes.Equal(rootBytes, crateBytes) {
			t.Errorf("%s differs from %s; copy the root file into crates/gusset/", cratePath, rootPath)
		}
	}
}
