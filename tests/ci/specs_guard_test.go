package ci_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pure-Go guards for specs/. They run inside `go test ./tests/ci/` with no
// external binaries (such as devcouncil) and catch two classes of drift:
// hardcoded local home-directory paths in spec files and broken repository
// paths in specs/*/data-model.md.

var bannedLocalPathPrefixes = []string{"/Users/", "/home/"}

// specLocalPathProblems reports every line in src that contains a local home
// directory prefix (/Users/ or /home/).
func specLocalPathProblems(relPath, src string) []string {
	var problems []string
	for i, line := range strings.Split(src, "\n") {
		for _, prefix := range bannedLocalPathPrefixes {
			if strings.Contains(line, prefix) {
				problems = append(problems, fmt.Sprintf("%s:%d: contains hardcoded local path prefix %q", relPath, i+1, prefix))
			}
		}
	}
	return problems
}

func TestSpecsContainNoHardcodedLocalPaths(t *testing.T) {
	const specsRoot = "../../specs"
	scanned := 0
	err := filepath.WalkDir(specsRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		rel, err := filepath.Rel("../..", path)
		if err != nil {
			rel = path
		}
		for _, p := range specLocalPathProblems(filepath.ToSlash(rel), string(b)) {
			t.Error(p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("no files found under specs/; the check examined nothing")
	}
}

func TestPlantedSpecLocalPathsAreCaught(t *testing.T) {
	const clean = "# Quickstart\n\n```bash\ndevcouncil spec validate 001 --strict --project-root \"$PWD\"\ngo test ./tests/ci/ -count=1\n```\n"
	if got := specLocalPathProblems("specs/001/quickstart.md", clean); len(got) != 0 {
		t.Fatalf("portable commands were refused: %v", got)
	}

	cases := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "macOS home prefix",
			src:  "go -C /Users/alice/Code/gusset test ./tests/ci/\n",
			want: []string{":1:", "/Users/"},
		},
		{
			name: "Linux home prefix",
			src:  "line 1\nmake -C /home/bob/gusset ci-local\n",
			want: []string{":2:", "/home/"},
		},
	}
	for _, c := range cases {
		got := specLocalPathProblems("specs/001/verification.md", c.src)
		if len(got) != 1 {
			t.Fatalf("%s: got %d problems (%v), want 1", c.name, len(got), got)
		}
		for _, substr := range c.want {
			if !strings.Contains(got[0], substr) {
				t.Errorf("%s: problem %q does not contain %q", c.name, got[0], substr)
			}
		}
	}

	const both = "a /Users/alice/gusset\nb /home/bob/gusset\n"
	if got := specLocalPathProblems("specs/001/verification.md", both); len(got) != 2 {
		t.Fatalf("both prefixes on separate lines: got %v, want 2 problems", got)
	}
}

var repoFileExtensions = map[string]bool{
	".rs":   true,
	".go":   true,
	".h":    true,
	".c":    true,
	".md":   true,
	".txt":  true,
	".yaml": true,
	".yml":  true,
	".toml": true,
	".sh":   true,
	".json": true,
	".pc":   true,
	".in":   true,
}

func looksLikeRepoPath(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, ".") {
		return false
	}
	if strings.ContainsAny(tok, " \t*+()[]=:#,\"'") {
		return false
	}
	if strings.HasSuffix(tok, "/") {
		return true
	}
	return repoFileExtensions[filepath.Ext(tok)]
}

// dataModelPathProblems verifies that every backticked repository file or
// directory path in src exists under repoRoot. It returns the list of missing
// path diagnostics and the number of candidate paths checked.
func dataModelPathProblems(relPath, src, repoRoot string) ([]string, int) {
	var problems []string
	checked := 0
	inFence := false
	for i, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range backticked.FindAllStringSubmatch(line, -1) {
			tok := m[1]
			if !looksLikeRepoPath(tok) {
				continue
			}
			checked++
			full := filepath.Join(repoRoot, filepath.FromSlash(tok))
			if _, err := os.Stat(full); err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d: referenced path %q does not exist", relPath, i+1, tok))
			}
		}
	}
	return problems, checked
}

func TestSpecDataModelPathsExist(t *testing.T) {
	files, err := filepath.Glob("../../specs/*/data-model.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no specs/*/data-model.md files found; the check examined nothing")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel("../..", f)
		if err != nil {
			rel = f
		}
		problems, checked := dataModelPathProblems(filepath.ToSlash(rel), string(b), "../..")
		if checked == 0 {
			t.Errorf("%s: no repository paths were checked; the extractor no longer matches data-model.md", rel)
		}
		for _, p := range problems {
			t.Error(p)
		}
	}
}

func TestPlantedDataModelPathsAreCaught(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"crates/gusset/src/ffi/mod.rs",
		"crates/gusset/src/ffi/alloc.rs",
		"stats.go",
		"internal/isolate/wire.go",
	} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const validDoc = "# Data Model\n" +
		"| `AbiLayout` | `crates/gusset/src/ffi/mod.rs` | `#[repr(C)]` |\n" +
		"| `AllocStats` | `crates/gusset/src/ffi/alloc.rs`, `stats.go` | `errors.Is`, `*gusset.Error`, `encoding/json` |\n" +
		"| `Caller` | `internal/isolate/`, `internal/isolate/wire.go` | `gusset.MaxBufferBytes/3*4 + 64 KiB`, `GUSSET_RING_*` |\n"
	problems, checked := dataModelPathProblems("specs/001/data-model.md", validDoc, root)
	if len(problems) != 0 {
		t.Fatalf("valid paths were refused: %v", problems)
	}
	if checked != 5 {
		t.Fatalf("checked %d paths, want 5", checked)
	}

	const plantedDoc = "# Data Model\n" +
		"| `AbiLayout` | `crates/gusset/src/ffi/fields.rs` |\n" +
		"| `AllocStats` | `crates/gusset/src/alloc.rs`, `stats.go` |\n" +
		"| `Caller` | `internal/missing/` |\n"
	problems, checked = dataModelPathProblems("specs/001/data-model.md", plantedDoc, root)
	if checked != 4 {
		t.Fatalf("checked %d paths on planted doc, want 4", checked)
	}
	if len(problems) != 3 {
		t.Fatalf("planted broken paths: got %d problems (%v), want 3", len(problems), problems)
	}
	for i, want := range []string{
		"crates/gusset/src/ffi/fields.rs",
		"crates/gusset/src/alloc.rs",
		"internal/missing/",
	} {
		if !strings.Contains(problems[i], want) {
			t.Errorf("problem[%d] = %q, want it to name %q", i, problems[i], want)
		}
	}
}
