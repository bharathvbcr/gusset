package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealLeavesZeroSideFilesOnFailure(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	// Archive with no matching ea_* exports fails verification inside seal().
	in := archive(t, mkdirAll(t, dir, "in"), `static int hidden(int x) { return x; } int (*keep)(int) = 0;`)
	outDir := mkdirAll(t, dir, "out")
	out := filepath.Join(outDir, "libengine.a")
	if err := seal(in, "ea_", out); err == nil {
		t.Fatal("expected seal to fail when archive exports nothing")
	}
	assertNoSideFiles(t, outDir)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("failed seal left output archive %s behind", out)
	}
}

func TestManifestSealsMultipleEnginesAndGeneratesCompilingGo(t *testing.T) {
	sealable(t)
	need(t, "go")

	root := t.TempDir()
	inA := archive(t, mkdirAll(t, root, "src_a"), `
int helper_a(int x) { return x + 1; }
int ea_run(int x) { return helper_a(x); }
`)
	inB := archive(t, mkdirAll(t, root, "src_b"), `
int helper_b(int x) { return x + 2; }
int eb_run(int x) { return helper_b(x); }
`)

	m := Manifest{
		Package:  "engines",
		OutputGo: "pkg/zz_gusset_observers_gen.go",
		Engines: []ManifestEngine{
			{
				Name:        "engine_a",
				Prefix:      "ea_",
				Input:       inA,
				Output:      "sealed/libengine_a.a",
				LiveBytesFn: "engineALiveBytes",
			},
			{
				Name:        "engine_b",
				Prefix:      "eb_",
				Input:       inB,
				Output:      "sealed/libengine_b.a",
				LiveBytesFn: "engineBLiveBytes",
			},
		},
	}
	manifestBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(root, "gussetseal.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runManifest(manifestPath); err != nil {
		t.Fatalf("runManifest: %v", err)
	}

	// Both sealed archives exist, verify cleanly, and leave zero .o/.exports side-files.
	sealedDir := filepath.Join(root, "sealed")
	assertNoSideFiles(t, sealedDir)
	for _, tc := range []struct {
		file, prefix string
	}{
		{"libengine_a.a", "ea_"},
		{"libengine_b.a", "eb_"},
	} {
		p := filepath.Join(sealedDir, tc.file)
		if err := verifyObject(extractSingleMember(t, p), tc.prefix); err != nil {
			t.Fatalf("%s failed verification: %v", tc.file, err)
		}
	}

	// Verify generated Go file contents.
	genPath := filepath.Join(root, "pkg", "zz_gusset_observers_gen.go")
	genBytes, err := os.ReadFile(genPath)
	if err != nil {
		t.Fatalf("missing generated observer file: %v", err)
	}
	gen := string(genBytes)
	for _, want := range []string{
		"package engines",
		`"github.com/bharathvbcr/gusset"`,
		"gusset.RegisterHeapObserver(engineALiveBytes)",
		"gusset.RegisterHeapObserver(engineBLiveBytes)",
	} {
		if !strings.Contains(gen, want) {
			t.Errorf("generated Go missing %q:\n%s", want, gen)
		}
	}

	// Compile the generated Go file in a temporary module replacing gusset with this repo.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(root, "pkg")
	if err := os.WriteFile(filepath.Join(pkgDir, "go.mod"), []byte(
		"module example.com/engines\n\ngo 1.27.5\n\nrequire github.com/bharathvbcr/gusset v0.0.0\n\nreplace github.com/bharathvbcr/gusset => "+repoRoot+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "callbacks.go"), []byte(`package engines

func engineALiveBytes() uint64 { return 1024 }
func engineBLiveBytes() uint64 { return 2048 }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = pkgDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated observer package failed to compile: %v\n%s", err, out)
	}
}

func TestManifestValidationErrors(t *testing.T) {
	cases := map[string]Manifest{
		"empty engines": {},
		"duplicate prefix": {
			Engines: []ManifestEngine{
				{Prefix: "ea_", Input: "a.a", Output: "out_a.a"},
				{Prefix: "ea_", Input: "b.a", Output: "out_b.a"},
			},
		},
		"duplicate output": {
			Engines: []ManifestEngine{
				{Prefix: "ea_", Input: "a.a", Output: "same.a"},
				{Prefix: "eb_", Input: "b.a", Output: "same.a"},
			},
		},
		"reserved prefix": {
			Engines: []ManifestEngine{
				{Prefix: "gusset_", Input: "a.a", Output: "out.a"},
			},
		},
		"invalid live_bytes_fn": {
			Engines: []ManifestEngine{
				{Prefix: "ea_", Input: "a.a", Output: "out.a", LiveBytesFn: "bad()"},
			},
		},
		"missing package for output_go": {
			OutputGo: "gen.go",
			Engines: []ManifestEngine{
				{Prefix: "ea_", Input: "a.a", Output: "out.a"},
			},
		},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			if err := validateManifest(&m, t.TempDir()); err == nil {
				t.Fatalf("validateManifest accepted invalid case %q", name)
			}
		})
	}
}
